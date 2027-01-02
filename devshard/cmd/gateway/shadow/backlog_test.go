package shadow

import (
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/warmup"
	"devshard/host"
	"devshard/user"
)

const (
	backlogProbes        = 1000
	backlogGoroutineSlop = 2
	backlogCap           = 3
	backlogWait          = time.Minute
	backlogFarWait       = time.Hour
	backlogPromptBytes   = 256 << 10
	backlogHeavyProbes   = 100
	backlogBytesPerVote  = 32 << 10
	backlogBodyHead      = `{"max_tokens":50,"messages":[{"content":"`
	backlogBodyTail      = `","role":"user"}],"model":"model-a","stream":true,"stream_options":{"include_usage":true}}`
)

type farPoster struct {
	rounds   atomic.Int64
	deadline atomic.Value
	recover  atomic.Bool
}

func newFarPoster(wait time.Duration) *farPoster {
	poster := &farPoster{}
	poster.deadline.Store(time.Now().Add(wait))
	return poster
}

func (p *farPoster) VoteDeadline(uint64, time.Time) time.Time { return p.deadline.Load().(time.Time) }

func (p *farPoster) Voteable(uint64) bool { return true }

func (p *farPoster) SettleTimeout(context.Context, engine.TimeoutStep) (engine.TimeoutVote, error) {
	p.rounds.Add(1)
	if p.recover.Load() {
		p.deadline.Store(time.Now().Add(backlogFarWait))
		return engine.TimeoutVote{Deferred: true, Kind: engine.TimeoutKindExecution}, nil
	}
	if time.Now().Before(p.deadline.Load().(time.Time)) {
		return engine.TimeoutVote{Deferred: true, Kind: engine.TimeoutKindRefused}, nil
	}
	return engine.TimeoutVote{Kind: engine.TimeoutKindRefused}, nil
}

type unvoteable struct{ farPoster }

func (*unvoteable) Voteable(uint64) bool { return false }

type spyBacklog struct {
	mu      sync.Mutex
	owed    map[string]int64
	refused int64
}

func (s *spyBacklog) ShadowVotesOwed(model string, owed int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owed == nil {
		s.owed = make(map[string]int64)
	}
	s.owed[model] = owed
}

func (s *spyBacklog) ShadowVoteBacklogRefused(string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused++
}

func (s *spyBacklog) read() (owed, refused int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owed[probeModel], s.refused
}

func failingSend(context.Context, registry.EscrowSession, *user.PreparedInference, io.Writer, func()) (*host.HostResponse, error) {
	return nil, errors.New("connection refused")
}

type backlogFixture struct {
	*probeFixture
	backlog *spyBacklog
	poster  *farPoster
	cancel  context.CancelFunc
	results chan Result
}

func newBacklogFixture(t *testing.T, send sendFunc, posters warmup.Posters, limit int64) *backlogFixture {
	t.Helper()
	lifetime, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	fixture := &backlogFixture{
		probeFixture: newFixtureWithin(t, lifetime, send),
		backlog:      &spyBacklog{},
		poster:       newFarPoster(backlogFarWait),
		cancel:       cancel,
		results:      make(chan Result, backlogProbes),
	}
	if posters == nil {
		posters = func(string, any) (engine.TimeoutPoster, bool) { return fixture.poster, true }
	}
	fixture.runner.Bind(Binding{
		Escrows:      fixture.escrows,
		Lifetime:     lifetime,
		Voter:        warmup.Voter{Posters: posters, Timeouts: fixture.timeouts, Queue: engine.NewVoteQueue(time.Now)},
		Backlog:      fixture.backlog,
		MaxOwedVotes: func(string) int64 { return limit },
		Probes:       fixture.probes,
		Outcomes:     spyOutcomes{results: fixture.results},
		HardTimeout:  func() time.Duration { return fixture.hardTime },
	})
	return fixture
}

func (f *backlogFixture) probeFailures(t *testing.T, body string, count int) {
	t.Helper()
	for range count {
		if !f.runner.Probe(f.requestFor(body)) {
			t.Fatal("Probe = false, want the probe started")
		}
	}
	synctest.Wait()
	if reported := len(f.results); reported != count {
		t.Fatalf("reported %d probes, want %d", reported, count)
	}
}

func retainedBytes() uint64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc + stats.StackInuse
}

func promptOf(size int) string {
	return backlogBodyHead + strings.Repeat("x", size) + backlogBodyTail
}

// Test flow:
//  1. In a time bubble, bind a runner whose probes all fail and whose vote deadline is an hour away, and note the goroutines.
//  2. Send a thousand probes and let every goroutine block.
//  3. Assert the goroutines are back at the starting number plus a slop of two, so owed votes hold none, and the gauge reads a thousand owed.
//  4. Cancel the lifetime and assert every vote ended, each vote hold was released once, the quiet settle was armed twice per probe, no round was posted and the gauge reads zero.
func TestFailedProbesOweTheirVotesInAQueueNotInGoroutines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newBacklogFixture(t, failingSend, nil, 0)
		goroutines := runtime.NumGoroutine()

		fixture.probeFailures(t, clientBody, backlogProbes)

		if grown := runtime.NumGoroutine() - goroutines; grown > backlogGoroutineSlop {
			t.Errorf("goroutines grew by %d for %d owed votes, want at most %d", grown, backlogProbes, backlogGoroutineSlop)
		}
		if owed, _ := fixture.backlog.read(); owed != backlogProbes {
			t.Errorf("owed votes = %d, want %d", owed, backlogProbes)
		}
		fixture.cancel()
		synctest.Wait()

		if owed, _ := fixture.backlog.read(); owed != 0 || fixture.escrows.settled.Load() != backlogProbes || fixture.poster.rounds.Load() != 0 || fixture.session.armed.Load() != 2*backlogProbes {
			t.Errorf("owed = %d, vote holds released = %d, rounds = %d, quiet settles = %d, want 0, %d, 0 and %d", owed, fixture.escrows.settled.Load(), fixture.poster.rounds.Load(), fixture.session.armed.Load(), backlogProbes, 2*backlogProbes)
		}
	})
}

// Test flow:
//  1. In a time bubble, send a hundred failing probes whose request body holds a 256 KiB prompt, with a vote due in a minute.
//  2. Assert each owed vote retains under 32 KiB beyond one copy of that prompt (measured about 272 KB in all).
//  3. Let the first round come back deferred for an execution round, assert every vote resolved its poster again with no prompt, and that each owed vote now retains under 32 KiB in all (measured about 2.8 KB).
//  4. Cancel the lifetime and assert every vote hold was released once.
func TestAnOwedVoteDropsItsPromptWhenItWaitsForExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var released atomic.Int64
		posters := func(_ string, params any) (engine.TimeoutPoster, bool) {
			if len(params.(user.InferenceParams).Prompt) == 0 {
				released.Add(1)
				return newFarPoster(backlogFarWait), true
			}
			poster := newFarPoster(backlogWait)
			poster.recover.Store(true)
			return poster, true
		}
		fixture := newBacklogFixture(t, failingSend, posters, 0)
		bytesBefore := retainedBytes()

		fixture.probeFailures(t, promptOf(backlogPromptBytes), backlogHeavyProbes)
		held := (int64(retainedBytes()) - int64(bytesBefore)) / backlogHeavyProbes
		if held > backlogPromptBytes+backlogBytesPerVote {
			t.Errorf("each owed vote retains %d bytes with its prompt, want at most the %d byte prompt plus %d", held, backlogPromptBytes, backlogBytesPerVote)
		}
		time.Sleep(backlogWait)
		synctest.Wait()

		if resolved := released.Load(); resolved != backlogHeavyProbes {
			t.Fatalf("posters resolved without a prompt = %d after the first deadline, want %d", resolved, backlogHeavyProbes)
		}
		if released := (int64(retainedBytes()) - int64(bytesBefore)) / backlogHeavyProbes; released > backlogBytesPerVote {
			t.Errorf("each owed vote retains %d bytes once it waits for execution, want at most %d", released, backlogBytesPerVote)
		}
		fixture.cancel()
		synctest.Wait()
		if fixture.escrows.settled.Load() != backlogHeavyProbes {
			t.Errorf("vote holds released = %d, want %d", fixture.escrows.settled.Load(), backlogHeavyProbes)
		}
	})
}

// Test flow:
//  1. In a time bubble, bind a runner capped at three owed votes per model whose probes fail with votes an hour away.
//  2. Assert Params builds a probe while nothing is owed, then send three probes.
//  3. Assert Params answers `ProbeSkipVoteBacklog` at the cap and counts the refusal.
//  4. Assert Probe itself still accepts a request built before the cap was hit, so the scheduler never ghosts a nonce for the cap.
//  5. Cancel the lifetime so the votes end, and assert Params builds a probe again.
func TestParamsRefusesAtTheCapAndProbeNeverDoes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newBacklogFixture(t, failingSend, nil, backlogCap)
		built := fixture.request()
		profile := queuedProfile(clientRequest(clientBody))
		if _, skip := fixture.runner.Params(profile, probeStartedAt); skip != scheduler.ProbeSkipNone {
			t.Fatalf("skip = %v with nothing owed, want a probe", skip)
		}

		fixture.probeFailures(t, clientBody, backlogCap)

		if _, skip := fixture.runner.Params(profile, probeStartedAt); skip != scheduler.ProbeSkipVoteBacklog {
			t.Errorf("skip = %v at the cap, want ProbeSkipVoteBacklog", skip)
		}
		if _, refused := fixture.backlog.read(); refused != 1 {
			t.Errorf("refusals = %d, want 1", refused)
		}
		if !fixture.runner.Probe(built) {
			t.Error("Probe = false at the cap, want it to take a request Params already built")
		}
		fixture.cancel()
		synctest.Wait()

		if _, skip := fixture.runner.Params(profile, probeStartedAt); skip != scheduler.ProbeSkipNone {
			t.Errorf("skip = %v after the votes ended, want a probe", skip)
		}
	})
}

// Test flow:
//  1. For a served probe and for failed probes whose vote posts, has no poster to resolve, or cannot pass, run one probe in a time bubble on a runner capped at one owed vote.
//  2. Let every goroutine block.
//  3. Assert the gauge is back at zero, a vote hold taken for a failed probe was released, and Params builds a probe again, so every exit path returned its place.
func TestTheOwedCountReturnsToZeroOnEveryExit(t *testing.T) {
	cases := map[string]struct {
		send    sendFunc
		posters warmup.Posters
		voted   bool
	}{
		"served":     {send: servedAnswer("data: [DONE]\n\n")},
		"voted":      {send: failingSend, posters: func(string, any) (engine.TimeoutPoster, bool) { return &stubPoster{}, true }, voted: true},
		"no poster":  {send: failingSend, posters: func(string, any) (engine.TimeoutPoster, bool) { return nil, false }, voted: true},
		"unvoteable": {send: failingSend, posters: func(string, any) (engine.TimeoutPoster, bool) { return &unvoteable{}, true }, voted: true},
	}
	for name, probe := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := newBacklogFixture(t, probe.send, probe.posters, 1)

				fixture.probeFailures(t, clientBody, 1)

				if owed, _ := fixture.backlog.read(); owed != 0 {
					t.Errorf("owed = %d after the probe ended, want 0", owed)
				}
				if probe.voted && fixture.escrows.settled.Load() != 1 {
					t.Errorf("vote holds released = %d, want 1", fixture.escrows.settled.Load())
				}
				if _, skip := fixture.runner.Params(queuedProfile(clientRequest(clientBody)), probeStartedAt); skip != scheduler.ProbeSkipNone {
					t.Errorf("skip = %v after the probe ended, want a probe", skip)
				}
			})
		})
	}
}

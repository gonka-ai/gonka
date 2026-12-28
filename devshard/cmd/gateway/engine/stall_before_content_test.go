package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/transport"
)

const (
	stallBeforeContentWindow = 500 * time.Millisecond
	emptyDeltaInterval       = 40 * time.Millisecond
	deltasPastTheStall       = 20
	silentHostNonce          = 10
	rescueHostNonce          = 11
)

const (
	emptyDeltaEvent     = `data: {"choices":[{"delta":{}}]}` + "\n\n"
	reasoningDeltaEvent = `data: {"choices":[{"delta":{"reasoning_content":"thinking"}}]}` + "\n\n"
)

// stallBeforeContentPolicy owes first content within the window, so a host that sends none is hedged at the window and written off a window later.
func stallBeforeContentPolicy() EscalationPolicy {
	policy := settledPolicy()
	policy.FirstTokenFloor = stallBeforeContentWindow
	policy.FirstTokenCeiling = stallBeforeContentWindow
	policy.InterChunkStall = stallBeforeContentWindow
	policy.MaxAttemptsPerRequest = 2
	return policy
}

// rescueHost queues a second host that answers at once, and reports when the race dispatches to it.
func rescueHost(sim *simulator) <-chan uint64 {
	arrive := make(chan uint64, 1)
	sim.host(rescueHostNonce, 1, "rescue-host", &hostScript{
		arrive: arrive, receipt: true, chunks: []string{contentEvent("hi")}, confirmed: true, finished: true,
	})
	return arrive
}

func runInBackground(t *testing.T, sim *simulator) <-chan RaceOutcome {
	outcomes := make(chan RaceOutcome, 1)
	go func() {
		outcome, err := sim.run(context.Background())
		if err != nil {
			t.Error(err)
		}
		outcomes <- outcome
	}()
	return outcomes
}

// feedDeltas sends one delta per interval of virtual time, for longer than the first-content deadline.
func feedDeltas(sim *simulator, feed chan<- string, delta string) {
	for range deltasPastTheStall {
		feed <- delta
		sim.clock.advance(emptyDeltaInterval)
	}
}

func assertRescued(t *testing.T, sim *simulator, rescued <-chan uint64, outcomes <-chan RaceOutcome) {
	t.Helper()
	waitForValue(t, rescued, "a dispatch to the rescue host")
	waitForValue(t, outcomes, "the race's answer")
	if reported := sim.reported(t); reported.WinnerNonce != rescueHostNonce {
		t.Fatalf("winner = %d, want the rescue host %d", reported.WinnerNonce, rescueHostNonce)
	}
}

// Test flow:
//  1. Start a two-host race whose primary sends a role chunk and then nothing, with a first-content deadline far shorter than every other deadline.
//  2. Wait for the deadline to arm and move the virtual clock past it.
//  3. Assert the race dispatches to the second host and that host serves the answer: a role chunk is not content, so the first-content deadline still runs.
func TestARoleChunkFollowedBySilenceFallsBackOnTheFirstContentDeadline(t *testing.T) {
	sim := newSimulator(t, stallBeforeContentPolicy(), 2, qwenModel)
	streaming, resume := make(chan uint64, 1), make(chan struct{})
	sim.host(silentHostNonce, 0, "silent-host", &hostScript{receipt: true, chunks: []string{roleEvent}, streaming: streaming, resume: resume})
	rescued := rescueHost(sim)

	outcomes := runInBackground(t, sim)
	<-streaming
	sim.clock.waitArmed(t, stallBeforeContentWindow)
	sim.clock.advance(stallBeforeContentWindow + time.Millisecond)

	waitForValue(t, rescued, "a dispatch to the rescue host")
	close(resume)
	assertRescued(t, sim, closedDispatch(), outcomes)
	sim.settleAll()
}

// Test flow:
//  1. Start a two-host race whose primary sends a role chunk and then an empty delta every 40 ms of virtual time, for longer than the first-content deadline.
//  2. Assert the race dispatches to the second host and that host serves the answer at the first-content deadline: an empty delta carries nothing, so it never ends the deadline the host owes.
func TestEmptyDeltasDoNotKeepAnAttemptAlive(t *testing.T) {
	sim := newSimulator(t, stallBeforeContentPolicy(), 2, qwenModel)
	feed := make(chan string)
	sim.host(silentHostNonce, 0, "empty-delta-host", &hostScript{receipt: true, chunks: []string{roleEvent}, feed: feed})
	rescued := rescueHost(sim)

	outcomes := runInBackground(t, sim)
	feedDeltas(sim, feed, emptyDeltaEvent)

	waitForValue(t, rescued, "a dispatch to the rescue host")
	close(feed)
	assertRescued(t, sim, closedDispatch(), outcomes)
	sim.settleAll()
}

// Test flow:
//  1. Start a two-host race whose primary sends a role chunk and then only reasoning_content, one delta every 40 ms of virtual time for longer than the first-content deadline, and then finishes.
//  2. Assert the primary wins alone and the second host is never dispatched: reasoning is content, so a model thinking before it answers is not cut.
func TestAReasoningOnlyStreamIsNotCutByTheStall(t *testing.T) {
	sim := newSimulator(t, stallBeforeContentPolicy(), 2, qwenModel)
	feed := make(chan string)
	sim.host(silentHostNonce, 0, "reasoning-host", &hostScript{receipt: true, chunks: []string{roleEvent}, feed: feed, confirmed: true, finished: true})
	rescued := rescueHost(sim)

	outcomes := runInBackground(t, sim)
	feedDeltas(sim, feed, reasoningDeltaEvent)
	close(feed)
	waitForValue(t, outcomes, "the race's answer")

	reported := sim.reported(t)
	if reported.WinnerNonce != silentHostNonce || len(reported.Attempts) != 1 {
		t.Fatalf("winner = %d across %d attempts, want the reasoning host alone", reported.WinnerNonce, len(reported.Attempts))
	}
	if len(rescued) != 0 {
		t.Fatal("the race dispatched a second host beside a model that was reasoning")
	}
	sim.settleAll()
}

func closedDispatch() <-chan uint64 {
	dispatched := make(chan uint64, 1)
	dispatched <- rescueHostNonce
	return dispatched
}

const signedJunkPromptHash = "0123456789abcdef0123456789abcdef"

func junkDataLines() string {
	return strings.Join([]string{
		"data: not-json\n\n",
		"data: NaN\n\n",
		"data: {not-json\n\n",
	}, "")
}

// Test flow:
//  1. Sign one stream of junk data lines (not-json, NaN, a broken object) and verify it.
//  2. Assert the signature matches: no TokenCountMismatch, and the three lines are not content tokens.
//  3. Run a two-host race whose primary sends only those lines, past the first-content deadline.
//  4. Assert the race serves the rescue host and the junk host produced no content, with every junk payload counted.
func TestSignedJunkVerifiesWhileTheRaceStallsTheHost(t *testing.T) {
	body := junkDataLines()
	check := signAndVerifyJunk(t, body)
	if check.Invalid != "" || check.TokenCountMismatch || check.Signed == 0 {
		t.Fatalf("check = %+v, want a valid signature", check)
	}
	if check.ContentTokens != 0 {
		t.Fatalf("ContentTokens = %d, want 0", check.ContentTokens)
	}

	sim := newSimulator(t, stallBeforeContentPolicy(), 2, qwenModel)
	feed := make(chan string)
	sim.host(silentHostNonce, 0, "junk-host", &hostScript{receipt: true, feed: feed})
	rescued := rescueHost(sim)

	outcomes := runInBackground(t, sim)
	feedDeltas(sim, feed, body)
	waitForValue(t, rescued, "a dispatch to the rescue host")
	close(feed)
	waitForValue(t, outcomes, "the race's answer")

	reported := sim.reported(t)
	if reported.WinnerNonce != rescueHostNonce {
		t.Fatalf("winner = %d, want the rescue host %d", reported.WinnerNonce, rescueHostNonce)
	}
	junk := attemptFor(t, reported, silentHostNonce)
	if junk.ContentChunks != 0 || junk.ContentSource != "" {
		t.Fatalf("junk host content chunks = %d source %q, want none", junk.ContentChunks, junk.ContentSource)
	}
	if junk.UnreadablePayloads != deltasPastTheStall*3 {
		t.Fatalf("unreadable payloads = %d, want %d", junk.UnreadablePayloads, deltasPastTheStall*3)
	}
	sim.settleAll()
}

type signedFrame struct {
	chunk       []byte
	sig         []byte
	streamBytes uint64
	tokenCount  uint64
	counts      []uint64
	timestamp   int64
}

func signAndVerifyJunk(t *testing.T, body string) host.ChatFrameCheck {
	t.Helper()
	key := testutil.MustGenerateKey(t)
	prompt := []byte(signedJunkPromptHash)
	var frames []signedFrame
	sink := transport.NewSignedChatFrameSink(func(chunk, sig []byte, streamBytes, tokenCount uint64, timestamp int64, counts []uint64) error {
		frames = append(frames, signedFrame{
			chunk: append([]byte(nil), chunk...), sig: append([]byte(nil), sig...),
			streamBytes: streamBytes, tokenCount: tokenCount,
			counts: append([]uint64(nil), counts...), timestamp: timestamp,
		})
		return nil
	})
	sink.SignFrames(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, transport.NewChatFrameSigner(key, "escrow-1", 1, prompt))
	if _, err := sink.Write([]byte(body)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	verifier := transport.NewChatFrameVerifier("escrow-1", 1, prompt, func(addr string) bool { return addr == key.Address() })
	var compressed bytes.Buffer
	for _, frame := range frames {
		verifier.Frame(frame.sig, frame.streamBytes, frame.tokenCount, frame.timestamp, frame.counts)
		compressed.Write(frame.chunk)
	}
	reader, err := gzip.NewReader(&compressed)
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	plain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("inflate: %v", err)
	}
	verifier.Write(plain)
	for len(plain) > 0 {
		end := bytes.Index(plain, []byte("\n\n"))
		if end < 0 {
			break
		}
		verifier.NoteEvent(plain[:end+2])
		plain = plain[end+2:]
	}
	verifier.Close()
	return verifier.Check()
}

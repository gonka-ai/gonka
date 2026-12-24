package videos

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store"
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

const (
	videoModel       = "wan"
	videoEscrow      = "7"
	executionTimeout = 32 * time.Minute
	refusalTimeout   = time.Minute

	completedRecord = `data: {"object":"video","status":"completed","usage":{"completion_tokens":86400}}` + "\n\ndata: [DONE]\n\n"
	busyRecord      = `data: {"object":"video","status":"failed","error":{"code":429,"message":"full"}}` + "\n\ndata: [DONE]\n\n"
)

var errUnreachable = errors.New("connection refused")

type fakeSession struct {
	registry.EscrowSession
	hosts []string
	world *world
}

func (f fakeSession) Inference(uint64) (types.InferenceRecord, bool) {
	f.world.mu.Lock()
	defer f.world.mu.Unlock()
	return types.InferenceRecord{Status: f.world.nonce}, true
}

func (f fakeSession) ArmQuietSettle() {}

func (f fakeSession) Phase() types.SessionPhase {
	f.world.mu.Lock()
	defer f.world.mu.Unlock()
	return f.world.phase
}

func (f fakeSession) HostDials() []registry.HostDial {
	dials := make([]registry.HostDial, 0, len(f.hosts))
	for _, participant := range f.hosts {
		dials = append(dials, registry.HostDial{ParticipantKey: participant, BaseURL: "https://" + participant, RoutePrefix: "/devshard/v1"})
	}
	return dials
}

func (f fakeSession) SnapshotStateNoInferences() types.EscrowState {
	return types.EscrowState{Config: types.SessionConfig{ExecutionTimeout: int64(executionTimeout / time.Second), RefusalTimeout: int64(refusalTimeout / time.Second)}}
}

// world is every neighbour of the service: the scheduler, the escrows, the store, the hosts and the ledger.
type world struct {
	mu       sync.Mutex
	hosts    []string
	picked   []scheduler.RequestProfile
	pickErr  error
	holds    int
	slots    int
	records  map[string]store.VideoRecord
	deleted  []string
	sends    int
	send     func(attempt int, answer io.Writer, onReceipt func()) error
	unsigned bool
	nonce    types.InferenceStatus
	phase    types.SessionPhase
	rejected bool
	state    func() (HostState, error)
	hostGone error
	broken   error
	votes    []bool
	attempts []accounting.Attempt
	results  []Result
}

func (w *world) Pick(_ context.Context, request scheduler.RequestProfile) (scheduler.Assignment, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.picked = append(w.picked, request)
	if w.pickErr != nil {
		return scheduler.Assignment{}, w.pickErr
	}
	free := slices.IndexFunc(w.hosts, func(participant string) bool { return !slices.Contains(request.Exclude, participant) })
	if free < 0 {
		w.picked = w.picked[:len(w.picked)-1]
		return scheduler.Assignment{}, scheduler.ErrNoAvailableHost
	}
	w.slots++
	return scheduler.Assignment{Escrow: videoEscrow, Host: w.hosts[free], Nonce: &user.PreparedInference{}, HostSlot: w.releaseSlot}, nil
}

func (w *world) releaseSlot() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.slots--
}

func (w *world) AcquireCommitted(string) (registry.EscrowSession, func(), bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.holds++
	return fakeSession{hosts: w.hosts, world: w}, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.holds--
	}, true
}

func (w *world) HoldForVote(escrowID string) (registry.EscrowSession, func(), bool) {
	return w.AcquireCommitted(escrowID)
}

func (w *world) Devshard(context.Context, string) (store.DevshardRecord, bool, error) {
	return store.DevshardRecord{PrivateKeyEnv: ownerKeyEnv}, true, nil
}

func (w *world) SaveVideo(_ context.Context, video store.VideoRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.records[video.ID] = video
	return w.broken
}

func (w *world) Video(_ context.Context, id string) (store.VideoRecord, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	video, found := w.records[id]
	return video, found, w.broken
}

func (w *world) UnfinishedVideos(context.Context) ([]store.VideoRecord, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Collect(func(yield func(store.VideoRecord) bool) {
		for video := range maps.Values(w.records) {
			if (video.Status == store.VideoQueued || video.Status == store.VideoInProgress) && !yield(video) {
				return
			}
		}
	}), nil
}

func (w *world) DeleteVideo(_ context.Context, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.records, id)
	return w.broken
}

func (w *world) DeleteVideosBefore(context.Context, time.Time) error { return nil }

func (w *world) State(context.Context, store.VideoRecord) (HostState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state()
}

func (w *world) Content(context.Context, store.VideoRecord, string) (*http.Response, error) {
	return nil, w.hostGone
}

func (w *world) Delete(_ context.Context, video store.VideoRecord) error {
	w.deleted = append(w.deleted, video.ID)
	return w.hostGone
}

func (w *world) Settle(_ context.Context, _, _ string, _ user.InferenceParams, _ uint64, acknowledged bool) (engine.TimeoutEvent, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.votes = append(w.votes, acknowledged)
	if !w.rejected {
		w.nonce = types.StatusTimedOut
	}
	return engine.TimeoutEvent{}, true
}

func (w *world) ProbeRecorded(_ string, attempt accounting.Attempt) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.attempts = append(w.attempts, attempt)
}

func (w *world) VideoFinished(result Result) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.results = append(w.results, result)
}

func (w *world) hostSays(state HostState, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state = func() (HostState, error) { return state, err }
}

func (w *world) of(id string) store.VideoRecord {
	video, _, _ := w.Video(context.Background(), id)
	return video
}

func takesTheNonceThenAnswers(record string) func(int, io.Writer, func()) error {
	return func(attempt int, answer io.Writer, onReceipt func()) error {
		onReceipt()
		if attempt == 1 {
			return context.Canceled
		}
		_, err := io.WriteString(answer, record)
		return err
	}
}

func newWorld(hosts ...string) *world {
	return &world{
		hosts:   hosts,
		records: map[string]store.VideoRecord{},
		send:    takesTheNonceThenAnswers(completedRecord),
		state:   func() (HostState, error) { return HostState{Status: store.VideoQueued}, nil },
	}
}

func (w *world) service(t *testing.T) *Service {
	t.Helper()
	service := New(Deps{Picker: w, Escrows: w, Records: w, Hosts: w, Voter: w, Events: w, Now: time.Now})
	service.send = func(ctx context.Context, _ sentVideo, answer io.Writer, onReceipt func()) (isTaken bool, err error) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		w.mu.Lock()
		w.sends++
		attempt := w.sends
		w.mu.Unlock()
		err = w.send(attempt, answer, func() { isTaken = !w.unsigned; onReceipt() })
		return isTaken, err
	}
	t.Cleanup(service.Stop)
	return service
}

func order(id string) Order {
	return Order{ID: id, Caller: "key-1", MaxPerHost: 1, Request: Request{
		Model: videoModel, Prompt: "a cat on a roof for " + id, Width: defaultWidth, Height: defaultHeight, Seconds: defaultSeconds, FPS: defaultFPS,
	}}
}

func passPolls(count int) {
	time.Sleep(time.Duration(count)*pollInterval + time.Millisecond)
	synctest.Wait()
}

func (w *world) sent() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sends
}

func (w *world) escrowIs(phase types.SessionPhase) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.phase = phase
}

// Test flow:
//  1. Have a host take a video's nonce and answer no exchange after it, and report the video in progress, then completed or failed.
//  2. Assert the video stays open while the escrow is active and while it finalizes, and every poll sends the nonce again, because the finish may still be fetched.
//  3. Settle the escrow; assert a host that no longer has the video leaves it open, then the next poll that hears from it ends the video as the host said, files it once as acknowledged, sends nothing more and gives the escrow back.
func TestASettledEscrowEndsAVideoAsItsHostSays(t *testing.T) {
	for _, testCase := range []struct {
		status  store.VideoStatus
		failure store.VideoFailure
		usage   accounting.Usage
	}{
		{store.VideoCompleted, store.VideoFailureNone, accounting.UsageWinner},
		{store.VideoFailed, store.VideoFailureGeneration, accounting.UsageLoser},
	} {
		t.Run(string(testCase.status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				around := newWorld("host-a")
				around.send = func(_ int, _ io.Writer, onReceipt func()) error { onReceipt(); return errUnreachable }
				around.hostSays(HostState{Status: store.VideoInProgress}, nil)
				if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
					t.Fatalf("Create() = %v", err)
				}
				passPolls(1)
				around.hostSays(HostState{Status: testCase.status}, nil)
				for _, phase := range []types.SessionPhase{types.PhaseActive, types.PhaseFinalizing} {
					around.escrowIs(phase)
					sends := around.sent()
					passPolls(2)
					if video := around.of("video-1"); video.Status != store.VideoInProgress || around.sent() != sends+2 {
						t.Fatalf("in phase %d: %+v, %d more sends", phase, video, around.sent()-sends)
					}
				}
				sends := around.sent()
				around.escrowIs(types.PhaseSettlement)
				around.hostSays(HostState{}, ErrNotOnHost)
				passPolls(1)
				if video := around.of("video-1"); video.Status != store.VideoInProgress {
					t.Fatalf("host without the video: %+v", video)
				}
				around.hostSays(HostState{Status: testCase.status}, nil)
				passPolls(1)

				if video := around.of("video-1"); video.Status != testCase.status || video.Failure != testCase.failure {
					t.Errorf("after the settlement: %+v", video)
				}
				if len(around.attempts) != 1 || around.attempts[0].Usage != testCase.usage || !around.attempts[0].Acknowledged || around.sent() != sends || around.holds != 0 {
					t.Errorf("ledger = %+v, %d more sends, holds = %d", around.attempts, around.sent()-sends, around.holds)
				}
			})
		})
	}
}

// Test flow:
//  1. Ask for a video; the host takes the nonce, reports it queued, then in progress, then completed.
//  2. Assert the client's record is there at once without the prompt, follows the host, and ends completed at 100 percent.
//  3. Assert one pick priced at the video's tokens, the same nonce sent once more to collect the finish, no vote, one ledger entry off the host's chat rates that counts a generated video of the ordered length, and every hold given back.
func TestAVideoIsMadeWithOneNonce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a")
		service := around.service(t)

		created, err := service.Create(t.Context(), order("video-1"))
		if err != nil {
			t.Fatalf("Create() = %v", err)
		}
		if created.Status != store.VideoQueued || created.Tokens != 86_400 || created.HostURL != "https://host-a/devshard/v1" || created.PrivateKeyEnv != ownerKeyEnv {
			t.Errorf("created = %+v", created)
		}
		synctest.Wait()
		around.hostSays(HostState{Status: store.VideoInProgress, Progress: 30}, nil)
		passPolls(1)
		if video := around.of("video-1"); video.Status != store.VideoInProgress || video.Progress != 30 {
			t.Errorf("while the host works: %+v", video)
		}
		around.hostSays(HostState{Status: store.VideoCompleted, Progress: 100}, nil)
		passPolls(1)

		if video := around.of("video-1"); video.Status != store.VideoCompleted || video.Progress != 100 || video.Failure != store.VideoFailureNone {
			t.Errorf("at the end: %+v", video)
		}
		if len(around.picked) != 1 || !around.picked[0].StrictExclude || !around.picked[0].OutsideWindows || around.picked[0].Burns == nil || around.picked[0].OutputTokens != 86_400 || around.sends != 2 || len(around.votes) != 0 {
			t.Errorf("picks = %+v, sends = %d, votes = %v", around.picked, around.sends, around.votes)
		}
		if len(around.attempts) != 1 || around.attempts[0].Terminal != accounting.TerminalVideo || around.attempts[0].Usage != accounting.UsageWinner || around.attempts[0].OutputTokens != 86_400 || around.attempts[0].Media != (accounting.MediaTotals{GeneratedVideos: 1, GeneratedVideoSeconds: defaultSeconds}) {
			t.Errorf("ledger = %+v", around.attempts)
		}
		if around.holds != 0 || around.slots != 0 {
			t.Errorf("escrow holds = %d, host slots = %d, want none left", around.holds, around.slots)
		}
	})
}

// Test flow:
//  1. Have the host answer the nonce with a failed record straight away: its ML node could not make it.
//  2. Assert the video failed as generation_failed after one send, with no vote, and the ledger counts a failed video and nothing produced.
func TestAHostsRefusalEndsTheVideoWithoutASecondAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a", "host-b")
		around.send = func(_ int, answer io.Writer, onReceipt func()) error {
			onReceipt()
			_, err := io.WriteString(answer, busyRecord)
			return err
		}
		if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
			t.Fatalf("Create() = %v", err)
		}
		synctest.Wait()

		if video := around.of("video-1"); video.Status != store.VideoFailed || video.Failure != store.VideoFailureGeneration {
			t.Errorf("video = %+v", video)
		}
		if len(around.picked) != 1 || around.sends != 1 || len(around.votes) != 0 || around.attempts[0].OutputTokens != 0 || around.attempts[0].Media != (accounting.MediaTotals{FailedVideos: 1}) {
			t.Errorf("picks = %d, sends = %d, votes = %v, ledger = %+v", len(around.picked), around.sends, around.votes, around.attempts)
		}
	})
}

// Test flow:
//  1. Send the nonce to a host that cannot be reached, and to one whose receipt is not signed by it.
//  2. Assert the same nonce is sent again until its refusal is due, the video stays queued all that time and keeps its host's place, and no vote is cast early.
//  3. Assert one refusal vote follows, the video fails once the nonce is refunded, and everything is given back.
func TestANonceNoHostTookIsVotedOnWhenItsRefusalIsDue(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		unsigned bool
		send     func(int, io.Writer, func()) error
	}{
		{"unreachable", false, func(int, io.Writer, func()) error { return errUnreachable }},
		{"unsigned receipt", true, func(_ int, _ io.Writer, onReceipt func()) error { onReceipt(); return errUnreachable }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				around := newWorld("host-a")
				around.unsigned, around.send = testCase.unsigned, testCase.send
				service := around.service(t)
				if _, err := service.Create(t.Context(), order("video-1")); err != nil {
					t.Fatalf("Create() = %v", err)
				}
				time.Sleep(refusalTimeout)
				synctest.Wait()
				if video := around.of("video-1"); video.Status != store.VideoQueued || len(around.votes) != 0 || around.sends < 2 {
					t.Errorf("before the refusal is due: %+v, votes = %v, sends = %d", video, around.votes, around.sends)
				}
				if _, err := service.Create(t.Context(), order("video-2")); !errors.Is(err, ErrHostsFull) {
					t.Errorf("another order meanwhile = %v, want ErrHostsFull", err)
				}
				time.Sleep(user.TimeoutBuffer + pollInterval)
				synctest.Wait()

				if video := around.of("video-1"); video.Status != store.VideoFailed || video.Failure != store.VideoFailureHostSilent {
					t.Errorf("after the vote: %+v", video)
				}
				if !slices.Equal(around.votes, []bool{false}) || !errors.Is(around.results[0].Err, errUnreachable) || around.attempts[0].Acknowledged || around.holds != 0 {
					t.Errorf("votes = %v, results = %+v, ledger = %+v, holds = %d", around.votes, around.results, around.attempts, around.holds)
				}
			})
		})
	}
}

// Test flow:
//  1. Lose the first send, let the second reach the host, and finish the video.
//  2. Assert the same nonce made the video: one pick, no vote, completed.
func TestALostSendIsRepeatedToTheSameHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a", "host-b")
		around.send = func(attempt int, answer io.Writer, onReceipt func()) error {
			if attempt == 1 {
				return errUnreachable
			}
			return takesTheNonceThenAnswers(completedRecord)(attempt-1, answer, onReceipt)
		}
		around.hostSays(HostState{Status: store.VideoCompleted}, nil)
		if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
			t.Fatalf("Create() = %v", err)
		}
		passPolls(2)
		if video := around.of("video-1"); video.Status != store.VideoCompleted || len(around.picked) != 1 || len(around.votes) != 0 {
			t.Errorf("video = %+v, picks = %d, votes = %v", video, len(around.picked), around.votes)
		}
	})
}

// Test flow:
//  1. Send the nonce to a host the gateway cannot reach while the other hosts can, so the refusal vote does not pass.
//  2. Assert the video is not given up on: the host is asked further, and the video it makes is handed over.
func TestAVideoWhoseRefusalDoesNotPassIsFollowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a")
		around.rejected = true
		around.send = func(int, io.Writer, func()) error { return errUnreachable }
		around.hostSays(HostState{}, errUnreachable)
		if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
			t.Fatalf("Create() = %v", err)
		}
		time.Sleep(refusalTimeout + user.TimeoutBuffer + pollInterval)
		synctest.Wait()
		if video := around.of("video-1"); video.Status != store.VideoQueued || len(around.votes) != 1 {
			t.Fatalf("after the vote: %+v, votes = %v; want an open video and one vote", video, around.votes)
		}
		around.mu.Lock()
		around.send = takesTheNonceThenAnswers(completedRecord)
		around.mu.Unlock()
		around.hostSays(HostState{Status: store.VideoCompleted}, nil)
		passPolls(1)
		if video := around.of("video-1"); video.Status != store.VideoCompleted {
			t.Errorf("once the host is back: %+v", video)
		}
	})
}

// Test flow:
//  1. Stop the service right after an order was taken, before its nonce went out.
//  2. Assert the nonce still reaches the host, because one that is never sent is paid in full, and the video stays open for the next process.
func TestAStopLetsACommittedNonceGoOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a")
		service := around.service(t)
		if _, err := service.Create(t.Context(), order("video-1")); err != nil {
			t.Fatalf("Create() = %v", err)
		}
		service.Stop()
		if video := around.of("video-1"); around.sends != 1 || video.Status != store.VideoQueued || around.holds != 0 || around.slots != 0 {
			t.Errorf("sends = %d, video = %+v, holds = %d, slots = %d; want one send and an open video", around.sends, video, around.holds, around.slots)
		}
	})
}

// Test flow:
//  1. Have a host refuse the nonce over HTTP and over Connect, each time quoting the prompt.
//  2. Assert the ending carries how the refusal is classed and none of the host's words.
func TestAHostsWordsStayOutOfTheLog(t *testing.T) {
	const quoted = "cannot draw a cat on a windowsill"
	for _, testCase := range []struct {
		name    string
		refusal error
		logged  string
	}{
		{"http", &transport.UpstreamStatusError{Path: "/chat/completions", StatusCode: http.StatusBadRequest, Body: quoted}, "the host refused the nonce with status 400"},
		{"connect", connect.NewError(connect.CodeInvalidArgument, errors.New(quoted)), "the host refused the nonce with status 400"},
		{"connect, out of time", connect.NewError(connect.CodeDeadlineExceeded, errors.New(quoted)), "the call to the host ended as deadline_exceeded"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				around := newWorld("host-a")
				around.send = func(int, io.Writer, func()) error { return fmt.Errorf("sending: %w", testCase.refusal) }
				if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
					t.Fatalf("Create() = %v", err)
				}
				time.Sleep(refusalTimeout + user.TimeoutBuffer + pollInterval)
				synctest.Wait()

				if got := around.results[0].Err; got == nil || got.Error() != testCase.logged {
					t.Errorf("logged error = %v, want %q", got, testCase.logged)
				}
			})
		})
	}
}

// Test flow:
//  1. Have a host report the video running past the execution timeout, then stop answering.
//  2. Assert the video stays open while the host answers and for ten minutes after, and fails right after them.
//  3. Assert no vote was cast here.
func TestAVideoIsFollowedForAsLongAsItsHostAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a")
		around.send = func(_ int, _ io.Writer, onReceipt func()) error { onReceipt(); return errUnreachable }
		around.hostSays(HostState{Status: store.VideoInProgress}, nil)
		if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
			t.Fatalf("Create() = %v", err)
		}
		time.Sleep(executionTimeout + user.TimeoutBuffer + time.Minute)
		synctest.Wait()
		if video := around.of("video-1"); video.Status != store.VideoInProgress {
			t.Errorf("past the execution timeout: %+v", video)
		}
		around.hostSays(HostState{}, errUnreachable)
		time.Sleep(hostSilence - pollInterval)
		synctest.Wait()
		if video := around.of("video-1"); video.Status != store.VideoInProgress {
			t.Errorf("before the silence limit: %+v", video)
		}
		time.Sleep(2 * pollInterval)
		synctest.Wait()
		if video := around.of("video-1"); video.Status != store.VideoFailed || video.Failure != store.VideoFailureHostSilent || len(around.votes) != 0 {
			t.Errorf("after the silence limit: %+v, votes = %v", video, around.votes)
		}
	})
}

// Test flow:
//  1. Have a host report the video made while its finish cannot be collected, and go silent.
//  2. Assert the video ends completed after ten silent minutes: what the host said last holds.
func TestAMadeVideoIsNotLostWithItsFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a")
		around.send = func(_ int, _ io.Writer, onReceipt func()) error { onReceipt(); return errUnreachable }
		around.hostSays(HostState{Status: store.VideoCompleted}, nil)
		if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
			t.Fatalf("Create() = %v", err)
		}
		passPolls(1)
		around.hostSays(HostState{}, errUnreachable)
		time.Sleep(hostSilence + pollInterval)
		synctest.Wait()
		if video := around.of("video-1"); video.Status != store.VideoCompleted || video.Failure != store.VideoFailureNone {
			t.Errorf("at the deadline: %+v", video)
		}
	})
}

// Test flow:
//  1. Have a host answer a made video's nonce with the largest record a host makes, 2 MiB, and with one a byte longer, in the pieces a stream arrives in.
//  2. Assert the first ends the video completed at once.
//  3. Assert the longer one is never half-read: the video fails once its host has been silent for ten minutes, and one exchange keeps no more than the limit.
func TestARecordIsReadWholeOrNotAtAll(t *testing.T) {
	const opening, closing = `data: {"object":"video","status":"completed","request":{"prompt":"`, `"}}`
	const largestHostRecord, streamPiece = 2 << 20, 32 << 10
	for _, testCase := range []struct {
		name         string
		promptLength int
		want         store.VideoStatus
		wantFailure  store.VideoFailure
		wantWait     time.Duration
	}{
		{"at the limit", largestHostRecord - len(opening) - len(closing), store.VideoCompleted, store.VideoFailureNone, 0},
		{"over the limit", largestHostRecord - len(opening) - len(closing) + 1, store.VideoFailed, store.VideoFailureHostSilent, hostSilence},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				around := newWorld("host-a")
				record := opening + strings.Repeat("a", testCase.promptLength) + closing + "\n\n"
				around.send = func(_ int, answer io.Writer, onReceipt func()) error {
					onReceipt()
					_, err := io.CopyBuffer(struct{ io.Writer }{answer}, struct{ io.Reader }{strings.NewReader(record)}, make([]byte, streamPiece))
					if kept := answer.(*recordReader).kept.Len(); kept > maxRecordBytes {
						t.Errorf("one exchange keeps %d bytes, want at most %d", kept, maxRecordBytes)
					}
					return err
				}
				around.hostSays(HostState{}, errUnreachable)
				if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
					t.Fatalf("Create() = %v", err)
				}
				synctest.Wait()
				if isOver := around.of("video-1").Status == store.VideoCompleted; isOver != (testCase.wantWait == 0) {
					t.Errorf("completed at once = %t", isOver)
				}
				time.Sleep(testCase.wantWait + user.TimeoutBuffer + pollInterval)
				synctest.Wait()
				if video := around.of("video-1"); video.Status != testCase.want || video.Failure != testCase.wantFailure {
					t.Errorf("in the end: %+v", video)
				}
			})
		})
	}
}

// Test flow:
//  1. Have the host take the nonce and then know nothing of the video.
//  2. Assert the same nonce is sent again, and the video completes once the host has it.
func TestAVideoItsHostDoesNotKnowIsSentAgainWithTheSameNonce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a")
		around.send = func(attempt int, answer io.Writer, onReceipt func()) error {
			onReceipt()
			if attempt < 3 {
				return context.Canceled
			}
			_, err := io.WriteString(answer, completedRecord)
			return err
		}
		around.hostSays(HostState{}, ErrNotOnHost)
		if _, err := around.service(t).Create(t.Context(), order("video-1")); err != nil {
			t.Fatalf("Create() = %v", err)
		}
		synctest.Wait()
		if around.sends != 2 || around.of("video-1").Status != store.VideoQueued {
			t.Errorf("sends = %d, video = %+v; want one more send and an open video", around.sends, around.of("video-1"))
		}
		around.hostSays(HostState{Status: store.VideoCompleted}, nil)
		passPolls(1)
		if around.of("video-1").Status != store.VideoCompleted || len(around.picked) != 1 {
			t.Errorf("video = %+v, picks = %d", around.of("video-1"), len(around.picked))
		}
	})
}

// Test flow:
//  1. Allow one video a host on two hosts and ask for three.
//  2. Assert the second goes to the other host, the third is refused before a nonce is spent, and a fourth is taken once a host has finished.
func TestAHostMakesNoMoreVideosThanAllowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a", "host-b")
		around.send = func(_ int, answer io.Writer, onReceipt func()) error {
			onReceipt()
			return context.Canceled
		}
		service := around.service(t)
		for index, id := range []string{"video-1", "video-2"} {
			created, err := service.Create(t.Context(), order(id))
			if err != nil || created.Participant != around.hosts[index] {
				t.Fatalf("%s: host = %s, error = %v", id, created.Participant, err)
			}
		}
		if _, err := service.Create(t.Context(), order("video-3")); !errors.Is(err, ErrHostsFull) || len(around.picked) != 2 {
			t.Errorf("the third: %v after %d picks, want ErrHostsFull after 2", err, len(around.picked))
		}

		synctest.Wait()
		around.mu.Lock()
		around.send = takesTheNonceThenAnswers(completedRecord)
		around.mu.Unlock()
		around.hostSays(HostState{Status: store.VideoCompleted}, nil)
		passPolls(1)
		if _, err := service.Create(t.Context(), order("video-4")); err != nil {
			t.Errorf("after the hosts finished: Create() = %v", err)
		}
	})
}

// Test flow:
//  1. Stop the service while a host makes a video, and start another on the same records.
//  2. Assert the video is still open after the stop, and the new service follows it to the end without sending anything.
//  3. Do the same with a video its host does not know, and assert it ends as interrupted: the prompt is gone, so nothing can resume it.
func TestARestartFollowsAVideoWithoutItsPrompt(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		state   HostState
		err     error
		status  store.VideoStatus
		failure store.VideoFailure
	}{
		{"completed", HostState{Status: store.VideoCompleted}, nil, store.VideoCompleted, store.VideoFailureNone},
		{"unknown to its host", HostState{}, ErrNotOnHost, store.VideoFailed, store.VideoFailureInterrupted},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				around := newWorld("host-a")
				first := around.service(t)
				if _, err := first.Create(t.Context(), order("video-1")); err != nil {
					t.Fatalf("Create() = %v", err)
				}
				synctest.Wait()
				first.Stop()
				if video := around.of("video-1"); video.Status != store.VideoQueued || around.holds != 0 {
					t.Fatalf("after the stop: %+v, holds = %d", video, around.holds)
				}
				if _, err := first.Create(t.Context(), order("video-2")); !errors.Is(err, ErrStopped) || len(around.picked) != 1 {
					t.Errorf("Create() after the stop = %v after %d picks, want ErrStopped and no new nonce", err, len(around.picked))
				}

				around.hostSays(testCase.state, testCase.err)
				sends := around.sends
				if err := around.service(t).Resume(t.Context()); err != nil {
					t.Fatalf("Resume() = %v", err)
				}
				passPolls(1)
				if video := around.of("video-1"); video.Status != testCase.status || video.Failure != testCase.failure || around.sends != sends {
					t.Errorf("after the restart: %+v, %d more sends", video, around.sends-sends)
				}
			})
		})
	}
}

// Test flow:
//  1. Have the scheduler refuse the pick.
//  2. Assert the client gets the scheduler's own error and no record of a video is left behind.
func TestAFailedPickLeavesNothingBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a")
		around.pickErr = scheduler.ErrNoEscrowCapacity
		if _, err := around.service(t).Create(t.Context(), order("video-1")); !errors.Is(err, scheduler.ErrNoEscrowCapacity) || len(around.records) != 0 {
			t.Errorf("Create() = %v with %d records, want the scheduler's error and none", err, len(around.records))
		}
	})
}

// Test flow:
//  1. Delete a video still being made, one the host has, one the host already removed, and a finished and a failed one whose host does not answer, or says it is still making it.
//  2. Assert the running one is refused outright, a file whose host is silent or busy with it keeps its record so it can be deleted later, and the rest are gone, a failed video too whatever its host says.
func TestAVideoIsDeletedOnTheHostFirst(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		status store.VideoStatus
		host   error
		want   error
		kept   bool
	}{
		{"running", store.VideoInProgress, nil, ErrStillRunning, true},
		{"finished", store.VideoCompleted, nil, nil, false},
		{"already gone", store.VideoFailed, ErrNotOnHost, nil, false},
		{"host silent", store.VideoCompleted, errUnreachable, ErrHostUnreachable, true},
		{"finished, host still busy", store.VideoCompleted, ErrStillRunning, ErrStillRunning, true},
		{"failed, host silent", store.VideoFailed, errUnreachable, nil, false},
		{"failed, host still busy", store.VideoFailed, ErrStillRunning, nil, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			around := newWorld("host-a")
			around.hostGone = testCase.host
			video := store.VideoRecord{ID: "video-1", Status: testCase.status}
			around.records[video.ID] = video
			err := around.service(t).Delete(t.Context(), video)
			if _, kept := around.records[video.ID]; !errors.Is(err, testCase.want) || kept != testCase.kept {
				t.Errorf("Delete() = %v, kept = %t; want %v, %t", err, kept, testCase.want, testCase.kept)
			}
			if testCase.status == store.VideoInProgress && len(around.deleted) != 0 {
				t.Error("the host was asked to delete a video it is making")
			}
		})
	}
}

// Test flow:
//  1. Fetch the file of a video and delete it with its host out of reach; order, look up and delete one with the store broken. Each cause names what the gateway keeps to itself.
//  2. Assert each call answers with a sentence that has nothing of the cause in it, and that the cause is in the log.
func TestACallersErrorKeepsTheCauseInTheLog(t *testing.T) {
	unreachable := errors.New(`Get "https://10.0.0.7:8443/devshard/v1/sessions/7/videos/42": connect: connection refused`)
	broken := errors.New("saving video video-1: disk I/O error")
	made := store.VideoRecord{ID: "video-1", Status: store.VideoCompleted}
	content := func(ctx context.Context, service *Service) error {
		answer, err := service.Content(ctx, made, wholeFile)
		if answer != nil {
			defer answer.Body.Close()
		}
		return err
	}
	remove := func(ctx context.Context, service *Service) error { return service.Delete(ctx, made) }
	for _, testCase := range []struct {
		name         string
		host, broken error
		call         func(context.Context, *Service) error
		want         error
	}{
		{"file, no host", unreachable, nil, content, ErrHostUnreachable},
		{"delete, no host", unreachable, nil, remove, ErrHostUnreachable},
		{"delete, no store", nil, broken, remove, ErrRecordsUnusable},
		{"look up, no store", nil, broken, func(ctx context.Context, service *Service) error {
			_, _, err := service.Find(ctx, made.ID)
			return err
		}, ErrRecordsUnusable},
		{"order, no store", nil, broken, func(ctx context.Context, service *Service) error {
			_, err := service.Create(ctx, order(made.ID))
			return err
		}, ErrRecordsUnusable},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			logged := logcapture.Install(t)
			around := newWorld("host-a")
			around.hostGone, around.broken = testCase.host, testCase.broken

			err := testCase.call(t.Context(), around.service(t))

			if err == nil || err.Error() != testCase.want.Error() {
				t.Errorf("error = %v, want exactly %q", err, testCase.want)
			}
			line, found := logged.Find("video request failed")
			if cause, _ := logcapture.Field(line, "error").(error); !found || !errors.Is(cause, cmp.Or(testCase.host, testCase.broken)) || logcapture.Field(line, "request") != made.ID {
				t.Errorf("log = %+v, want the cause under the video's id", logged.All())
			}
		})
	}
}

// Test flow:
//  1. Ask for the reason of a video the host refused, and of one that failed on the host.
//  2. Assert the first is the host's own words, read from the host, and the second has none.
func TestOnlyARefusedRequestCarriesTheHostsWords(t *testing.T) {
	around := newWorld("host-a")
	around.hostSays(HostState{Status: store.VideoFailed, Error: &HostFailure{Code: http.StatusBadRequest, Message: "seconds must be at most 15"}}, nil)
	service := around.service(t)
	if reason, known := service.Refusal(t.Context(), store.VideoRecord{Failure: store.VideoFailureRequestRefused}); !known || !strings.Contains(reason, "15") {
		t.Errorf("Refusal() = %q, %t", reason, known)
	}
	if reason, known := service.Refusal(t.Context(), store.VideoRecord{Failure: store.VideoFailureGeneration}); known {
		t.Errorf("Refusal() of a failed generation = %q, want none", reason)
	}
}

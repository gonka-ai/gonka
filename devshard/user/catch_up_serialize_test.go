package user

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/logging"
	"devshard/storage"
)

type levelCaptureLogger struct {
	mu    sync.Mutex
	info  []string
	debug []string
}

func (l *levelCaptureLogger) Info(msg string, _ ...any) {
	l.mu.Lock()
	l.info = append(l.info, msg)
	l.mu.Unlock()
}
func (l *levelCaptureLogger) Error(string, ...any) {}
func (l *levelCaptureLogger) Warn(string, ...any)  {}
func (l *levelCaptureLogger) Debug(msg string, _ ...any) {
	l.mu.Lock()
	l.debug = append(l.debug, msg)
	l.mu.Unlock()
}

func (l *levelCaptureLogger) count(level, msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	src := l.info
	if level == "debug" {
		src = l.debug
	}
	n := 0
	for _, got := range src {
		if got == msg {
			n++
		}
	}
	return n
}

// pauseUntilDoneAfterFirstSuccess lets the first successful chunk land, then
// holds that send until ctx is done so the next loop sees the cancelled context
// between chunks rather than inside a send.
type pauseUntilDoneAfterFirstSuccess struct {
	*faultyChunkClient
	started chan struct{}
	mu      sync.Mutex
	paused  bool
}

func (c *pauseUntilDoneAfterFirstSuccess) Send(ctx context.Context, req host.HostRequest, stream io.Writer, onReceipt func(*host.HostResponse)) (*host.HostResponse, error) {
	resp, err := c.faultyChunkClient.Send(ctx, req, stream, onReceipt)
	if err != nil {
		return resp, err
	}
	c.mu.Lock()
	first := !c.paused
	c.paused = true
	c.mu.Unlock()
	if first {
		close(c.started)
		<-ctx.Done()
	}
	return resp, err
}

// Test flow:
//  1. Hold the first catch-up of a gapped host at the host.
//  2. Start a second catch-up of the same host while the first is in flight.
//  3. Assert the host sees one replay: the second run waits for the per-host turn.
func TestCatchUp_ConcurrentRunsReplayAGappedHostOnce(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	t.Cleanup(func() { _ = session.Close() })
	composeEmptyDiffs(t, session, 10)
	session.mu.Lock()
	session.hostSyncNonce[0] = 5
	session.mu.Unlock()
	client := wrapFaulty(session, 0, reconcileGapResponse())
	client.gate = make(chan struct{})

	firstDone := make(chan error, 1)
	go func() { firstDone <- session.sendCatchUpWith(context.Background(), 0, client) }()
	require.Eventually(t, func() bool { return len(client.sent()) == 1 }, 2*time.Second, 5*time.Millisecond)

	secondDone := make(chan error, 1)
	go func() { secondDone <- session.sendCatchUpWith(context.Background(), 0, client) }()
	time.Sleep(50 * time.Millisecond)
	require.Len(t, client.sent(), 1, "a second catch-up of the same host must wait for the in-flight run")

	close(client.gate)
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	require.Equal(t, [][2]uint64{{6, 10}, {1, 10}}, client.sent())
	require.Equal(t, uint64(10), hostCursor(session, 0))
}

// Test flow:
//  1. Gap the first chunk, then let the first replay chunk succeed and hold until the deadline.
//  2. Expire collect-style catch-up between replay chunks.
//  3. Assert the returned error wraps context.DeadlineExceeded.
func TestCatchUp_ExpiredReplayReturnsDeadlineExceeded(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	t.Cleanup(func() { _ = session.Close() })
	const tip = catchUpChunkSize + 20
	composeEmptyDiffs(t, session, tip)
	session.mu.Lock()
	session.hostSyncNonce[0] = 5
	session.mu.Unlock()

	started := make(chan struct{})
	client := &pauseUntilDoneAfterFirstSuccess{
		faultyChunkClient: wrapFaulty(session, 0, reconcileGapResponse()),
		started:           started,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- session.sendCatchUpThrough(ctx, 0, client, tip) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("replay never reached the host")
	}

	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled replay did not return")
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "catch-up replay incomplete")
}

// Test flow:
//  1. Rewind a host and replay five chunks.
//  2. Count per-chunk Info and Debug lines.
//  3. Assert the rewound replay logs those chunks at Debug, not Info.
func TestCatchUp_RewoundReplayLogsChunksAtDebug(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	t.Cleanup(func() { _ = session.Close() })
	const tip = 5 * catchUpChunkSize
	composeEmptyDiffs(t, session, tip)
	session.mu.Lock()
	session.hostSyncNonce[0] = 80
	session.mu.Unlock()
	client := wrapFaulty(session, 0, reconcileGapResponse())

	logs := &levelCaptureLogger{}
	logging.SetLogger(logs)
	t.Cleanup(func() { logging.SetLogger(logging.NewSlogAdapter()) })

	require.NoError(t, session.sendCatchUpThrough(t.Context(), 0, client, tip))
	require.Equal(t, 1, logs.count("info", "catch-up chunk"), "only the pre-rewind chunk stays at Info")
	require.Equal(t, 5, logs.count("debug", "catch-up chunk"), "the five-chunk replay is Debug")
	require.Equal(t, 5, logs.count("debug", "catch-up chunk response"))
}

// Test flow:
//  1. Make host 0 refuse catch-up and run CatchUpAllHosts.
//  2. Run CatchUpAllHosts again inside the refusal backoff.
//  3. Assert the second run does not contact host 0.
func TestCatchUpAllHosts_HonorsStandingRefusalBackoff(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	t.Cleanup(func() { _ = session.Close() })
	composeEmptyDiffs(t, session, 10)
	refusing := &peerBudgetRefusingClient{InProcessClient: session.clients[0].(*InProcessClient)}
	session.clients[0] = refusing
	now := time.Unix(1_800_000_000, 0)
	session.clock = func() time.Time { return now }
	singleChunkAttempt(t)

	require.Error(t, session.CatchUpAllHosts(context.Background()))
	sentAfterFirst := refusing.sent()
	require.Equal(t, 1, sentAfterFirst)

	err := session.CatchUpAllHosts(context.Background())
	require.Error(t, err)
	require.Equal(t, sentAfterFirst, refusing.sent(), "a standing refusal is not retried on the finalize path")
}

// Test flow:
//  1. Open a four-host session, so quorum is three signatures, and leave one host behind a gated catch-up.
//  2. Collect signatures at the inference nonce: the other hosts sign while the gated catch-up is in flight.
//  3. Assert collection returns with quorum without waiting for the gated host, and that host's cursor stays put.
func TestCollectSignatures_QuorumCancelsInProgressCatchUp(t *testing.T) {
	session, _, _ := setupSession(t, 4, 100000, 10)
	t.Cleanup(func() { _ = session.Close() })
	ctx := context.Background()

	_, err := session.SendInference(ctx, warmupParams())
	require.NoError(t, err)
	nonce := session.Nonce()

	gated := -1
	for i := range session.clients {
		if hostCursor(session, i) == 0 {
			gated = i
			break
		}
	}
	require.GreaterOrEqual(t, gated, 0, "one host must still be behind after the dispatch")
	client := wrapFaulty(session, gated)
	client.gate = make(chan struct{})
	t.Cleanup(func() { close(client.gate) })

	done := make(chan struct{})
	var weight, threshold uint32
	go func() {
		weight, threshold, _ = session.CollectSignatures(ctx, nonce)
		close(done)
	}()
	require.Eventually(t, func() bool { return len(client.sent()) == 1 }, 2*time.Second, 5*time.Millisecond,
		"the behind host's catch-up must be in flight before quorum can cancel it")

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("collect-signatures waited for the gated host after quorum")
	}
	require.GreaterOrEqual(t, weight, threshold)
	require.Zero(t, hostCursor(session, gated), "quorum must stop the in-flight catch-up before it advances the cursor")
	require.Len(t, client.sent(), 1, "the cancelled catch-up must not send another chunk")
}

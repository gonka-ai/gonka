package host

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/logging"
	"devshard/types"
)

func verifierMismatchCount(kind string) float64 {
	return promtestutil.ToFloat64(headertime.TimeoutClockMismatchCounter().WithLabelValues("verifier", kind))
}

func captureVerifierWarns(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	// Other host tests replace the process logger with a discard logger and
	// leave it there. Warn follows that logger, not slog.Default.
	logging.SetLogger(logging.NewSlogAdapter())
	t.Cleanup(func() {
		slog.SetDefault(prev)
		logging.SetLogger(logging.NewSlogAdapter())
	})
	return &buf
}

// A stable mismatch counts once per reason. The other reason still counts.
func TestLegacyVerifierMismatchOncePerReason(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	interval := 5 * time.Minute
	wallUnix := now.Add(-(interval + time.Second)).Unix()
	m := &scriptMap{
		now:         now,
		stamp:       now.Add(time.Hour),
		interval:    interval,
		legacyClock: true,
	}
	rec := &types.InferenceRecord{
		Status:            types.StatusStarted,
		StartedAt:         wallUnix,
		StartedAtHeight:   100,
		ConfirmedAt:       wallUnix,
		ConfirmedAtHeight: 100,
	}

	beforeRefused := verifierMismatchCount("refused")
	beforeExecution := verifierMismatchCount("execution")
	ready, err := awaitVerifierDue(context.Background(), m, 40, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.NoError(t, err)
	require.True(t, ready)
	ready, err = awaitVerifierDue(context.Background(), m, 40, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, beforeRefused+1, verifierMismatchCount("refused"))
	require.Equal(t, beforeExecution, verifierMismatchCount("execution"))

	ready, err = awaitVerifierDue(context.Background(), m, 40, rec, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.NoError(t, err)
	require.True(t, ready)
	ready, err = awaitVerifierDue(context.Background(), m, 40, rec, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, beforeRefused+1, verifierMismatchCount("refused"))
	require.Equal(t, beforeExecution+1, verifierMismatchCount("execution"))
}

// Legacy: wall due + stamp missing → challenge may proceed without AnswerWait.
// The miss is logged once and does not increment the counter.
func TestLegacyVerifierOpensOnWallDespiteStampMiss(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	interval := 5 * time.Minute
	wallUnix := now.Add(-(interval + time.Second)).Unix()

	m := &scriptMap{
		now:         now,
		missing:     true,
		interval:    interval,
		legacyClock: true,
	}
	rec := &types.InferenceRecord{
		Status:          types.StatusPending,
		StartedAt:       wallUnix,
		StartedAtHeight: 100,
	}

	before := verifierMismatchCount("refused")
	logs := captureVerifierWarns(t)

	started := time.Now()
	ready, err := awaitVerifierDue(context.Background(), m, 7, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.NoError(t, err)
	require.True(t, ready, "legacy Active opens on wall without waiting for the stamp")
	require.Less(t, time.Since(started), 200*time.Millisecond, "no AnswerWait for legacy Active")
	require.Equal(t, before, verifierMismatchCount("refused"))
	text := logs.String()
	require.Contains(t, text, "timeout clock mismatch")
	require.Contains(t, text, `"mismatch_cause":"stamp_missing"`)
	require.Contains(t, text, `"side":"verifier"`)
	require.Contains(t, text, `"reason":"refused"`)
	require.Contains(t, text, `"wall_due":true`)
	require.Contains(t, text, `"stamp_due":false`)
	require.Contains(t, text, `"wall_anchor":`)
	require.Contains(t, text, `"stamp_ms":`)
	require.Contains(t, text, `"height":`)
	require.Contains(t, text, `"nonce":`)
}

// Legacy: wall not due → not ready even if stamp would be due; no AnswerWait.
func TestLegacyVerifierDoesNotOpenWhenWallNotDue(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	interval := 5 * time.Minute
	wallUnix := now.Unix() // wall not past interval
	stamp := now.Add(-(interval + time.Second))

	m := &scriptMap{
		now:         now,
		stamp:       stamp,
		interval:    interval,
		legacyClock: true,
	}
	rec := &types.InferenceRecord{
		Status:          types.StatusPending,
		StartedAt:       wallUnix,
		StartedAtHeight: 100,
	}

	before := verifierMismatchCount("refused")
	ready, err := awaitVerifierDue(context.Background(), m, 8, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.NoError(t, err)
	require.False(t, ready)
	require.Greater(t, verifierMismatchCount("refused"), before, "stamp due vs wall not due is a mismatch")
}

// A signed StartedAt of 0 is the Unix epoch, so the legacy verifier is due.
func TestLegacyVerifierZeroStartedAtIsDue(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	m := &scriptMap{
		now:         now,
		missing:     true,
		interval:    5 * time.Minute,
		legacyClock: true,
	}
	rec := &types.InferenceRecord{Status: types.StatusPending, StartedAt: 0, StartedAtHeight: 100}
	ready, err := awaitVerifierDue(context.Background(), m, 13, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.NoError(t, err)
	require.True(t, ready)
}

// Header: stamp miss still AnswerWait / feed_behind (no wall short-circuit).
func TestHeaderVerifierStampMissStillWaitsAnswerWait(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	m := &scriptMap{
		now:      now,
		missing:  true,
		interval: headertime.AnswerWait,
		// legacyClock false → header mode
	}
	rec := &types.InferenceRecord{
		Status:          types.StatusPending,
		StartedAt:       now.Add(-time.Hour).Unix(), // wall would be due
		StartedAtHeight: 100,
	}

	before := verifierMismatchCount("refused")
	logs := captureVerifierWarns(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	var ready bool
	var err error
	go func() {
		ready, err = awaitVerifierDue(ctx, m, 9, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
		close(done)
	}()

	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.timers) > 0 || len(m.watches) > 0
	}, time.Second, 5*time.Millisecond, "header mode waits on a missing stamp")

	// Advance past AnswerWait → feed_behind, not due.
	m.mu.Lock()
	m.now = now.Add(headertime.AnswerWait)
	for _, ch := range m.timers {
		select {
		case ch <- m.now:
		default:
		}
	}
	m.mu.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("awaitVerifierDue did not return after AnswerWait")
	}
	require.NoError(t, err)
	require.False(t, ready, "feed_behind does not open the challenge")
	require.Equal(t, before, verifierMismatchCount("refused"), "header mode has no wall shadow mismatch")
	require.NotContains(t, logs.String(), "timeout clock mismatch")
}

// Legacy wall and stamp both due: the challenge opens and nothing is logged.
func TestLegacyVerifierBothDueDoesNotWarn(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	interval := 5 * time.Minute
	wall := now.Add(-(interval + time.Second))
	m := &scriptMap{
		now:         now,
		stamp:       wall,
		interval:    interval,
		legacyClock: true,
	}
	rec := &types.InferenceRecord{
		Status:          types.StatusPending,
		StartedAt:       wall.Unix(),
		StartedAtHeight: 100,
	}
	before := verifierMismatchCount("refused")
	logs := captureVerifierWarns(t)
	ready, err := awaitVerifierDue(context.Background(), m, 11, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, before, verifierMismatchCount("refused"))
	require.NotContains(t, logs.String(), "timeout clock mismatch")
}

// Header mode with a due stamp does not shadow a wall that is not due.
func TestHeaderVerifierStampDueDoesNotShadowWall(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	interval := 5 * time.Minute
	m := &scriptMap{
		now:      now,
		stamp:    now.Add(-(interval + time.Second)),
		interval: interval,
	}
	rec := &types.InferenceRecord{
		Status:          types.StatusPending,
		StartedAt:       now.Unix(),
		StartedAtHeight: 100,
	}
	before := verifierMismatchCount("refused")
	logs := captureVerifierWarns(t)
	ready, err := awaitVerifierDue(context.Background(), m, 12, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, before, verifierMismatchCount("refused"))
	require.NotContains(t, logs.String(), "timeout clock mismatch")
}

// Header execution uses stamp; wall past alone does not open.
func TestHeaderVerifierExecutionIgnoresWallAlone(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	interval := 5 * time.Minute
	m := &scriptMap{
		now:      now,
		stamp:    now, // stamp not yet past interval
		interval: interval,
	}
	rec := &types.InferenceRecord{
		Status:            types.StatusStarted,
		ConfirmedAt:       now.Add(-(interval + time.Second)).Unix(),
		ConfirmedAtHeight: 50,
	}
	before := verifierMismatchCount("execution")
	ready, err := awaitVerifierDue(context.Background(), m, 10, rec, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, before, verifierMismatchCount("execution"))
}

// Duplicate-challenge memory still applies after a legacy Active due accept path.
func TestLegacyVerifierDuplicateChallengeMemoryUnchanged(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	interval := time.Minute
	wallUnix := now.Add(-(interval + time.Second)).Unix()
	m := &scriptMap{
		now:         now,
		missing:     true,
		interval:    interval,
		legacyClock: true,
	}
	st := stateWithPendingFull(11, 1)
	rec := st.Inferences[11]
	rec.StartedAt = wallUnix
	rec.StartedAtHeight = 1

	// Unreachable executor accepts the refusal and remembers the vote (nil
	// client is a preflight that drops the hold without voting).
	executor := &pendingExecutor{}
	payload := testPayload()
	payload.StartedAt = wallUnix
	accept, err := VerifyRefusedTimeout(context.Background(), st, 11, rec, payload, nil, executor, nil, m)
	require.NoError(t, err)
	require.True(t, accept)
	require.Equal(t, 1, executor.calls)

	// Second challenge while the vote is remembered → duplicate.
	_, err = VerifyRefusedTimeout(context.Background(), st, 11, rec, payload, nil, executor, nil, m)
	require.ErrorIs(t, err, ErrDuplicateChallenge)
}

// Legacy execution opens on wall ConfirmedAt when stamp is not due.
func TestLegacyVerifierExecutionOpensOnWallConfirmedAt(t *testing.T) {
	now := time.Unix(1_800_000_600, 0)
	interval := 5 * time.Minute
	m := &scriptMap{
		now:         now,
		stamp:       now.Add(time.Hour), // stamp not due
		interval:    interval,
		legacyClock: true,
	}
	rec := &types.InferenceRecord{
		Status:            types.StatusStarted,
		ConfirmedAt:       now.Add(-(interval + time.Second)).Unix(),
		ConfirmedAtHeight: 50,
	}
	before := verifierMismatchCount("execution")
	ready, err := awaitVerifierDue(context.Background(), m, 12, rec, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.NoError(t, err)
	require.True(t, ready)
	require.Greater(t, verifierMismatchCount("execution"), before)
}

// legacyRecordDueIn is a pending record whose wall refusal deadline, on m's clock, is remaining away.
func legacyRecordDueIn(m *scriptMap, remaining time.Duration) *types.InferenceRecord {
	return &types.InferenceRecord{
		Status:          types.StatusPending,
		StartedAt:       m.now.Add(remaining - m.interval).Unix(),
		StartedAtHeight: 100,
	}
}

// Test flow:
//  1. On the wall clock, challenge a refusal whose deadline is thirty seconds away on the verifier's clock.
//  2. Assert the verifier arms one thirty-second timer instead of rejecting.
//  3. Move the clock past the deadline, fire the timer, and assert the verifier votes.
func TestLegacyVerifierWaitsForADeadlineUnderSixtySecondsAway(t *testing.T) {
	m := &scriptMap{now: time.Unix(1_800_000_600, 0), missing: true, interval: 5 * time.Minute, legacyClock: true}
	rec := legacyRecordDueIn(m, 30*time.Second)
	type answer struct {
		ready bool
		err   error
	}
	answered := make(chan answer, 1)

	go func() {
		ready, err := awaitVerifierDue(context.Background(), m, 9, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
		answered <- answer{ready: ready, err: err}
	}()

	require.Eventually(t, func() bool { return m.afterCount() == 1 }, time.Second, 5*time.Millisecond)
	m.mu.Lock()
	require.Equal(t, 30*time.Second, m.afters[0])
	m.now = m.now.Add(30 * time.Second)
	m.mu.Unlock()
	m.fire(0)
	got := <-answered
	require.NoError(t, got.err)
	require.True(t, got.ready, "the verifier votes once its own deadline has passed")
}

// Test flow:
//  1. On the wall clock, challenge a refusal whose deadline is sixty seconds away on the verifier's clock.
//  2. Assert the verifier does not vote and arms no timer.
func TestLegacyVerifierIgnoresADeadlineSixtySecondsAway(t *testing.T) {
	m := &scriptMap{now: time.Unix(1_800_000_600, 0), missing: true, interval: 5 * time.Minute, legacyClock: true}

	ready, err := awaitVerifierDue(context.Background(), m, 10, legacyRecordDueIn(m, headertime.AnswerWait), types.TimeoutReason_TIMEOUT_REASON_REFUSED)

	require.NoError(t, err)
	require.False(t, ready)
	require.Zero(t, m.afterCount())
}

const tooEarlyWarning = "timeout challenge rejected: it is a full answer window or more early on this verifier's clock"

// Test flow:
//  1. Challenge a refusal a full answer window early, once on the header clock and once on the wall clock.
//  2. Assert each is rejected without a timer and logs the same warning, naming the clock and the time left.
func TestAChallengeAFullWindowEarlyIsRejectedWithAWarningOnBothClocks(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		legacy bool
		clock  string
	}{
		{name: "header clock", clock: "header"},
		{name: "wall clock", legacy: true, clock: "wall"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			captured := &capturingLogger{}
			logging.SetLogger(captured)
			t.Cleanup(func() { logging.SetLogger(loggingDiscard{}) })
			now := time.Unix(1_800_000_600, 0)
			m := &scriptMap{now: now, stamp: now, interval: headertime.AnswerWait, legacyClock: testCase.legacy}
			rec := &types.InferenceRecord{Status: types.StatusPending, StartedAt: now.Unix(), StartedAtHeight: 100}

			ready, err := awaitVerifierDue(context.Background(), m, 11, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)

			require.NoError(t, err)
			require.False(t, ready)
			require.Zero(t, m.afterCount())
			warning, found := captured.find(tooEarlyWarning)
			require.True(t, found, "the rejection is logged")
			require.Equal(t, "warn", warning.level)
			require.Contains(t, warning.kv, testCase.clock)
			require.Contains(t, warning.kv, headertime.AnswerWait.Milliseconds())
		})
	}
}

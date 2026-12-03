package user

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"common/chainoracle/blocks"
	"devshard/chainoracle/blocks/headertime"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

// confirmBelowFloor builds the execution-timeout miss: acks raise F from 100
// to 105, and height 102 is never a running maximum. The header map may still
// hold 102. ExecutionTimeout is 5s.
func confirmBelowFloor(t *testing.T, stamp time.Time, storeConfirm bool) (*Session, *headertime.Source) {
	t.Helper()
	signer := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{signer})
	config := testutil.DefaultConfig(len(group))
	config.ExecutionTimeout = 5
	config.HeightsyncTimeoutClock = true
	src := headertime.New()
	hash := []byte{0xaa}
	store := func(height uint64, at time.Time) {
		src.Observe(blocks.HashOnlyHeader(int64(height), at, "mockchain", hash), headertime.OriginDAPI, true)
	}
	store(100, stamp)
	store(105, stamp.Add(time.Second))
	if storeConfirm {
		store(102, stamp)
	}
	sm := statetest.MustStateMachine(t, "escrow-1", config, group, 1_000_000, testutil.MustGenerateKey(t).Address(), signing.NewSecp256k1Verifier(), state.WithHeaderTimes(src))
	raiseRawFloor(t, sm, signer, uint64(len(group)), 100)
	raiseRawFloor(t, sm, signer, uint64(len(group)), 105)

	_, at100 := sm.FloorPointAtHeight(100)
	_, at102 := sm.FloorPointAtHeight(102)
	_, at105 := sm.FloorPointAtHeight(105)
	require.True(t, at100)
	require.False(t, at102, "102 never raised F")
	require.True(t, at105)

	return &Session{sm: sm, escrowID: "escrow-1"}, src
}

func deadlineForConfirm(s *Session, height uint64, now time.Time, outcome *nonceOutcome) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executionDeadlineLocked(7, types.InferenceRecord{
		Status: types.StatusStarted, ConfirmedAtHeight: height,
	}, outcome, now)
}

func TestConfirmedHeightTimeReadsBelowTheFloorMax(t *testing.T) {
	stamp := time.Unix(1_700_000_000, 0).UTC()
	session, _ := confirmBelowFloor(t, stamp, true)

	// The record stores no confirm hash. The hash-checked map read cannot
	// answer, which is why the floor index used to be the only way in.
	_, ok := session.sm.LookupHeaderTimeMs(102, nil)
	require.False(t, ok)
	ms, ok := session.sm.LookupHeaderTimeMs(102, []byte{0xaa})
	require.True(t, ok)
	require.Equal(t, stamp.UnixMilli(), ms)

	session.mu.Lock()
	got, ok := session.confirmedHeightTimeLocked(types.InferenceRecord{ConfirmedAtHeight: 102})
	session.mu.Unlock()
	require.True(t, ok)
	require.Equal(t, stamp.UnixMilli(), got)

	session.mu.Lock()
	_, ok = session.confirmedHeightTimeLocked(types.InferenceRecord{ConfirmedAtHeight: 101})
	session.mu.Unlock()
	require.False(t, ok, "a height the map does not hold stays a miss")
}

func TestExecutionDeadlineRetriesUntilConfirmHeightIsStored(t *testing.T) {
	stamp := time.Unix(1_700_000_000, 0).UTC()
	session, src := confirmBelowFloor(t, stamp, false)
	window := 5 * time.Second

	// The row is not stored yet, so the confirm has no time: the wait polls the
	// feed and does not open. It does not fetch.
	now := stamp.Add(window + time.Second)
	outcome := &nonceOutcome{confirmedAt: stamp.Unix()}
	require.Equal(t, now.Add(executionFeedPoll), deadlineForConfirm(session, 102, now, outcome))
	require.True(t, outcome.feedBehindLogged)

	// With the row stored, the newest block (one second after the confirm) is
	// inside the window, whatever the wall clock says.
	src.Observe(blocks.HashOnlyHeader(102, stamp, "mockchain", []byte{0xaa}), headertime.OriginDAPI, true)
	require.Equal(t, now.Add(window-time.Second), deadlineForConfirm(session, 102, now, outcome))

	// A block at time(height)+ExecutionTimeout opens the challenge.
	src.Observe(blocks.HashOnlyHeader(110, stamp.Add(window), "mockchain", []byte{0xaa}), headertime.OriginDAPI, true)
	require.Equal(t, now.Add(-time.Millisecond), deadlineForConfirm(session, 102, now, outcome))
}

func TestExecutionDeadlineUsesCarriedConfirmTime(t *testing.T) {
	stamp := time.Unix(1_700_000_000, 0).UTC()
	session, src := confirmBelowFloor(t, stamp, false)
	window := 5 * time.Second
	rec := types.InferenceRecord{
		Status: types.StatusStarted, ConfirmedAtHeight: 102, ConfirmedAtTimeMs: stamp.UnixMilli(),
	}
	deadlineAt := func(now time.Time, outcome *nonceOutcome) time.Time {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.executionDeadlineLocked(7, rec, outcome, now)
	}

	now := stamp.Add(window + time.Minute)
	require.Equal(t, now.Add(window-time.Second), deadlineAt(now, &nonceOutcome{}),
		"the carried confirm time is the anchor while the map has no row, and the wall clock does not open it")

	src.Observe(blocks.HashOnlyHeader(110, stamp.Add(window), "mockchain", []byte{0xaa}), headertime.OriginDAPI, true)
	outcome := &nonceOutcome{confirmedAt: stamp.Unix()}
	require.Equal(t, now.Add(-time.Millisecond), deadlineAt(now, outcome))
	require.False(t, outcome.feedBehindLogged)
	require.False(t, outcome.confirmTimeMismatchLogged)

	src.Observe(blocks.HashOnlyHeader(102, stamp.Add(time.Hour), "mockchain", []byte{0xaa}), headertime.OriginDAPI, true)
	require.Equal(t, now.Add(-time.Millisecond), deadlineAt(now, outcome), "a later map row does not move the carried deadline")
}

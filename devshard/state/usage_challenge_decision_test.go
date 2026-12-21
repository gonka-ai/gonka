package state

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/types"
)

// Test flow:
//  1. Present records with conflicting opening conditions.
//  2. Check which preflight decision takes precedence.
func TestUsageChallengeOpeningChecksRecordInPreflightOrder(t *testing.T) {
	d := newProtocolFloorDriver(t, "v7")
	d.sm.SetHeaderTimes(headertime.New())
	d.raiseWithTime(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	id := startUsageChallengeInference(t, d, func(txs ...*types.DevshardTx) {
		require.NoError(t, d.apply(txs...))
	})
	require.NoError(t, d.apply(usageChallengeFinish(t, d, id)))
	require.Equal(t, UsageChallengeCanOpen, d.sm.UsageChallengeOpening(id))

	for _, tt := range []struct {
		opened    bool
		hasMLVote bool
		want      UsageChallengeOpeningStatus
		detail    string
	}{
		{opened: true, hasMLVote: true, want: UsageChallengeAlreadyOpened, detail: "usage challenge already opened"},
		{hasMLVote: true, want: UsageChallengeHasMLVote, detail: "inference already has an ML vote"},
		{want: UsageChallengeNotFinished, detail: fmt.Sprintf("usage challenge requires finished, got %d", types.StatusInvalidated)},
	} {
		nonce := d.next()
		d.sm.mu.Lock()
		rec := d.sm.state.Inferences[id]
		rec.Status = types.StatusInvalidated
		rec.UsageChallenged = tt.opened
		rec.ValidatedBy = types.Bitmap128{}
		if tt.hasMLVote {
			rec.ValidatedBy.Set(0)
		}
		err := d.sm.applyUsageChallenge(usageChallengeTx(id, streamUnbound).GetUsageChallenge(), nonce)
		d.sm.mu.Unlock()
		require.Equal(t, tt.want, d.sm.UsageChallengeOpening(id))
		require.EqualError(t, err, types.ErrInvalidTransition.Error()+": "+tt.detail)
	}
}

// Test flow:
//  1. Try to open against a sealed and an unknown inference.
//  2. Verify each returns its own refusal.
func TestUsageChallengeOpeningDistinguishesSealedFromUnknown(t *testing.T) {
	d := newProtocolFloorDriver(t, "v7")
	d.sm.SetHeaderTimes(headertime.New())
	d.raiseWithTime(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	id := startUsageChallengeInference(t, d, func(txs ...*types.DevshardTx) {
		require.NoError(t, d.apply(txs...))
	})
	require.NoError(t, d.apply(usageChallengeFinish(t, d, id)))
	require.NoError(t, d.sm.SealInference(id))

	require.Equal(t, UsageChallengeSealed, d.sm.UsageChallengeOpening(id))
	require.Equal(t, UsageChallengeNotFinished, d.sm.UsageChallengeOpening(id+1))
}

// Test flow:
//  1. Wrap floor lookup errors.
//  2. Check which errors represent unavailable time.
func TestUsageChallengeFloorUnavailableForWrappedErrors(t *testing.T) {
	for _, err := range []error{types.ErrFloorTimeMissing, types.ErrFloorNotRestored, types.ErrStampNotFloor} {
		require.True(t, IsUsageChallengeFloorUnavailable(fmt.Errorf("check admission: %w", err)))
	}
	require.False(t, IsUsageChallengeFloorUnavailable(nil))
	require.False(t, IsUsageChallengeFloorUnavailable(types.ErrInvalidTransition))
}

// Test flow:
//  1. Set the applied floor at different points in a turn.
//  2. Verify the remaining window follows that floor.
func TestUsageChallengeRemainingWindowUsesCurrentFloor(t *testing.T) {
	require.Equal(t, 1250*time.Millisecond, UsageChallengeWindowRemaining(3500, 2250))
	require.Zero(t, UsageChallengeWindowRemaining(3500, 3500))
}

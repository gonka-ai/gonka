package protocol

import (
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/types"
)

// Test flow:
//  1. Raise the floor, then move the chain tip past it, so a host stamps its receipt with a block the floor does not hold.
//  2. Empty the gateway's header map, as when its block feed is down.
//  3. Send one inference over HTTP the way the gateway does, then the diff its receipt rides on.
//  4. Assert the receipt was accepted as it arrived, and the record keeps the receipt's signed stamp time.
func TestHTTP_AReceiptKeepsItsSignedStampTimeWhenTheGatewayHasNoHeaderTime(t *testing.T) {
	env, rig := setupArmedHTTPEnv(t, 3, 1_000_000, 100)
	rig.raise(t, env.session, 200)
	rig.height.Store(260)
	rig.remember(260)
	env.session.StateMachine().SetHeaderTimes(headertime.New())
	ctx := context.Background()
	prepared, err := env.session.PrepareInference(ctx, defaultParams())
	require.NoError(t, err)

	var accepted atomic.Bool
	response, err := env.session.SendOnly(ctx, prepared, io.Discard, func() { accepted.Store(true) })

	require.NoError(t, err)
	require.True(t, accepted.Load(), "the gateway rejected the receipt the executor signed")
	require.NoError(t, env.session.ProcessResponse(prepared.HostIdx(), response, prepared.Nonce()))
	require.NoError(t, env.session.SendPendingDiff(ctx))
	record, tracked := env.session.StateMachine().GetInference(prepared.Nonce())
	require.True(t, tracked)
	require.NotEqual(t, types.StatusPending, record.Status)
	stored, known := rig.storedTime(record.ConfirmedAtHeight)
	require.True(t, known)
	require.Equal(t, stored, record.ConfirmedAtTimeMs)
}

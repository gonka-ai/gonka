package user

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
)

// unreachableHost answers every send with an error, so no floor is ever raised.
type unreachableHost struct{}

func (unreachableHost) Send(context.Context, host.HostRequest, io.Writer, func(*host.HostResponse)) (*host.HostResponse, error) {
	return nil, errors.New("unreachable")
}

// Test flow:
//  1. Inside a bubble, open a session whose host is unreachable and start its bootstrap cutoff one second ahead.
//  2. Wait on the floor gate with a context far longer than the cutoff.
//  3. Assert the wait ends with the gate's refusal at the cutoff, on a clock that only moves when every goroutine is blocked.
func TestAFloorWaitEndsAtTheBootstrapCutoffOnAStoppedClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		signer, creator := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
		group := testutil.MakeGroup([]*signing.Secp256k1Signer{signer})
		verifier := signing.NewSecp256k1Verifier()
		machine := statetest.MustStateMachine(t, "escrow-1", testutil.DefaultConfig(1), group, 1_000_000, creator.Address(), verifier)
		session, err := NewSession(machine, creator, "escrow-1", group, []HostClient{unreachableHost{}}, verifier)
		require.NoError(t, err)
		defer func() { require.NoError(t, session.Close()) }()
		cutoff := time.Now().Add(time.Second)
		session.MarkHeightSeedGate(cutoff)
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()

		err = session.WaitFloorChat(ctx)

		var refusal *HeightSeedError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, cutoff, time.Now())
	})
}

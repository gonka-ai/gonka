package app

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/config"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
	"devshard/user"
)

// Test flow:
//  1. Wrap a fresh v7 session as the serving factory does, with height sync on and then off.
//  2. Assert the first handle starts closed and the second is not held.
func TestAServingHandleHoldsAFreshV7SessionOnlyWhereHeightSyncIsOn(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		enabled bool
		open    bool
	}{
		{name: "height sync on", enabled: true, open: false},
		{name: "height sync off", enabled: false, open: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			signers := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t)}
			group := testutil.MakeGroup(signers)
			creator := testutil.MustGenerateKey(t)
			verifier := signing.NewSecp256k1Verifier()
			configuration := testutil.DefaultConfig(len(group))
			testutil.PinMainnet(t, &configuration)
			machine := statetest.MustStateMachine(t, "serving-gate", configuration, group, 1_000_000, creator.Address(), verifier, state.WithStateRootAndProtocolVersion("v7"))
			session, err := user.NewSession(machine, creator, "serving-gate", group, []user.HostClient{silentHost{}}, verifier)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, session.Close()) })

			handle := servingHandle(session, machine, config.HeightSync{Enabled: testCase.enabled})

			gate, gated := handle.(interface{ ChatFloorOpen() bool })
			require.True(t, gated)
			require.Equal(t, testCase.open, gate.ChatFloorOpen())
			require.Equal(t, types.PhaseActive, handle.Phase())
		})
	}
}

// silentHost never answers, so no floor is ever raised.
type silentHost struct{ user.HostClient }

func (silentHost) Send(ctx context.Context, _ host.HostRequest, _ io.Writer, _ func(*host.HostResponse)) (*host.HostResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

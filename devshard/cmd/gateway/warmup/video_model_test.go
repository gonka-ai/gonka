package warmup

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/registry"
)

type seedingSession struct {
	stubSession
	whileSeeding func()
}

func (s seedingSession) WaitHeightSeedReady(context.Context) error {
	s.whileSeeding()
	return nil
}

// Test flow:
//  1. Warm the escrow of a model that makes videos, whose catch-up fails.
//  2. Assert no probe ran and nothing was recorded, voted on or armed for one.
//  3. Assert the catch-up ran once, the ledger opened the escrow before it, the escrow was released, and one line without a nonce carries the catch-up's error.
func TestAVideoModelsEscrowIsWarmedWithoutAProbe(t *testing.T) {
	arms, caughtUp, openedBeforeCatchUp := 0, 0, 0
	catchUpFailure := errors.New("host-a: unreachable")
	narrator := &recordingWarmupNarrator{}
	warmup, ledger, _ := newWarmupUnderTest(stubSession{quietSettleArm: &arms}, nil)
	escrows := &stubEscrows{session: stubSession{quietSettleArm: &arms}, live: true}
	warmup.escrows = escrows
	warmup.epochs = stubEpochs{epoch: 42}
	warmup.catchUp = func(context.Context, registry.EscrowSession) error {
		caughtUp++
		openedBeforeCatchUp = len(ledger.opened)
		return catchUpFailure
	}
	warmup.SetNarrator(narrator)
	warmup.SkipProbeFor(func(model string) bool { return model == "wan" })

	warmup.warm("escrow-1", "wan")

	require.Equal(t, []string{"sent no probe escrow-1 wan"}, narrator.calls)
	require.Equal(t, []error{catchUpFailure}, narrator.catchUpErrors)
	require.Empty(t, ledger.probes)
	require.Zero(t, arms)
	require.Equal(t, 1, caughtUp)
	require.Len(t, ledger.opened, 1)
	require.Equal(t, 1, openedBeforeCatchUp, "an order that arrived during the waits needs the ledger open before the catch-up")
	require.Equal(t, "wan", ledger.opened[0].Model)
	require.Equal(t, 1, escrows.released)
}

// Test flow:
//  1. Warm an escrow while its model's video setting changes during the wait for the height seed, once on and once off.
//  2. Assert the setting at the end of the wait decides: switched on sends no probe, switched off sends one.
func TestTheVideoSettingIsReadWhenTheProbeIsDue(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		atPublication bool
		wantProbes    int
	}{
		{name: "switched on while waiting", atPublication: false, wantProbes: 0},
		{name: "switched off while waiting", atPublication: true, wantProbes: 1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			makesVideos := testCase.atPublication
			session := seedingSession{whileSeeding: func() { makesVideos = !makesVideos }}
			warmup, ledger, _ := newWarmupUnderTest(session, nil)
			warmup.SkipProbeFor(func(string) bool { return makesVideos })

			warmup.warm("escrow-1", "wan")

			require.Len(t, ledger.probes, testCase.wantProbes)
		})
	}
}

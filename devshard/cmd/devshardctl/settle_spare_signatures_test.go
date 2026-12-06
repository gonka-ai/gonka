package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// The chain's rejection reaches the gateway inside the tx result raw_log
// (common/chain/tx Manager.waitForTxSuccess).
func TestIsSettlementQuorumShortfall(t *testing.T) {
	chainErr := errors.New("tx ABCD failed code=1 codespace=undefined raw_log=failed to execute message; message index: 0: insufficient quorum: 10 slot votes, need 11")
	require.True(t, isSettlementQuorumShortfall(chainErr))
	require.True(t, isSettlementQuorumShortfall(fmt.Errorf("wrapped: %w", chainErr)))

	require.False(t, isSettlementQuorumShortfall(nil))
	require.False(t, isSettlementQuorumShortfall(errors.New("tx ABCD failed code=1 codespace=undefined raw_log=duplicate signature for slot 3")))
	require.False(t, isSettlementQuorumShortfall(context.DeadlineExceeded))
}

// Test flow (follow-up to #2354 / #2358):
//  1. Four in-process hosts (quorum 3). Host 3 is down while the session
//     finalizes, so the stored set holds exactly hosts 0..2.
//  2. Host 3 comes back. The settlement bundle still has 3 signatures, and a
//     retry (local quorum present, Finalize skipped) would broadcast it again.
//  3. After an "insufficient quorum" rejection the settle path runs
//     collectSpareSettlementSignatures: host 3 is caught up and signs, and the
//     rebuilt bundle carries 4 signatures.
func TestCollectSpareSettlementSignatures_WidensBundleAfterQuorumShortfall(t *testing.T) {
	env := setupTestProxy(t, 4, nil, true)
	ctx := context.Background()

	env.killables[3].Kill()
	require.NoError(t, env.session.Finalize(ctx))
	require.Equal(t, types.PhaseSettlement, env.sm.Phase())
	env.killables[3].Revive()

	finalNonce := env.session.Nonce()
	require.True(t, env.session.HasQuorumAt(finalNonce))
	before, err := env.proxy.settlementJSON()
	require.NoError(t, err)
	require.Len(t, before.Signatures, 3, "host 3 was down: bundle holds exactly quorum")

	rt := &devshardRuntime{id: "escrow-proxy", proxy: env.proxy, session: env.session}
	collectSpareSettlementSignatures(ctx, rt.id, rt)

	require.Equal(t, finalNonce, env.session.Nonce(), "no new diffs: same final state")
	after, err := env.proxy.settlementJSON()
	require.NoError(t, err)
	require.Len(t, after.Signatures, 4, "the host missing from the bundle signs the final state")
	require.Equal(t, before.StateRoot, after.StateRoot)
}

func TestCollectSpareSettlementSignatures_NilRuntime(t *testing.T) {
	require.NotPanics(t, func() {
		collectSpareSettlementSignatures(context.Background(), "x", nil)
		collectSpareSettlementSignatures(context.Background(), "x", &devshardRuntime{})
	})
}

package user

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/types"
)

func setupChallengeSession(t *testing.T, numHosts int, balance uint64, grace uint64, protocolVersion string) (*Session, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
	t.Helper()
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()
	opt := state.WithStateRootAndProtocolVersion(protocolVersion)

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := statetest.MustStateMachine(t, "escrow-1", config, group, balance, user.Address(), verifier, opt)
		engine := stub.NewInferenceEngine()
		h, err := host.NewHost(sm, hosts[i], engine, "escrow-1", group, nil, host.WithGrace(grace))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	userSM := statetest.MustStateMachine(t, "escrow-1", config, group, balance, user.Address(), verifier, opt)
	session, err := NewSession(userSM, user, "escrow-1", group, clients, verifier)
	require.NoError(t, err)
	return session, hosts, user
}

// Hold test: calls WithholdFinishForStrike directly. Compose does not
// classify strike-eligible evidence; that waits on plan Step 6.
func TestGateway_WithholdsFinishWhenStrikeEligible(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	payload := errorMissPayload(t)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, payload)
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()

	require.True(t, session.WithholdFinishForStrike(nonce))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	require.NotNil(t, findRecoveryFinish(session.PendingTxs(), nonce), "strike-eligible Finish must stay out of the diff")
}

// Hold test: release is ReleaseStrikeFinishWithhold, not a below-threshold
// or NONE collection. Detector classification waits on plan Step 6.
func TestGateway_EmitsFinishAfterStrikeClears(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	payload := errorMissPayload(t)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, payload)
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()

	require.True(t, session.WithholdFinishForStrike(nonce))
	session.ReleaseStrikeFinishWithhold(nonce)
	before := len(session.Diffs())
	require.NoError(t, session.SendPendingDiff(context.Background()))
	require.Greater(t, len(session.Diffs()), before)
	require.Nil(t, findRecoveryFinish(session.PendingTxs(), nonce), "Finish should compose after strike clears")
	var sawFinish bool
	for _, tx := range session.Diffs()[len(session.Diffs())-1].Txs {
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == nonce {
			sawFinish = true
		}
	}
	require.True(t, sawFinish)
}

// Hold test: the soft path is "do not call WithholdFinishForStrike".
// Compose does not classify a WARN-only mismatch; that waits on plan Step 6.
func TestGateway_DoesNotWithholdFinishOnWarnOnly(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	payload := errorMissPayload(t)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, payload)
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()

	// Soft WARN path: do not call WithholdFinishForStrike.
	before := len(session.Diffs())
	require.NoError(t, session.SendPendingDiff(context.Background()))
	require.Greater(t, len(session.Diffs()), before)
	require.Nil(t, findRecoveryFinish(session.PendingTxs(), nonce))
}

func TestStrikeWithhold_ReleaseDoesNotDropErrorMissPin(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	payload := errorMissPayload(t)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, payload)
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()

	session.pinPendingFinish(nonce)
	session.ReleaseStrikeFinishWithhold(nonce)
	session.ReleaseStrikeFinishWithhold(nonce)

	require.NoError(t, session.SendPendingDiff(context.Background()))
	require.NotNil(t, findRecoveryFinish(session.PendingTxs(), nonce), "error-miss pin must survive a strike release that took no hold")
	session.mu.Lock()
	require.Equal(t, 1, session.pinnedFinishIDs[nonce])
	_, strikeHeld := session.strikeWithholdIDs[nonce]
	session.mu.Unlock()
	require.False(t, strikeHeld)
}

func TestStrikeWithhold_DoesNotHoldErrorMiss(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	payload := errorMissPayload(t)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, payload)
	missTx := errorMissTx(nonce, nil)
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.addPendingTx(missTx)
	session.mu.Unlock()

	require.True(t, session.WithholdFinishForStrike(nonce))
	session.mu.Lock()
	candidates, held := session.splitPendingForComposeLocked(nil)
	session.mu.Unlock()

	require.NotNil(t, findRecoveryFinish(held, nonce))
	require.Nil(t, findRecoveryFinish(candidates, nonce))
	require.NotNil(t, findPendingErrorMiss(candidates, nonce))
	require.Nil(t, findPendingErrorMiss(held, nonce))
}

func TestStrikeWithhold_IncludePinnedStillOmitsFinish(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	payload := errorMissPayload(t)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, payload)
	missTx := errorMissTx(nonce, nil)
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.addPendingTx(missTx)
	session.mu.Unlock()

	session.pinPendingFinish(nonce)
	require.True(t, session.WithholdFinishForStrike(nonce))

	session.mu.Lock()
	candidates, held := session.splitPendingForComposeLocked([]uint64{nonce})
	session.mu.Unlock()
	require.NotNil(t, findRecoveryFinish(held, nonce), "includePinned must not admit Finish while a strike hold is set")
	require.Nil(t, findRecoveryFinish(candidates, nonce))
	require.NotNil(t, findPendingErrorMiss(candidates, nonce))

	session.ReleaseStrikeFinishWithhold(nonce)
	session.mu.Lock()
	candidates, held = session.splitPendingForComposeLocked([]uint64{nonce})
	session.mu.Unlock()
	require.NotNil(t, findRecoveryFinish(candidates, nonce))
	require.Nil(t, findRecoveryFinish(held, nonce))
	require.NotNil(t, findPendingErrorMiss(candidates, nonce))
}

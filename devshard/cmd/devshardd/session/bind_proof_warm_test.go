package session

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/storage"
	"devshard/stub"
	"devshard/transport"
	"devshard/types"
)

// warmSlotBridge reports warm as the warm key of granter only.
type warmSlotBridge struct {
	*mockBridge
	warm, granter string
}

func (b *warmSlotBridge) VerifyWarmKey(grantee, granter string) (bool, error) {
	return grantee == b.warm && granter == b.granter, nil
}

// setupWarmBindGroup is setupBindTestGroupSignedBy(…, 1) with a bridge that
// knows one warm key for slot 2.
func setupWarmBindGroup(t *testing.T, escrowID string) (*HostManager, *storage.SQLite, *signing.Secp256k1Signer, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
	t.Helper()
	store := newManagerTestStore(t)
	hosts := make([]*signing.Secp256k1Signer, 3)
	addresses := make([]string, len(hosts))
	for i := range hosts {
		hosts[i] = mustGenerateKey(t)
		addresses[i] = hosts[i].Address()
	}
	user := mustGenerateKey(t)
	warm := mustGenerateKey(t)
	br := &warmSlotBridge{
		mockBridge: &mockBridge{escrow: &bridge.EscrowInfo{
			EscrowID:       escrowID,
			EpochID:        7,
			Amount:         100000,
			CreatorAddress: user.Address(),
			Slots:          addresses,
			TokenPrice:     1,
		}},
		warm:    warm.Address(),
		granter: hosts[2].Address(),
	}
	mgr := waitRecoveryRepairsOnCleanup(t, NewHostManager(store, hosts[1], stub.NewInferenceEngine(), stub.NewValidationEngine(), nil, testutil.RuntimeTestVersion, br, nil, nil))
	return mgr, store, user, hosts, warm
}

// #2349 follow-up: Attach now admits a slot's warm key without a session, but
// ChallengeReceipt on that cold host still bound only the creator or a slot
// address, so the warm-key challenger was refused while the same request on
// a live session (Server.AllowsSender) is accepted.
func TestChallengeReceiptUnbound_WarmKeyBinds(t *testing.T) {
	const escrowID = "9741"
	mgr, store, user, _, warm := setupWarmBindGroup(t, escrowID)
	rpc := newBindRPC(t, mgr)

	resp, err := rpc.challenge(escrowID, warm, transport.ChallengeReceiptRequest{
		InferenceID:     1,
		ProtocolVersion: testutil.RuntimeTestVersion,
		Payload:         &transport.PayloadJSON{Prompt: testutil.TestPrompt, Model: "llama", InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000},
		Diffs:           []transport.DiffJSON{creatorStartDiff(t, user, escrowID, testutil.RuntimeTestVersion)},
	})
	require.NoError(t, err, "a slot's warm key with a creator-signed start must bind a cold host")
	require.NotEmpty(t, resp.Receipt)
	meta, err := store.GetSessionMeta(escrowID)
	require.NoError(t, err)
	require.Equal(t, user.Address(), meta.CreatorAddr)
}

// Without a start proof a slot gets ErrStartProofMissing (so it resends with
// one); its warm key must get the same answer, not "sender not in group".
func TestBindGroupPeerFromBody_WarmKeyAskedForStartProof(t *testing.T) {
	const escrowID = "9742"
	mgr, _, _, hosts, warm := setupWarmBindGroup(t, escrowID)

	for _, peer := range []string{hosts[2].Address(), warm.Address()} {
		srv, err := mgr.bindGroupPeerFromBody(escrowID, peer, []byte(`{}`))
		require.Nil(t, srv)
		require.ErrorIs(t, err, types.ErrStartProofMissing, peer)
	}
}

// A stranger holding a valid creator-signed start still does not bind.
func TestSessionForStartProof_StrangerWithProofDoesNotBind(t *testing.T) {
	const escrowID = "9743"
	mgr, store, user, _, _ := setupWarmBindGroup(t, escrowID)

	dj := creatorStartDiff(t, user, escrowID, testutil.RuntimeTestVersion)
	diff, err := transport.DiffFromJSON(dj)
	require.NoError(t, err)
	srv, err := mgr.sessionForStartProof(escrowID, mustGenerateKey(t).Address(),
		func() ([]types.Diff, error) { return []types.Diff{diff}, nil }, testutil.RuntimeTestVersion)
	require.NoError(t, err)
	require.Nil(t, srv)
	_, err = store.GetSessionMeta(escrowID)
	require.ErrorIs(t, err, storage.ErrSessionNotFound)

	_, err = newBindRPC(t, mgr).attach(escrowID, mustGenerateKey(t))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

package session

import (
	"context"
	devshardbridge "devshard/cmd/devshardd/bridge"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/internal/testutil"
	"devshard/observability"
	"devshard/signing"
	"devshard/storage"
	"devshard/stub"
	"devshard/transport/rpcserver"
)

type warmGrantBridge struct {
	*mockBridge
	grants map[string]string
}

func (b *warmGrantBridge) VerifyWarmKey(warm, granter string) (bool, error) {
	return b.grants[warm] == granter, nil
}

type chatOwnerFixture struct {
	mgr   *HostManager
	user  *signing.Secp256k1Signer
	hosts []*signing.Secp256k1Signer
	warm  []*signing.Secp256k1Signer
}

func newChatOwnerFixture(t *testing.T, escrowID string) chatOwnerFixture {
	t.Helper()
	store := newManagerTestStore(t)
	hosts := []*signing.Secp256k1Signer{mustGenerateKey(t), mustGenerateKey(t), mustGenerateKey(t)}
	user := mustGenerateKey(t)
	warm := []*signing.Secp256k1Signer{mustGenerateKey(t), mustGenerateKey(t), mustGenerateKey(t)}
	slots := make([]string, len(hosts))
	for i, h := range hosts {
		slots[i] = h.Address()
	}
	grants := map[string]string{}
	for _, w := range warm {
		grants[w.Address()] = hosts[1].Address()
	}
	br := &warmGrantBridge{
		mockBridge: &mockBridge{escrow: &bridge.EscrowInfo{
			EscrowID:       escrowID,
			EpochID:        7,
			Amount:         100000,
			CreatorAddress: user.Address(),
			Slots:          slots,
			TokenPrice:     1,
		}},
		grants: grants,
	}
	mgr := waitRecoveryRepairsOnCleanup(t, NewHostManager(store, hosts[0], stub.NewInferenceEngine(), stub.NewValidationEngine(), nil, testutil.RuntimeTestVersion, br, nil, nil))
	return chatOwnerFixture{mgr: mgr, user: user, hosts: hosts, warm: warm}
}

func TestChatOwnerVerdict_LiveSession(t *testing.T) {
	const escrowID = "9801"
	f := newChatOwnerFixture(t, escrowID)
	_, err := f.mgr.getOrCreate(escrowID, nil)
	require.NoError(t, err)

	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()))
	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict(escrowID, f.hosts[1].Address()))
	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict(escrowID, f.warm[0].Address()))
}

func (f chatOwnerFixture) escrow(id string, creator string, slots ...string) *bridge.EscrowInfo {
	if len(slots) == 0 {
		for _, h := range f.hosts {
			slots = append(slots, h.Address())
		}
	}
	return &bridge.EscrowInfo{EscrowID: id, EpochID: 7, CreatorAddress: creator, Slots: slots}
}

func TestChatOwnerVerdict_WithoutSession(t *testing.T) {
	f := newChatOwnerFixture(t, "9802")

	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict("not-an-escrow", f.user.Address()))
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9803", f.user.Address()))

	f.mgr.NoteEscrowCreator(f.escrow("9803", f.user.Address()))
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9803", f.user.Address()))
	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict("9803", f.hosts[1].Address()))

	settled := f.escrow("9804", f.user.Address())
	settled.Settled = true
	f.mgr.NoteEscrowCreator(settled)
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9804", f.user.Address()))
}

func TestChatOwnerVerdict_EscrowNotServedHereLeavesOwnerPool(t *testing.T) {
	f := newChatOwnerFixture(t, "9820")
	elsewhere := []string{f.hosts[1].Address(), f.hosts[2].Address()}

	f.mgr.NoteEscrowCreator(f.escrow("9821", f.user.Address(), elsewhere...))
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9821", f.user.Address()), "a warmed escrow without this host is not recorded")

	f.mgr.escrowLookupMu.Lock()
	f.mgr.rosterEscrows = map[string]*rosterEscrow{"9822": {info: f.escrow("9822", f.user.Address(), elsewhere...)}}
	f.mgr.escrowLookupMu.Unlock()
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9822", f.user.Address()), "a roster escrow without this host gives no owner slot")
	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict("9822", f.hosts[1].Address()))

	f.mgr.rememberEscrowLookup("9823", f.escrow("9823", f.user.Address(), elsewhere...), nil, time.Now())
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9823", f.user.Address()))
}

func TestChatOwnerVerdict_KnownCreatorOnUnknownEscrow(t *testing.T) {
	f := newChatOwnerFixture(t, "9810")
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9811", f.user.Address()))

	f.mgr.noteKnownCreator(f.user.Address(), time.Now())
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9811", f.user.Address()), "creatorship elsewhere gives no rank on this escrow")
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9811", f.hosts[1].Address()))

	f.mgr.NoteEscrowCreator(f.escrow("9812", f.hosts[2].Address()))
	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict("9812", f.user.Address()), "a recorded creator wins over a known creator")

	f.mgr.rememberEscrowLookup("9814", nil, bridge.ErrEscrowNotFound, time.Now())
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9814", f.user.Address()), "a cached not-found is not an owner slot")
}

func TestChatOwnerVerdict_SettledEscrowStaysOutOfOwnerPool(t *testing.T) {
	const escrowID = "9813"
	f := newChatOwnerFixture(t, escrowID)
	f.mgr.NoteEscrowCreator(f.escrow(escrowID, f.user.Address()))
	f.mgr.noteKnownCreator(f.user.Address(), time.Now())
	f.mgr.escrowLookupMu.Lock()
	f.mgr.rosterEscrows = map[string]*rosterEscrow{escrowID: {info: f.escrow(escrowID, f.user.Address())}}
	f.mgr.escrowLookupMu.Unlock()
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()))

	require.NoError(t, f.mgr.HandleSettlementFinalized(escrowID))
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()))

	f.mgr.sessionsMutex.Lock()
	delete(f.mgr.resolutionFailures, escrowID)
	f.mgr.sessionsMutex.Unlock()
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()), "the settled mark outlives the tombstone, the roster and the known creator")

	f.mgr.NoteEscrowCreator(f.escrow(escrowID, f.user.Address()))
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()), "a late warm event does not reopen a settled escrow")

	f.mgr.escrowLookupMu.Lock()
	f.mgr.settledEscrows = nil
	f.mgr.escrowLookupMu.Unlock()
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()), "the roster entry is marked settled too")
}

func TestChatOwnerVerdict_UnrelatedSettlementsKeepLiveHints(t *testing.T) {
	f := newChatOwnerFixture(t, "9830")
	f.mgr.NoteEscrowCreator(f.escrow("9831", f.user.Address()))
	for i := 0; i < 2*maxSettledEscrowMarks; i++ {
		require.NoError(t, f.mgr.HandleSettlementFinalized(fmt.Sprintf("%d", 100000+i)))
	}
	f.mgr.escrowLookupMu.Lock()
	require.Len(t, f.mgr.settledEscrows, maxSettledEscrowMarks)
	require.Len(t, f.mgr.settledOrder, maxSettledEscrowMarks)
	_, oldest := f.mgr.settledEscrows["100000"]
	_, newest := f.mgr.settledEscrows[fmt.Sprintf("%d", 100000+2*maxSettledEscrowMarks-1)]
	f.mgr.escrowLookupMu.Unlock()
	require.False(t, oldest, "the oldest mark goes first")
	require.True(t, newest)
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9831", f.user.Address()), "settled marks never evict a live hint")
}

func TestChatOwnerVerdict_SettlementBeforeFirstWarmEvent(t *testing.T) {
	const escrowID = "9840"
	f := newChatOwnerFixture(t, "9841")
	require.NoError(t, f.mgr.HandleSettlementFinalized(escrowID))
	f.mgr.NoteEscrowCreator(f.escrow(escrowID, f.user.Address()))
	f.mgr.sessionsMutex.Lock()
	delete(f.mgr.resolutionFailures, escrowID)
	f.mgr.sessionsMutex.Unlock()
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()), "creation metadata arriving after settlement is not recorded")
}

func TestAllowRPCPeer_CreatorAtDoorIsRecognisedBeforeFirstChat(t *testing.T) {
	const escrowID = "9860"
	f := newChatOwnerFixture(t, escrowID)
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()))

	ok, err := f.mgr.allowRPCPeer(rpcserver.WithEscrowID(context.Background(), escrowID), f.user.Address())
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict(escrowID, f.user.Address()))
	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict(escrowID, f.hosts[1].Address()))
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9861", f.user.Address()), "the same token reused on an unseen escrow gets no rank")
}

func TestChatOwnerVerdict_RetentionDropsOwnerHints(t *testing.T) {
	f := newChatOwnerFixture(t, "9870")
	old := f.escrow("9871", f.user.Address())
	old.EpochID = 3
	f.mgr.NoteEscrowCreator(old)
	f.mgr.rememberEscrowLookup("9872", &bridge.EscrowInfo{EscrowID: "9872", EpochID: 3, CreatorAddress: f.user.Address(), Slots: old.Slots}, nil, time.Now())
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9871", f.user.Address()))
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9872", f.user.Address()))

	f.mgr.EvictBefore(5)
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9871", f.user.Address()), "an evicted epoch's hint gives no owner rank")
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9872", f.user.Address()), "nor does a cached lookup of that epoch")

	f.mgr.NoteEscrowCreator(old)
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9871", f.user.Address()), "a late warm event for an evicted epoch is ignored")

	fresh := f.escrow("9873", f.user.Address())
	fresh.EpochID = 5
	f.mgr.NoteEscrowCreator(fresh)
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9873", f.user.Address()))
}

type cutoffStore struct {
	storage.Storage
	cutoff uint64
}

func (c cutoffStore) PruneCutoff() uint64 { return c.cutoff }

func TestChatOwnerVerdict_BootPruneCutoffAppliesWithoutEviction(t *testing.T) {
	f := newChatOwnerFixture(t, "9880")
	f.mgr.store = cutoffStore{Storage: f.mgr.store, cutoff: 8}

	pruned := f.escrow("9881", f.user.Address())
	pruned.EpochID = 7
	f.mgr.NoteEscrowCreator(pruned)
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9881", f.user.Address()), "a warm event for an epoch storage already pruned gives no owner rank")

	f.mgr.escrowLookupMu.Lock()
	f.mgr.escrowCreators = map[string]creatorHint{"9882": {addr: f.user.Address(), epoch: 7}}
	f.mgr.rosterEscrows = map[string]*rosterEscrow{"9883": {info: pruned}}
	f.mgr.escrowLookupMu.Unlock()
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9882", f.user.Address()))
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9883", f.user.Address()))
	f.mgr.rememberEscrowLookup("9884", &bridge.EscrowInfo{EscrowID: "9884", EpochID: 7, CreatorAddress: f.user.Address(), Slots: pruned.Slots}, nil, time.Now())
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9884", f.user.Address()))

	retained := f.escrow("9885", f.user.Address())
	retained.EpochID = 8
	f.mgr.NoteEscrowCreator(retained)
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9885", f.user.Address()))
}

func TestChatOwnerVerdict_CachedBindFailureLeavesOwnerPool(t *testing.T) {
	f := newChatOwnerFixture(t, "9890")
	for i, cause := range []error{storage.ErrSessionVersionConflict, storage.ErrSessionEpochConflict, storage.ErrEpochPruned, storage.ErrSessionNotActive} {
		id := fmt.Sprintf("%d", 9891+i)
		f.mgr.NoteEscrowCreator(f.escrow(id, f.user.Address()))
		require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict(id, f.user.Address()))
		f.mgr.rememberResolutionFailure(id, cause, time.Now())
		require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict(id, f.user.Address()), "a cached %v means the bind will fail here", cause)
	}
	f.mgr.NoteEscrowCreator(f.escrow("9899", f.user.Address()))
	f.mgr.rememberResolutionFailure("9899", storage.ErrSessionNotFound, time.Now())
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9899", f.user.Address()), "not bound here yet is the normal state before the first bind")
}

func TestChatOwnerVerdict_CachedBindFailureStillRefusesKnownNonOwner(t *testing.T) {
	const live = "9900"
	f := newChatOwnerFixture(t, live)
	_, err := f.mgr.getOrCreate(live, nil)
	require.NoError(t, err)
	f.mgr.NoteEscrowCreator(f.escrow("9901", f.user.Address()))
	f.mgr.escrowLookupMu.Lock()
	f.mgr.rosterEscrows = map[string]*rosterEscrow{"9902": {info: f.escrow("9902", f.user.Address())}}
	f.mgr.escrowLookupMu.Unlock()
	f.mgr.rememberEscrowLookup("9903", f.escrow("9903", f.user.Address()), nil, time.Now())

	for _, id := range []string{live, "9901", "9902", "9903"} {
		f.mgr.rememberResolutionFailure(id, storage.ErrSessionVersionConflict, time.Now())
		require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict(id, f.hosts[1].Address()), "escrow %s: a known non-owner is refused whatever is cached", id)
		require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict(id, f.user.Address()), "escrow %s: the creator loses priority", id)
	}
}

func TestChatOwnerVerdict_ColdChildReadsStoredEscrowRecord(t *testing.T) {
	f := newChatOwnerFixture(t, "9910")
	put := func(info *bridge.EscrowInfo) {
		row := devshardbridge.EscrowCacheFromInfo(info)
		require.NoError(t, f.mgr.store.PutEscrowCache(row))
	}
	put(f.escrow("9911", f.user.Address()))
	put(f.escrow("9912", f.user.Address(), f.hosts[1].Address(), f.hosts[2].Address()))

	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9911", f.user.Address()), "a stored record of an escrow served here gives the creator priority")
	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict("9911", f.hosts[1].Address()))
	f.mgr.escrowLookupMu.Lock()
	_, hinted := f.mgr.escrowCreators["9911"]
	f.mgr.escrowLookupMu.Unlock()
	require.True(t, hinted, "the record is remembered so later Chats skip storage")

	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9912", f.user.Address()), "not served here")
	require.Equal(t, rpcserver.ChatOwnerNo, f.mgr.chatOwnerVerdict("9912", f.hosts[1].Address()))
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9913", f.user.Address()), "no record")

	put(f.escrow("9914", f.user.Address()))
	f.mgr.ownerReads.Store(maxConcurrentOwnerReads)
	require.Equal(t, rpcserver.ChatOwnerStranger, f.mgr.chatOwnerVerdict("9914", f.user.Address()), "storage reads are bounded")
	f.mgr.ownerReads.Store(0)
	require.Equal(t, rpcserver.ChatOwnerYes, f.mgr.chatOwnerVerdict("9914", f.user.Address()))
}

func TestPeerRPCChat_MemberAndWarmKeysRefusedBeforeEnvelope(t *testing.T) {
	const escrowID = "9807"
	f := newChatOwnerFixture(t, escrowID)
	_, err := f.mgr.getOrCreate(escrowID, nil)
	require.NoError(t, err)
	rpc := newBindRPC(t, f.mgr)
	counter := observability.PeerRPCChatDroppedForTest(observability.PeerRPCChatDroppedNotOwner)
	before := promtest.ToFloat64(counter)

	senders := append([]*signing.Secp256k1Signer{f.hosts[1]}, f.warm...)
	for _, s := range senders {
		err := rpc.chat(escrowID, s, []byte(`{}`))
		require.Error(t, err)
		require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "%v", err)
	}
	require.Equal(t, float64(len(senders)), promtest.ToFloat64(counter)-before)
}

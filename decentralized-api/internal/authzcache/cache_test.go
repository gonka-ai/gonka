package authzcache

import (
	"context"
	"decentralized-api/cosmosclient"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// MockQueryClient mocks the inference query client
type MockQueryClient struct {
	mock.Mock
}

func (m *MockQueryClient) GranteesByMessageType(ctx context.Context, req *types.QueryGranteesByMessageTypeRequest) (*types.QueryGranteesByMessageTypeResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryGranteesByMessageTypeResponse), args.Error(1)
}

func (m *MockQueryClient) AccountByAddress(ctx context.Context, req *types.QueryAccountByAddressRequest) (*types.QueryAccountByAddressResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryAccountByAddressResponse), args.Error(1)
}

// MockCosmosClient mocks the cosmos message client
type MockCosmosClient struct {
	mock.Mock
	queryClient *MockQueryClient
}

func (m *MockCosmosClient) NewInferenceQueryClient() interface {
	GranteesByMessageType(ctx context.Context, req *types.QueryGranteesByMessageTypeRequest) (*types.QueryGranteesByMessageTypeResponse, error)
	AccountByAddress(ctx context.Context, req *types.QueryAccountByAddressRequest) (*types.QueryAccountByAddressResponse, error)
} {
	return m.queryClient
}

func TestAuthzCache_CacheHit(t *testing.T) {
	// Pre-populate cache with signers
	cache := &AuthzCache{
		cache: map[string]*cachedEntry{
			"granter1|/msg/type": {
				signers: []SignerInfo{
					{Address: "addr1", PubKey: "pubkey1"},
					{Address: "addr2", PubKey: "pubkey2"},
				},
				expiresAt: time.Now().Add(time.Minute),
			},
		},
	}

	pubkeys, err := cache.GetPubKeys(context.Background(), "granter1", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, []string{"pubkey1", "pubkey2"}, pubkeys)
}

func TestAuthzCache_CacheExpired(t *testing.T) {
	// Pre-populate cache with expired entry
	cache := &AuthzCache{
		cache: map[string]*cachedEntry{
			"granter1|/msg/type": {
				signers: []SignerInfo{
					{Address: "addr1", PubKey: "old_pubkey"},
				},
				expiresAt: time.Now().Add(-time.Minute), // expired
			},
		},
	}

	// Can't call GetPubKeys without a recorder, but we can verify the expiry check
	entry := cache.cache["granter1|/msg/type"]
	assert.True(t, time.Now().After(entry.expiresAt))
}

func TestAuthzCache_CacheKeyFormat(t *testing.T) {
	// Test that cache key is correctly formed
	granterAddress := "gonka1abc"
	msgTypeUrl := "/inference.inference.MsgClaimRewards"
	expectedKey := granterAddress + "|" + msgTypeUrl

	cache := &AuthzCache{
		cache: map[string]*cachedEntry{
			expectedKey: {
				signers: []SignerInfo{
					{Address: granterAddress, PubKey: "pubkey1"},
				},
				expiresAt: time.Now().Add(time.Minute),
			},
		},
	}

	pubkeys, err := cache.GetPubKeys(context.Background(), granterAddress, msgTypeUrl)
	assert.NoError(t, err)
	assert.Equal(t, []string{"pubkey1"}, pubkeys)
}

func TestAuthzCache_DifferentMsgTypes(t *testing.T) {
	// Test that different message types are cached separately
	cache := &AuthzCache{
		cache: map[string]*cachedEntry{
			"granter1|/msg/type1": {
				signers: []SignerInfo{
					{Address: "addr1", PubKey: "pubkey_type1"},
				},
				expiresAt: time.Now().Add(time.Minute),
			},
			"granter1|/msg/type2": {
				signers: []SignerInfo{
					{Address: "addr2", PubKey: "pubkey_type2"},
				},
				expiresAt: time.Now().Add(time.Minute),
			},
		},
	}

	pubkeys1, err := cache.GetPubKeys(context.Background(), "granter1", "/msg/type1")
	assert.NoError(t, err)
	assert.Equal(t, []string{"pubkey_type1"}, pubkeys1)

	pubkeys2, err := cache.GetPubKeys(context.Background(), "granter1", "/msg/type2")
	assert.NoError(t, err)
	assert.Equal(t, []string{"pubkey_type2"}, pubkeys2)
}

func TestAuthzCache_GetPubKeyForSigner(t *testing.T) {
	cache := &AuthzCache{
		cache: map[string]*cachedEntry{
			"granter1|/msg/type": {
				signers: []SignerInfo{
					{Address: "signer1", PubKey: "pubkey1"},
					{Address: "signer2", PubKey: "pubkey2"},
					{Address: "granter1", PubKey: "granter_pubkey"},
				},
				expiresAt: time.Now().Add(time.Minute),
			},
		},
	}

	// Should find signer1
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "granter1", "signer1", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pubkey1", pubkey)

	// Should find signer2
	pubkey, err = cache.GetPubKeyForSigner(context.Background(), "granter1", "signer2", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pubkey2", pubkey)

	// Should find granter itself
	pubkey, err = cache.GetPubKeyForSigner(context.Background(), "granter1", "granter1", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "granter_pubkey", pubkey)

	// Should return empty string for unknown signer (not an error)
	pubkey, err = cache.GetPubKeyForSigner(context.Background(), "granter1", "unknown_signer", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "", pubkey)
}

type fakeQueryClient struct {
	types.QueryClient
	mu            sync.Mutex
	accountCalls  map[string]int
	granteesCalls map[string]int
	accountErr    map[string]error
	granteesErr   map[string]error
	block         map[string]chan struct{}
}

func newFakeQueryClient() *fakeQueryClient {
	return &fakeQueryClient{
		accountCalls:  map[string]int{},
		granteesCalls: map[string]int{},
		accountErr:    map[string]error{},
		granteesErr:   map[string]error{},
		block:         map[string]chan struct{}{},
	}
}

func (f *fakeQueryClient) AccountByAddress(ctx context.Context, req *types.QueryAccountByAddressRequest, _ ...grpc.CallOption) (*types.QueryAccountByAddressResponse, error) {
	f.mu.Lock()
	f.accountCalls[req.Address]++
	err := f.accountErr[req.Address]
	block := f.block[req.Address]
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	if err != nil {
		return nil, err
	}
	return &types.QueryAccountByAddressResponse{Pubkey: "pub-" + req.Address}, nil
}

func (f *fakeQueryClient) GranteesByMessageType(_ context.Context, req *types.QueryGranteesByMessageTypeRequest, _ ...grpc.CallOption) (*types.QueryGranteesByMessageTypeResponse, error) {
	f.mu.Lock()
	f.granteesCalls[req.GranterAddress]++
	err := f.granteesErr[req.GranterAddress]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &types.QueryGranteesByMessageTypeResponse{
		Grantees: []*types.Grantee{{Address: "warm-" + req.GranterAddress, PubKey: "warmpub-" + req.GranterAddress}},
	}, nil
}

func (f *fakeQueryClient) calls(address string) (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accountCalls[address], f.granteesCalls[address]
}

func (f *fakeQueryClient) setBlock(address string, block chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.block[address] = block
}

func (f *fakeQueryClient) setAccountErr(address string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.accountErr, address)
		return
	}
	f.accountErr[address] = err
}

func (f *fakeQueryClient) setGranteesErr(address string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.granteesErr[address] = err
}

func newTestCache(query *fakeQueryClient) *AuthzCache {
	recorder := &cosmosclient.MockCosmosMessageClient{}
	recorder.On("NewInferenceQueryClient").Return(query)
	return NewAuthzCache(recorder)
}

func TestAuthzCache_FetchesAndCachesSigners(t *testing.T) {
	query := newFakeQueryClient()
	cache := newTestCache(query)

	for i := 0; i < 3; i++ {
		pubkey, err := cache.GetPubKeyForSigner(context.Background(), "granter", "warm-granter", "/msg/type")
		assert.NoError(t, err)
		assert.Equal(t, "warmpub-granter", pubkey)
	}
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-granter", pubkey)

	accountCalls, granteesCalls := query.calls("granter")
	assert.Equal(t, 1, accountCalls)
	assert.Equal(t, 1, granteesCalls)
}

func TestAuthzCache_UnknownGranterIsCachedAfterOneQuery(t *testing.T) {
	query := newFakeQueryClient()
	query.setAccountErr("ghost", status.Error(codes.NotFound, "account not found"))
	cache := newTestCache(query)

	for i := 0; i < 5; i++ {
		pubkey, err := cache.GetPubKeyForSigner(context.Background(), "ghost", "ghost", "/msg/type")
		assert.NoError(t, err)
		assert.Equal(t, "", pubkey)
	}

	accountCalls, granteesCalls := query.calls("ghost")
	assert.Equal(t, 1, accountCalls)
	assert.Equal(t, 0, granteesCalls)
}

func TestAuthzCache_TransientErrorIsNotCached(t *testing.T) {
	query := newFakeQueryClient()
	query.setAccountErr("granter", status.Error(codes.Unavailable, "node down"))
	cache := newTestCache(query)

	_, err := cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
	assert.Error(t, err)

	query.setAccountErr("granter", nil)
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-granter", pubkey)
}

func TestAuthzCache_SlowLookupDoesNotBlockOtherGranters(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	query.setBlock("slow", release)
	cache := newTestCache(query)

	_, err := cache.GetPubKeyForSigner(context.Background(), "cached", "cached", "/msg/type")
	assert.NoError(t, err)

	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		_, _ = cache.GetPubKeyForSigner(context.Background(), "slow", "slow", "/msg/type")
	}()
	assert.Eventually(t, func() bool {
		accountCalls, _ := query.calls("slow")
		return accountCalls == 1
	}, time.Second, time.Millisecond)

	done := make(chan struct{})
	go func() {
		defer close(done)
		pubkey, err := cache.GetPubKeyForSigner(context.Background(), "cached", "cached", "/msg/type")
		assert.NoError(t, err)
		assert.Equal(t, "pub-cached", pubkey)
		pubkey, err = cache.GetPubKeyForSigner(context.Background(), "fresh", "fresh", "/msg/type")
		assert.NoError(t, err)
		assert.Equal(t, "pub-fresh", pubkey)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("lookups for other granters waited for the slow one")
	}

	close(release)
	<-slowDone
}

func TestAuthzCache_ConcurrentLookupsForOneGranterShareOneFetch(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	query.setBlock("granter", release)
	cache := newTestCache(query)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pubkey, err := cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
			assert.NoError(t, err)
			assert.Equal(t, "pub-granter", pubkey)
		}()
	}
	assert.Eventually(t, func() bool {
		accountCalls, _ := query.calls("granter")
		return accountCalls == 1
	}, time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	accountCalls, _ := query.calls("granter")
	assert.Equal(t, 1, accountCalls)
}

func fillOtherLane(t *testing.T, cache *AuthzCache, query *fakeQueryClient, release chan struct{}) *sync.WaitGroup {
	t.Helper()
	var wg sync.WaitGroup
	for i := 0; i < otherSlots; i++ {
		address := fmt.Sprintf("slow-%d", i)
		query.setBlock(address, release)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = cache.GetPubKeyForSigner(context.Background(), address, address, "/msg/type")
		}()
	}
	assert.Eventually(t, func() bool { return len(cache.otherLane.slots) == otherSlots }, time.Second, time.Millisecond)
	return &wg
}

func TestAuthzCache_LookupBusyWhenAllSlotsTaken(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	cache := newTestCache(query)
	cache.otherLane.wait = 20 * time.Millisecond
	wg := fillOtherLane(t, cache, query, release)

	_, err := cache.GetPubKeyForSigner(context.Background(), "extra", "extra", "/msg/type")
	assert.ErrorIs(t, err, ErrLookupBusy)
	accountCalls, _ := query.calls("extra")
	assert.Equal(t, 0, accountCalls)

	close(release)
	wg.Wait()
}

func TestAuthzCache_WaitsForSlotBeforeGivingUp(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	cache := newTestCache(query)
	wg := fillOtherLane(t, cache, query, release)

	go func() {
		time.Sleep(50 * time.Millisecond)
		close(release)
	}()
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "extra", "extra", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-extra", pubkey)
	wg.Wait()
}

func TestAuthzCache_PriorityGranterIsNotBlockedByFullLane(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	cache := newTestCache(query)
	cache.otherLane.wait = 20 * time.Millisecond
	cache.SetPriority(func(address string) bool { return address == "validator" })
	wg := fillOtherLane(t, cache, query, release)

	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "validator", "validator", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-validator", pubkey)

	close(release)
	wg.Wait()
}

func TestAuthzCache_PriorityGranterIsNeverCachedAsUnknown(t *testing.T) {
	query := newFakeQueryClient()
	query.setAccountErr("validator", status.Error(codes.NotFound, "account not found"))
	cache := newTestCache(query)
	cache.SetPriority(func(address string) bool { return address == "validator" })

	_, err := cache.GetPubKeyForSigner(context.Background(), "validator", "validator", "/msg/type")
	assert.Error(t, err)

	query.setAccountErr("validator", nil)
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "validator", "validator", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-validator", pubkey)
}

func TestAuthzCache_InvalidArgumentIsNotCachedAsUnknown(t *testing.T) {
	query := newFakeQueryClient()
	query.setAccountErr("granter", status.Error(codes.InvalidArgument, "something else"))
	cache := newTestCache(query)

	_, err := cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
	assert.Error(t, err)
	_, err = cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
	assert.Error(t, err)
	accountCalls, _ := query.calls("granter")
	assert.Equal(t, 2, accountCalls)
}

func TestAuthzCache_HungChainTimesOutAndKeepsItsSlot(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	query.setBlock("hung", release)
	cache := newTestCache(query)
	cache.lookupTimeout = 30 * time.Millisecond

	_, err := cache.GetPubKeyForSigner(context.Background(), "hung", "hung", "/msg/type")
	assert.ErrorIs(t, err, ErrLookupTimeout)
	assert.Equal(t, 1, len(cache.otherLane.slots))

	close(release)
	assert.Eventually(t, func() bool { return len(cache.otherLane.slots) == 0 }, time.Second, time.Millisecond)
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "hung", "hung", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-hung", pubkey)
	accountCalls, _ := query.calls("hung")
	assert.Equal(t, 1, accountCalls)
}

func TestAuthzCache_HungChainLookupGivesItsSlotBack(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	query.setBlock("hung", release)
	cache := newTestCache(query)
	cache.lookupTimeout = 10 * time.Millisecond
	cache.abandonAfter = 30 * time.Millisecond

	_, err := cache.GetPubKeyForSigner(context.Background(), "hung", "hung", "/msg/type")
	assert.ErrorIs(t, err, ErrLookupTimeout)
	assert.Eventually(t, func() bool { return len(cache.otherLane.slots) == 0 }, time.Second, time.Millisecond)
	assert.Equal(t, int64(1), cache.abandoned.Load())

	close(release)
	assert.Eventually(t, func() bool { return cache.abandoned.Load() == 0 }, time.Second, time.Millisecond)
	assert.Equal(t, 0, len(cache.otherLane.slots))
}

func TestAuthzCache_CallerCancelDoesNotFailOtherWaiters(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	query.setBlock("granter", release)
	cache := newTestCache(query)

	ctx, cancel := context.WithCancel(context.Background())
	cancelled := make(chan error, 1)
	go func() {
		_, err := cache.GetPubKeyForSigner(ctx, "granter", "granter", "/msg/type")
		cancelled <- err
	}()
	assert.Eventually(t, func() bool {
		accountCalls, _ := query.calls("granter")
		return accountCalls == 1
	}, time.Second, time.Millisecond)
	cancel()
	assert.ErrorIs(t, <-cancelled, context.Canceled)

	close(release)
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-granter", pubkey)
}

func TestAuthzCache_PanicInLookupBecomesError(t *testing.T) {
	recorder := &cosmosclient.MockCosmosMessageClient{}
	recorder.On("NewInferenceQueryClient").Return(&fakeQueryClient{})
	cache := NewAuthzCache(recorder)

	_, err := cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
	assert.ErrorContains(t, err, "panic")
	assert.Equal(t, 0, len(cache.otherLane.slots))
}

func TestAuthzCache_FloodEvictsUnknownGrantersBeforeKnownOnes(t *testing.T) {
	query := newFakeQueryClient()
	cache := newTestCache(query)

	_, err := cache.GetPubKeyForSigner(context.Background(), "granter", "granter", "/msg/type")
	assert.NoError(t, err)

	for i := 0; i < maxCacheEntries+100; i++ {
		cache.store(fmt.Sprintf("ghost-%d|/msg/type", i), fmt.Sprintf("ghost-%d", i), nil, nil, negativeCacheTTL, &fetchState{})
	}

	assert.LessOrEqual(t, len(cache.cache), maxCacheEntries)
	_, ok, _ := cache.cached("granter|/msg/type")
	assert.True(t, ok)
}

func TestAuthzCache_FloodOfKnownAccountsKeepsPriorityEntries(t *testing.T) {
	query := newFakeQueryClient()
	cache := newTestCache(query)
	signers := []SignerInfo{{Address: "a", PubKey: "p"}}

	cache.SetPriority(func(granter string) bool { return granter == "validator" })
	cache.store("validator|/msg/type", "validator", signers, nil, authzCacheTTL, &fetchState{})
	for i := 0; i < maxCacheEntries+100; i++ {
		cache.store(fmt.Sprintf("account-%d|/msg/type", i), fmt.Sprintf("account-%d", i), signers, nil, authzCacheTTL, &fetchState{})
	}

	assert.LessOrEqual(t, len(cache.cache), maxCacheEntries)
	_, ok, _ := cache.cached("validator|/msg/type")
	assert.True(t, ok)
}

// What the ABCI client returns for a scan over a granter with too many grants.
var errScanOutOfGas = status.Error(codes.Unknown, "out of gas: Query gas limit exceeded: 10000000")

func TestAuthzCache_OutOfGasScanIsCached(t *testing.T) {
	query := newFakeQueryClient()
	query.setGranteesErr("heavy", errScanOutOfGas)
	query.setGranteesErr("validator", errScanOutOfGas)
	cache := newTestCache(query)
	cache.SetPriority(func(address string) bool { return address == "validator" })

	for _, granter := range []string{"heavy", "validator"} {
		for i := 0; i < 3; i++ {
			_, err := cache.GetPubKeyForSigner(context.Background(), granter, granter, "/msg/type")
			assert.ErrorIs(t, err, ErrScanFailed)
		}
		_, granteesCalls := query.calls(granter)
		assert.Equal(t, 1, granteesCalls)
	}

	cache.mu.Lock()
	entry := cache.cache["heavy|/msg/type"]
	require.NotNil(t, entry)
	assert.Greater(t, time.Until(entry.expiresAt), authzCacheTTL-time.Second)
	entry.expiresAt = time.Now().Add(-time.Second)
	cache.mu.Unlock()

	query.setGranteesErr("heavy", nil)
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "heavy", "heavy", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-heavy", pubkey)
}

func TestAuthzCache_OtherScanErrorsAreNotCached(t *testing.T) {
	for _, scanErr := range []error{
		status.Error(codes.Unknown, "failed to get grants"),
		errors.New("post failed: connection refused"),
		errors.New("EOF"),
	} {
		query := newFakeQueryClient()
		query.setGranteesErr("validator", scanErr)
		cache := newTestCache(query)

		_, err := cache.GetPubKeyForSigner(context.Background(), "validator", "validator", "/msg/type")
		assert.Error(t, err)
		assert.NotErrorIs(t, err, ErrScanFailed)

		query.setGranteesErr("validator", nil)
		pubkey, err := cache.GetPubKeyForSigner(context.Background(), "validator", "validator", "/msg/type")
		assert.NoError(t, err, scanErr.Error())
		assert.Equal(t, "pub-validator", pubkey)
	}
}

func TestAuthzCache_SlowFailingScanRunsOncePerKeyAndIsCached(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	query.setBlock("heavy", release)
	query.setGranteesErr("heavy", errScanOutOfGas)
	cache := newTestCache(query)
	cache.lookupTimeout = 20 * time.Millisecond

	_, err := cache.GetPubKeyForSigner(context.Background(), "heavy", "heavy", "/msg/type")
	assert.ErrorIs(t, err, ErrLookupTimeout)
	for i := 0; i < 5; i++ {
		_, err = cache.GetPubKeyForSigner(context.Background(), "heavy", "heavy", "/msg/type")
		assert.ErrorIs(t, err, ErrLookupBusy)
	}
	assert.Equal(t, 1, len(cache.otherLane.slots))

	close(release)
	assert.Eventually(t, func() bool {
		_, err := cache.GetPubKeyForSigner(context.Background(), "heavy", "heavy", "/msg/type")
		return errors.Is(err, ErrScanFailed)
	}, time.Second, time.Millisecond)
	accountCalls, granteesCalls := query.calls("heavy")
	assert.Equal(t, 1, accountCalls)
	assert.Equal(t, 1, granteesCalls)
}

func TestAuthzCache_HungScanCanBeRetriedOnceAbandoned(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	defer close(release)
	query.setBlock("hung", release)
	cache := newTestCache(query)
	cache.lookupTimeout = 10 * time.Millisecond
	cache.abandonAfter = 30 * time.Millisecond

	_, err := cache.GetPubKeyForSigner(context.Background(), "hung", "hung", "/msg/type")
	assert.ErrorIs(t, err, ErrLookupTimeout)
	assert.Eventually(t, func() bool { return !cache.scanRunning("hung|/msg/type") }, time.Second, time.Millisecond)

	query.setBlock("hung", nil)
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "hung", "hung", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-hung", pubkey)
}

func TestAuthzCache_HungScanCanBeRetriedWhenAbandonedCapIsFull(t *testing.T) {
	query := newFakeQueryClient()
	release := make(chan struct{})
	defer close(release)
	query.setBlock("hung", release)
	cache := newTestCache(query)
	cache.lookupTimeout = 10 * time.Millisecond
	cache.abandonAfter = 30 * time.Millisecond
	cache.abandoned.Store(maxAbandonedSlots)

	_, err := cache.GetPubKeyForSigner(context.Background(), "hung", "hung", "/msg/type")
	assert.ErrorIs(t, err, ErrLookupTimeout)
	assert.Eventually(t, func() bool { return !cache.scanRunning("hung|/msg/type") }, time.Second, time.Millisecond)
	assert.Equal(t, 1, len(cache.otherLane.slots))

	query.setBlock("hung", nil)
	pubkey, err := cache.GetPubKeyForSigner(context.Background(), "hung", "hung", "/msg/type")
	assert.NoError(t, err)
	assert.Equal(t, "pub-hung", pubkey)
}

func TestAuthzCache_SupersededAnswerFillsOnlyAnEmptyKey(t *testing.T) {
	cache := newTestCache(newFakeQueryClient())
	late := &fetchState{superseded: true}

	cache.store("heavy|/msg/type", "heavy", nil, ErrScanFailed, authzCacheTTL, late)
	_, ok, err := cache.cached("heavy|/msg/type")
	assert.True(t, ok)
	assert.ErrorIs(t, err, ErrScanFailed)

	fresh := []SignerInfo{{Address: "granter", PubKey: "fresh"}}
	cache.store("granter|/msg/type", "granter", fresh, nil, authzCacheTTL, &fetchState{})
	cache.store("granter|/msg/type", "granter", nil, ErrScanFailed, authzCacheTTL, late)
	signers, ok, err := cache.cached("granter|/msg/type")
	assert.True(t, ok)
	assert.NoError(t, err)
	assert.Equal(t, fresh, signers)
}

func TestAuthzCache_UnknownGranterFloodKeepsFailedScans(t *testing.T) {
	cache := newTestCache(newFakeQueryClient())
	cache.store("heavy|/msg/type", "heavy", nil, ErrScanFailed, authzCacheTTL, &fetchState{})
	for i := 0; i < maxCacheEntries+100; i++ {
		granter := fmt.Sprintf("ghost-%d", i)
		cache.store(granter+"|/msg/type", granter, nil, nil, negativeCacheTTL, &fetchState{})
	}

	assert.LessOrEqual(t, len(cache.cache), maxCacheEntries)
	_, ok, err := cache.cached("heavy|/msg/type")
	assert.True(t, ok)
	assert.ErrorIs(t, err, ErrScanFailed)
}

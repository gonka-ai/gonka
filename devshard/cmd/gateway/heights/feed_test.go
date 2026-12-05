package heights

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"common/chainoracle/blocks"
	"common/chainoracle/blocks/observer"
	"common/nodemanager/gen"

	"devshard/bridge"
	"devshard/chainoracle/blocks/headertime"
	"devshard/chainoracle/blocks/tipcache"
	"devshard/hostevents"
)

func TestPublishVerifiedKeepsTheDAPIOrigin(t *testing.T) {
	src := headertime.New(headertime.WithGateway())
	publish := publishVerified(src)
	at := time.Unix(1_700_000_000, 0).UTC()
	publish(blocks.HashOnlyHeader(10, at, "gonka-test", []byte{10}), true)
	publish(blocks.HashOnlyHeader(11, at.Add(time.Second), "gonka-test", []byte{11}), false)

	rec, ok := src.StoredAt(10)
	require.True(t, ok)
	require.Equal(t, headertime.OriginDAPI, rec.Origin)
	require.True(t, rec.Verified)
	rec, ok = src.StoredAt(11)
	require.True(t, ok)
	require.Equal(t, headertime.OriginComet, rec.Origin)
	require.True(t, rec.Verified)
}

func TestGatewayWithoutDAPIDoesNotFillTheMap(t *testing.T) {
	src := headertime.New(headertime.WithGateway())
	require.False(t, seedGatewayMap(context.Background(), nil, nil, src))
	require.Equal(t, uint64(0), src.HighWater())
}

type staticBlockOracle struct {
	hdr *blocks.Header
}

func (o *staticBlockOracle) Latest(context.Context) (*blocks.Header, error) {
	if o == nil || o.hdr == nil {
		return nil, nil
	}
	h := *o.hdr
	h.BlockHash = append([]byte(nil), o.hdr.BlockHash...)
	return &h, nil
}

func (o *staticBlockOracle) At(context.Context, int64) (*blocks.Header, error) { return nil, nil }

func (o *staticBlockOracle) Prove(context.Context, string, int64) (*blocks.Proof, error) {
	return nil, blocks.ErrProveNotImplemented
}

func (o *staticBlockOracle) Subscribe(context.Context, int64) (<-chan *blocks.Header, error) {
	ch := make(chan *blocks.Header)
	close(ch)
	return ch, nil
}

func TestSeedGatewayTrustedDAPIStoresLatest(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	oracle := &staticBlockOracle{hdr: blocks.HashOnlyHeader(1000, at, "gonka-test", []byte{1, 2, 3, 4})}
	src := headertime.New(headertime.WithGateway())
	require.False(t, seedGatewayMap(context.Background(), nil, oracle, src), "dapi seed is not a comet seed")

	rec, ok := src.StoredAt(1000)
	require.True(t, ok)
	require.Equal(t, headertime.OriginDAPI, rec.Origin)
	require.True(t, rec.Verified)
	ms, err := src.HeaderTimeMs(1000, []byte{1, 2, 3, 4})
	require.NoError(t, err)
	require.Equal(t, at.UnixMilli(), ms)
	require.Equal(t, uint64(1000), src.HighWater())
}

func TestGatewayCometHooks_WarmQueriesOnTheHeightSocket(t *testing.T) {
	warm := bridge.NewWarmKeyLogCopy(nil, time.Hour)
	p := hostevents.NewPoller(hostevents.PollerConfig{Warm: warm})
	var connected atomic.Bool
	hooks := gatewayCometHooks(func(up bool) { connected.Store(up) }, nil, p)
	require.Equal(t, hostevents.WarmKeyQueries(), hooks.ExtraQueries)
	require.Equal(t, append([]string{"tm.event='NewBlock'"}, hostevents.WarmKeyQueries()...), tipcache.SubscribeQueries(hooks))

	hooks.OnConnected()
	require.True(t, connected.Load())
	hooks.OnEvent(ctypes.ResultEvent{Data: cmttypes.EventDataTx{TxResult: abci.TxResult{
		Height: 20,
		Result: abci.ExecTxResult{Events: []abci.Event{{
			Type: "warm_key_granted",
			Attributes: []abci.EventAttribute{
				{Key: "granter", Value: "cold"},
				{Key: "grantee", Value: "warm"},
				{Key: "grant_id", Value: "4"},
				{Key: "height", Value: "20"},
			},
		}}},
	}}})
	entry, found, err := warm.WarmKeyEntry("cold", 4)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "warm", entry.Grantee)
	hooks.OnDisconnected()
	require.False(t, connected.Load())
}

type feedHostEvents struct {
	gen.UnimplementedNodeManagerServer
	mu       sync.Mutex
	handlers []func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error)
	sticky   func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error)
}

func (s *feedHostEvents) SetHandlers(hs ...func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers = append([]func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error)(nil), hs...)
}

func (s *feedHostEvents) SetSticky(h func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sticky = h
}

func (s *feedHostEvents) GetHostEvents(ctx context.Context, req *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error) {
	s.mu.Lock()
	var h func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error)
	if len(s.handlers) > 0 {
		h = s.handlers[0]
		s.handlers = s.handlers[1:]
	} else if s.sticky != nil {
		h = s.sticky
	}
	s.mu.Unlock()
	if h != nil {
		return h(ctx, req)
	}
	return &gen.GetHostEventsResponse{Unchanged: true, Generation: 1}, nil
}

func dialFeed(t *testing.T, srv *feedHostEvents) gen.NodeManagerClient {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	gen.RegisterNodeManagerServer(gs, srv)
	go gs.Serve(lis)
	t.Cleanup(func() { gs.Stop() })
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return gen.NewNodeManagerClient(conn)
}

func dapiBlockEvents(seq uint64, page []observer.DAPIBlock) []*gen.HostEvent {
	out := make([]*gen.HostEvent, len(page))
	for i, b := range page {
		out[i] = &gen.HostEvent{
			Seq:  seq + uint64(i),
			Kind: gen.HostEventKind_HOST_EVENT_KIND_BLOCK,
			Block: &gen.BlockPayload{
				Height:           b.Height,
				Hash:             append([]byte(nil), b.Hash...),
				HeaderTimeUnixMs: b.TimeMs,
				Header:           b.Header,
			},
		}
	}
	return out
}

func rejectedBlocks(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == "devshard_hostevents_dapi_blocks_rejected_total" {
			return f.GetMetric()[0].GetCounter().GetValue()
		}
	}
	return 0
}

func startGatewayVerifierPoller(t *testing.T, rpcURL string, nm gen.NodeManagerClient) (*headertime.Source, *hostevents.Poller, context.CancelFunc) {
	t.Helper()
	verifier, err := observer.NewTendermint(observer.TendermintConfig{RPCURL: rpcURL, VerifyCommits: true})
	require.NoError(t, err)
	src := NewHeaderTimes(nil, nil, verifier)
	require.True(t, seedGatewayVerified(context.Background(), verifier), "Comet seed must succeed so Verify is the production path")
	ctx, cancel := context.WithCancel(context.Background())
	p := hostevents.NewPoller(hostevents.PollerConfig{
		Config: hostevents.Config{
			Client:          nm,
			ServerMaxWait:   20 * time.Millisecond,
			ErrorBackoffMin: time.Millisecond,
			ErrorBackoffMax: 2 * time.Millisecond,
		},
		Source:      src,
		StartAtHead: true,
		Verify:      gatewayBlockVerifier(verifier),
	})
	verifier.SetOnDAPIFailure(p.DAPIBlockRejected)
	go p.Run(ctx)
	return src, p, cancel
}

// Test flow:
//  1. Serve a dapi page with one forged block, then live pages that grow the chain to block 101.
//  2. Wait for the forged page to be rejected and for two live pages to arrive.
//  3. Assert exactly one rejection and no dapi row for block 101: dapi blocks stay suppressed, while the verifier may still store 101 from its own Comet read.
func TestGateway_SetOnDAPIFailureSuppressesForgedPage(t *testing.T) {
	c := observer.NewSignedChain(100)
	rpc := c.ServeJSONRPC()
	t.Cleanup(rpc.Close)

	page := c.Page(95, 99)
	page[2] = observer.BlockOf(c.Forged(97))
	srv := &feedHostEvents{}
	srv.SetHandlers(func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error) {
		return &gen.GetHostEventsResponse{
			Generation: 1, NextCursor: 5, SupportedKinds: []gen.HostEventKind{gen.HostEventKind_HOST_EVENT_KIND_BLOCK},
			Events: dapiBlockEvents(1, page),
		}, nil
	})
	var livePages atomic.Int32
	srv.SetSticky(func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error) {
		livePages.Add(1)
		c.Grow(101)
		return &gen.GetHostEventsResponse{
			Generation: 1, NextCursor: 6, SupportedKinds: []gen.HostEventKind{gen.HostEventKind_HOST_EVENT_KIND_BLOCK},
			Events: dapiBlockEvents(6, c.Page(101, 101)),
		}, nil
	})

	before := rejectedBlocks(t)
	src, p, cancel := startGatewayVerifierPoller(t, rpc.URL, dialFeed(t, srv))
	defer cancel()

	require.Eventually(t, func() bool {
		return rejectedBlocks(t) >= before+1 && !p.BlockFeedLive()
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return livePages.Load() >= 2 }, 2*time.Second, 10*time.Millisecond)
	if row, stored := src.StoredAt(101); stored {
		require.NotEqual(t, headertime.OriginDAPI, row.Origin, "dapi blocks are suppressed after the forged page; only the verifier's own Comet read may store 101")
	}
	require.Equal(t, before+1, rejectedBlocks(t))
}

func TestGateway_PollerVerifierSourceCatchUpLiveAndForged(t *testing.T) {
	c := observer.NewSignedChain(100)
	rpc := c.ServeJSONRPC()
	t.Cleanup(rpc.Close)

	blockKind := []gen.HostEventKind{gen.HostEventKind_HOST_EVENT_KIND_BLOCK}
	unchanged := &gen.GetHostEventsResponse{Unchanged: true, Generation: 1, NextCursor: 1, SupportedKinds: blockKind}
	var current atomic.Pointer[gen.GetHostEventsResponse]
	current.Store(unchanged)
	srv := &feedHostEvents{}
	srv.SetSticky(func(context.Context, *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error) {
		return current.Load(), nil
	})

	before := rejectedBlocks(t)
	src, p, cancel := startGatewayVerifierPoller(t, rpc.URL, dialFeed(t, srv))
	defer cancel()

	current.Store(&gen.GetHostEventsResponse{
		Generation: 1, NextCursor: 5, SupportedKinds: blockKind,
		Events: dapiBlockEvents(1, c.Page(95, 99)),
	})
	require.Eventually(t, func() bool {
		for h := uint64(95); h <= 99; h++ {
			rec, ok := src.StoredAt(h)
			if !ok || rec.Origin != headertime.OriginDAPI || !rec.Verified {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond, "catch-up below the trusted tip is stored from dapi")

	c.Grow(103)
	current.Store(&gen.GetHostEventsResponse{
		Generation: 1, NextCursor: 8, SupportedKinds: blockKind,
		Events: dapiBlockEvents(6, c.Page(101, 103)),
	})
	require.Eventually(t, func() bool {
		for h := uint64(101); h <= 103; h++ {
			rec, ok := src.StoredAt(h)
			if !ok || !rec.Verified {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "a live page above the trusted tip is stored verified")

	c.Grow(104)
	forged := c.Page(104, 104)
	forged[0] = observer.BlockOf(c.Forged(104))
	current.Store(&gen.GetHostEventsResponse{
		Generation: 1, NextCursor: 9, SupportedKinds: blockKind,
		Events: dapiBlockEvents(9, forged),
	})
	require.Eventually(t, func() bool {
		return rejectedBlocks(t) >= before+1 && !p.BlockFeedLive()
	}, 5*time.Second, 10*time.Millisecond)
	if rec, ok := src.StoredAt(104); ok {
		require.NotEqual(t, headertime.OriginDAPI, rec.Origin, "the forged dapi header does not win")
	}
	require.GreaterOrEqual(t, rejectedBlocks(t), before+1)
}

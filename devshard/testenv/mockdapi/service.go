package mockdapi

import (
	"common/chainoracle/blocks"
	"common/chainoracle/blocks/nmclient"
	"common/nodemanager/gen"
	"context"
	devshardtypes "devshard/types"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"common/chain"
	commonobs "common/observability"
	commonruntimeconfig "common/runtimeconfig"
	"devshard/chainoracle/blocks/observer"
	"devshard/chainoracle/params"
	cosrv "devshard/chainoracle/server"
	"devshard/signing"
	"devshard/testenv/gatewayphase"
	"devshard/testenv/mockchain/adminface"
	"devshard/testenv/mockchain/fetcher"

	"github.com/labstack/echo/v4"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// grpcTracerName is the instrumentation scope for mock-dapi server spans.
const grpcTracerName = "mock-dapi.nodemanager"

// Service runs mock-dapi gRPC + HTTP (chainoracle + /testenv fault proxy).
type Service struct {
	cfg            Config
	paramsSrc      *params.CachedSource
	chainClient    *chain.Client
	phaseSchedule  *gatewayphase.Schedule
	paramsSrv      *params.Server
	nodeManager    *nodeManagerServer
	runtimeFetcher fetcher.SnapshotFetcher
	blockMock      *observer.Mock
	blockSource    blocks.BlockOracle
	admin          *adminface.Client
	versions       *versionStore
	hostEvents     *hostEventRing
	grpcServer     *grpc.Server
	httpEcho       *echo.Echo
}

type mlNodeStats struct {
	Allocations         uint64 `json:"allocations"`
	RequestsReceived    uint64 `json:"requests_received"`
	SuccessfulResponses uint64 `json:"successful_responses"`
	FailedResponses     uint64 `json:"failed_responses"`
	Timeouts            uint64 `json:"timeouts"`
	ReplayHits          uint64 `json:"replay_hits"`
	ReplayMisses        uint64 `json:"replay_misses"`
	Error               string `json:"error,omitempty"`
}

// New connects to mock-chain gRPC and prepares chainoracle surfaces.
func New(ctx context.Context, cfg Config) (*Service, error) {
	if cfg.ChainGRPCAddr == "" {
		return nil, errors.New("mockdapi: ChainGRPCAddr is required")
	}
	if len(cfg.MLNodes) == 0 && cfg.MLEndpoint == "" {
		return nil, errors.New("mockdapi: MLNodes or MLEndpoint is required")
	}
	if cfg.ChainPollInterval <= 0 {
		cfg.ChainPollInterval = time.Second
	}
	if cfg.BlockInterval <= 0 {
		cfg.BlockInterval = time.Second
	}
	if cfg.ChainID == "" {
		cfg.ChainID = "gonka-test"
	}
	if len(cfg.Versions) == 0 {
		cfg.Versions = DefaultConfig().Versions
	}

	conn, err := grpc.NewClient(cfg.ChainGRPCAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, fmt.Errorf("mockdapi: chain grpc dial: %w", err)
	}
	chainClient := chain.NewFromConn(conn)
	adminClient := adminface.NewClient(cfg.ChainTestenvURL)
	runtimeFetcher := fetcher.New(chainClient, adminClient)

	src, err := params.NewCachedSource(ctx, runtimeFetcher, commonruntimeconfig.Snapshot{})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("mockdapi: cached source: %w", err)
	}

	paramsSrv, err := params.NewServer(params.Config{
		Source:     src,
		MLEndpoint: cfg.MLEndpoint,
		MLNodes:    cfg.MLNodes,
		MaxWaitCap: func() time.Duration { return commonruntimeconfig.DefaultMaxWaitCap },
		Log:        slog.Default(),
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	blockMock, err := newBlockMock(cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	var blockSource blocks.BlockOracle = newChainBlocks(chainClient)
	for _, version := range cfg.Versions {
		if devshardtypes.RequiresMainnetHeightProof(version.Name) {
			blockSource, err = nmclient.New(gen.NewNodeManagerClient(conn))
			if err != nil {
				return nil, err
			}
			break
		}
	}
	hostEvents := newHostEventRing()
	nodeManager := newNodeManagerServer(paramsSrv, hostEvents, blockSource, cfg.OmitBlockRoutes, cfg.MLNodes)
	nodeManager.hosts = newHostPools(cfg.MLNodes, cfg.MLNodeHosts, cfg.HostAddrs)

	s := &Service{
		cfg:            cfg,
		paramsSrc:      src,
		chainClient:    chainClient,
		phaseSchedule:  gatewayphase.NewSchedule(cfg.PhaseSchedule),
		paramsSrv:      paramsSrv,
		nodeManager:    nodeManager,
		runtimeFetcher: runtimeFetcher,
		blockMock:      blockMock,
		blockSource:    blockSource,
		admin:          adminClient,
		versions:       newVersionStore(cfg.Versions),
		hostEvents:     hostEvents,
	}
	return s, nil
}

func newBlockMock(cfg Config) (*observer.Mock, error) {
	signer, err := signing.GenerateKey()
	if err != nil {
		return nil, err
	}
	addrBytes, err := blocks.AddressBytes(signer.CompressedPublicKeyBytes())
	if err != nil {
		return nil, err
	}
	mock, err := observer.NewMock(observer.MockConfig{
		ChainID:       cfg.ChainID,
		Validators:    []observer.MockValidator{{Signer: signer, Address: addrBytes, Power: 1}},
		BlockInterval: cfg.BlockInterval,
		Seed:          cfg.BlockSeed,
		Start:         time.Unix(1_700_000_000, 0).UTC(),
		InitialHeight: 1,
	})
	if err != nil {
		return nil, err
	}
	if _, err := mock.AdvanceOne(); err != nil {
		return nil, err
	}
	return mock, nil
}

// Run starts gRPC, HTTP, background poll loops until ctx ends.
func (s *Service) Run(ctx context.Context) error {
	grpcAddr := s.cfg.GRPCAddr
	if grpcAddr == "" {
		grpcAddr = ":9400"
	}
	httpAddr := s.cfg.HTTPAddr
	if httpAddr == "" {
		httpAddr = ":9100"
	}
	grpcL, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("mockdapi grpc listen: %w", err)
	}
	httpL, err := net.Listen("tcp", httpAddr)
	if err != nil {
		return err
	}
	return s.RunOn(ctx, grpcL, httpL)
}

// RunOn serves on pre-bound listeners (tests).
func (s *Service) RunOn(ctx context.Context, grpcL, httpL net.Listener) error {
	if s == nil {
		return errors.New("mockdapi: nil service")
	}
	errCh := make(chan error, 4)
	go func() { errCh <- s.runBlockSync(ctx) }()
	go func() { errCh <- s.blockMock.Run(ctx) }()
	go func() { errCh <- s.serveGRPCOn(ctx, grpcL) }()
	go func() { errCh <- s.serveHTTPOn(ctx, httpL) }()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
		}
	}
}

func (s *Service) runChainPoll(ctx context.Context) error {
	ticker := time.NewTicker(s.cfg.ChainPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := s.paramsSrc.Refresh(ctx); err != nil {
				slog.Warn("mockdapi: chain refresh failed", "err", err)
			}
		}
	}
}

func (s *Service) serveGRPCOn(ctx context.Context, lis net.Listener) error {
	// Continue the caller's trace so AcquireMLNode/ReleaseMLNode logs join the
	// gateway → host → dapi chain on one trace_id / request_id.
	gs := grpc.NewServer(
		grpc.ChainUnaryInterceptor(commonobs.UnaryServerTraceInterceptor(grpcTracerName)),
	)
	gen.RegisterNodeManagerServer(gs, s.nodeManager)
	s.grpcServer = gs
	go func() {
		<-ctx.Done()
		gs.GracefulStop()
	}()
	slog.Info("mock-dapi gRPC listening", "addr", lis.Addr().String())
	return gs.Serve(lis)
}

func (s *Service) serveHTTPOn(ctx context.Context, lis net.Listener) error {
	e := echo.New()
	e.HideBanner = true
	cosrv.Mount(e.Group(""), cosrv.Config{
		Blocks:          s.blockSource,
		OmitBlocks:      s.cfg.OmitBlockRoutes,
		VersionProvider: s.versions,
	})
	e.GET("/testenv/ml-allocations", func(c echo.Context) error {
		return c.JSON(http.StatusOK, s.nodeManager.AllocationCounts())
	})
	e.GET("/testenv/ml-stats", func(c echo.Context) error {
		return c.JSON(http.StatusOK, s.mlNodeStats(c.Request().Context()))
	})
	if s.cfg.BinaryDir != "" {
		mountBinaryFiles(e.Group(""), s.cfg.BinaryDir)
	}
	phaseCfg := gatewayphase.Config{
		BlockHeight: s.cfg.GatewayBlockHeight,
		EpochIndex:  s.cfg.GatewayEpochIndex,
		Schedule:    s.phaseSchedule,
	}
	if s.cfg.GatewayBlockHeight == 0 && s.cfg.GatewayEpochIndex == 0 {
		phaseCfg.Source = s.gatewayPhaseState
	}
	gatewayphase.Mount(e.Group(""), phaseCfg)
	mountTestenvProxy(e.Group(""), s.admin, s.RefreshRuntimeConfig, s.versions, s.hostEvents, s.publishWarmKeyLog)
	mountHostPools(e.Group(""), s.nodeManager.hosts)
	s.httpEcho = e
	e.Server.BaseContext = func(net.Listener) context.Context { return ctx }
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = e.Shutdown(shCtx)
	}()
	slog.Info("mock-dapi HTTP listening", "addr", lis.Addr().String())
	if err := e.Server.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return ctx.Err()
}

func (s *Service) mlNodeStats(ctx context.Context) map[string]mlNodeStats {
	allocations := s.nodeManager.AllocationCounts()
	result := make(map[string]mlNodeStats, len(s.nodeManager.mlNodes))
	client := &http.Client{Timeout: 2 * time.Second}
	for _, node := range s.nodeManager.mlNodes {
		stats := mlNodeStats{Allocations: allocations[node.ID]}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, node.Endpoint+"/testenv/stats", nil)
		if err != nil {
			stats.Error = err.Error()
			result[node.ID] = stats
			continue
		}
		response, err := client.Do(request)
		if err != nil {
			stats.Error = err.Error()
			result[node.ID] = stats
			continue
		}
		if response.StatusCode != http.StatusOK {
			stats.Error = response.Status
			_ = response.Body.Close()
			result[node.ID] = stats
			continue
		}
		var nodeStats struct {
			RequestsReceived    uint64 `json:"requests_received"`
			SuccessfulResponses uint64 `json:"successful_responses"`
			FailedResponses     uint64 `json:"failed_responses"`
			Timeouts            uint64 `json:"timeouts"`
			ReplayHits          uint64 `json:"replay_hits"`
			ReplayMisses        uint64 `json:"replay_misses"`
		}
		if err := json.NewDecoder(response.Body).Decode(&nodeStats); err != nil {
			stats.Error = err.Error()
		} else {
			stats.RequestsReceived = nodeStats.RequestsReceived
			stats.SuccessfulResponses = nodeStats.SuccessfulResponses
			stats.FailedResponses = nodeStats.FailedResponses
			stats.Timeouts = nodeStats.Timeouts
			stats.ReplayHits = nodeStats.ReplayHits
			stats.ReplayMisses = nodeStats.ReplayMisses
		}
		_ = response.Body.Close()
		result[node.ID] = stats
	}
	return result
}

func mountBinaryFiles(g *echo.Group, dir string) {
	g.GET("/testenv/binaries/:name", func(c echo.Context) error {
		name := filepath.Base(c.Param("name"))
		if name == "." || name == ".." || name == string(filepath.Separator) || name == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "invalid binary name")
		}
		return c.File(filepath.Join(dir, name))
	})
}

// gatewayPhaseState reads the live epoch from mock-chain gRPC and the
// participant list from its admin API, which is optional.
func (s *Service) gatewayPhaseState(ctx context.Context) (gatewayphase.State, error) {
	info, err := s.chainClient.InferenceQueryClient().EpochInfo(ctx, &inferencetypes.QueryEpochInfoRequest{})
	if err != nil {
		return gatewayphase.State{}, fmt.Errorf("mock-chain epoch info: %w", err)
	}
	st := gatewayphase.State{
		BlockHeight:         info.BlockHeight,
		EpochIndex:          info.LatestEpoch.Index,
		PoCStartBlockHeight: info.LatestEpoch.PocStartBlockHeight,
	}
	if s.admin == nil || s.admin.BaseURL() == "" {
		return st, nil
	}
	participants, err := s.admin.ListParticipants(ctx)
	if err != nil {
		return gatewayphase.State{}, fmt.Errorf("mock-chain participants: %w", err)
	}
	for _, p := range participants {
		st.Participants = append(st.Participants, gatewayphase.Participant{Address: p.Address, InferenceURL: p.InferenceURL})
	}
	return st, nil
}

// ParamsSource exposes the cached params source for tests.
func (s *Service) ParamsSource() *params.CachedSource {
	if s == nil {
		return nil
	}
	return s.paramsSrc
}

// BlockOracle returns the mock block observer for tests.
func (s *Service) BlockOracle() *observer.Mock {
	if s == nil {
		return nil
	}
	return s.blockMock
}

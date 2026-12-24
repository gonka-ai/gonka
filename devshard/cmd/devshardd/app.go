package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"common/chain"
	"common/chainoracle/blocks"
	"common/httpguard"
	mlnodeclient "common/nodemanager"
	commrc "common/runtimeconfig"
	"common/storage/payloads"
	"common/vocabulary"
	devshardpkg "devshard"
	shardbridge "devshard/bridge"
	devshardbridge "devshard/cmd/devshardd/bridge"
	"devshard/cmd/devshardd/events"
	"devshard/cmd/devshardd/inference"
	"devshard/cmd/devshardd/session"
	chaintx "devshard/cmd/devshardd/tx"
	"devshard/cmd/devshardd/video"
	"devshard/host"
	"devshard/hostevents"
	"devshard/runtimeparams"
	devshardserver "devshard/server"
	"devshard/signing"
	devshardstorage "devshard/storage"
	"devshard/transport"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
)

const (
	sessionEpochRetain = devshardstorage.DefaultEpochRetain
	videoDirectory     = "videos"
	noClientTimeout    = 0
)

// isInvalidVideoVoted makes a video that fails its check count as an invalid vote. Until it is on, such a check is only logged. See docs/video-generation.md for what must hold first.
const isInvalidVideoVoted = false

type chainEventsRunner interface {
	Start(context.Context) error
}

type devshardApp struct {
	server        appHTTPServer
	adminServer   appHTTPServer
	adminAddr     string
	chainEvents   chainEventsRunner
	port          int
	lifecycle     *lifecycleState
	shutdownGrace time.Duration
	storageErrors <-chan error
	close         func()
}

type chainRuntime struct {
	client      *chain.Client
	identity    *chainIdentity
	chainEvents *chainEventBridge
	signer      *signing.Secp256k1Signer
}

type closeStack []func()

func (s *closeStack) Add(fn func()) {
	*s = append(*s, fn)
}

func (s closeStack) Close() {
	for i := len(s) - 1; i >= 0; i-- {
		s[i]()
	}
}

func buildApp(ctx context.Context, cfg runtimeConfig) (_ *devshardApp, err error) {
	if err := requireHADeploymentStorage(); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir %s: %w", cfg.DataDir, err)
	}

	// Wire the dial-time SSRF guard before anything can dial out. Guarded
	// clients read the flag per dial, so this also covers the package-level
	// validation.PayloadRetrievalClient constructed at init.
	httpguard.SetAllowPrivate(cfg.AllowPrivateAddresses)
	if cfg.AllowPrivateAddresses {
		slog.Warn("SSRF guard disabled: dials to private/internal addresses are allowed",
			"env", "DEVSHARD_ALLOW_PRIVATE_ADDRESSES")
	}

	var closers closeStack
	defer func() {
		if err != nil {
			closers.Close()
		}
	}()

	chainRuntime, err := buildChainRuntime(ctx, cfg.Node)
	if err != nil {
		return nil, err
	}

	mlClient, err := buildMLNodeClient(cfg.NodeManagerAddr)
	if err != nil {
		return nil, err
	}
	closers.Add(func() { mlClient.Close() })

	payloadDir := filepath.Join(cfg.DataDir, "payloads")
	payloadStore, payloadClose, err := payloads.Open(ctx, payloads.OpenConfig{Dir: payloadDir, CompressFiles: cfg.CompressPayloadFiles})
	if err != nil {
		return nil, fmt.Errorf("payload store: %w", err)
	}
	closers.Add(payloadClose)

	videoRelay := newVideoRelay(cfg)
	manager, err := buildHostManager(ctx, cfg, chainRuntime, mlClient, payloadStore, videoRelay, &closers)
	if err != nil {
		return nil, err
	}

	lifecycle := newLifecycleState()
	e := buildServer(lifecycle)
	var admin *echo.Echo
	if cfg.AdminAddr != "" {
		admin = buildAdminServer(lifecycle, manager.StorageReady, manager.StorageProof, manager.RecoveryProgressSnapshot, func() {
			// Stop taking leases before the peers close, and cancel fetches
			// still on those peers. A validation that already has the
			// payload keeps its context and may vote.
			host.StopValidationEnqueue()
			transport.ReleaseOutboundPeerConns()
			manager.ClosePeerRPC()
		})
	}
	manager.Register(e.Group(""))
	if videoRelay != nil {
		videoRelay.Register(e.Group(""))
	}
	startMemoryLog(ctx, manager)
	chainRuntime.chainEvents.OnReady(func(ready bool) {
		lifecycle.SetReady(ready)
		manager.SetCometConnected(ready)
	})
	var adminServer appHTTPServer
	if admin != nil {
		adminServer = admin
	}

	return &devshardApp{
		server:        h2cPublicServer{e},
		adminServer:   adminServer,
		adminAddr:     cfg.AdminAddr,
		chainEvents:   chainRuntime.chainEvents,
		port:          cfg.Port,
		lifecycle:     lifecycle,
		shutdownGrace: cfg.ShutdownGrace,
		storageErrors: manager.StorageFatalErrors(),
		close:         closers.Close,
	}, nil
}

func buildChainRuntime(ctx context.Context, nodeConfig ChainNodeConfig) (*chainRuntime, error) {
	slog.Info("chain node",
		"grpc_url", nodeConfig.ChainGrpcUrl,
		"rpc_url", nodeConfig.ChainRpcUrl,
		"keyring_backend", nodeConfig.KeyringBackend,
		"keyring_dir", nodeConfig.KeyringDir)

	kr, err := buildKeyring(nodeConfig)
	if err != nil {
		return nil, fmt.Errorf("keyring: %w", err)
	}

	apiAccount, err := buildApiAccount(kr, nodeConfig)
	if err != nil {
		return nil, fmt.Errorf("api account: %w", err)
	}

	chainClient, err := chain.NewWithQueryFallback(nodeConfig.ChainGrpcUrl, nodeConfig.ChainRpcUrl)
	if err != nil {
		return nil, fmt.Errorf("chain client: %w", err)
	}
	chainID, err := resolveChainID(ctx, chainClient, nodeConfig.ChainID)
	if err != nil {
		return nil, fmt.Errorf("chain id: %w", err)
	}

	infoPath, err := signerInfoPath(nodeConfig, apiAccount.SignerRecord.Name)
	if err != nil {
		return nil, fmt.Errorf("keyring file: %w", err)
	}
	payloadSigner, err := signing.NewCachedCosmosSigner(kr, apiAccount.SignerRecord.Name, infoPath)
	if err != nil {
		return nil, fmt.Errorf("payload signer: %w", err)
	}

	identity, err := newChainIdentity(chainClient, apiAccount, payloadSigner)
	if err != nil {
		return nil, fmt.Errorf("chain identity: %w", err)
	}

	signer, err := signing.NewSignerFromKeyring(kr, apiAccount.SignerRecord.Name)
	if err != nil {
		return nil, fmt.Errorf("devshard signer: %w", err)
	}

	txMgr, err := chaintx.New(chainClient.Conn(), kr, identity.GetSignerAddress(), nodeConfig.SignerKeyName, chainID)
	if err != nil {
		return nil, fmt.Errorf("tx manager: %w", err)
	}

	chainEvents, err := newChainEventBridge(ctx, nodeConfig.ChainRpcUrl, chainClient, chaintx.NewDisputeSubmitter(txMgr))
	if err != nil {
		return nil, fmt.Errorf("chain events: %w", err)
	}
	return &chainRuntime{
		client:      chainClient,
		identity:    identity,
		chainEvents: chainEvents,
		signer:      signer,
	}, nil
}

func buildMLNodeClient(addr string) (*mlnodeclient.Client, error) {
	slog.Info("nodemanager", "addr", addr)
	mlClient, err := mlnodeclient.NewClient(addr)
	if err != nil {
		return nil, fmt.Errorf("mlnode client: %w", err)
	}
	return mlClient, nil
}

func buildMLNodeManager(ctx context.Context) *mlnodeclient.Manager {
	ttl := mlnodeclient.DefaultCacheTTL
	if v := os.Getenv("MLNODE_CACHE_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			ttl = d
		}
	}
	mgr := mlnodeclient.NewManager(ttl)
	mgr.Start(ctx)
	slog.Info("mlnode cache", "ttl", ttl)
	return mgr
}

// buildMLNodeCapacityCache polls ListNodeCapacity via mlClient to bound the
// passive-fallback path (see mlnodeclient.Cache). Old dapi builds that do not
// implement the RPC leave the cache unobserved, so fallback stays unbounded.
func buildMLNodeCapacityCache(ctx context.Context, mlClient *mlnodeclient.Client) *mlnodeclient.Cache {
	cache := mlnodeclient.NewCache(mlClient.NodeManagerClient(), mlnodeclient.CacheOptions{})
	cache.Start(ctx)
	return cache
}

func newLeaseOwner(address string) (devshardstorage.LeaseOwner, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return devshardstorage.LeaseOwner{}, fmt.Errorf("validation lease identity: %w", err)
	}
	hostname, err := os.Hostname()
	if err != nil {
		slog.Warn("devshardd: hostname unavailable for validation leases", "error", err)
		hostname = ""
	}
	return devshardstorage.LeaseOwner{
		Address:    address,
		InstanceID: id.String(),
		Hostname:   hostname,
	}, nil
}

func buildHostManager(
	ctx context.Context,
	cfg runtimeConfig,
	chainRuntime *chainRuntime,
	mlClient *mlnodeclient.Client,
	payloadStore payloads.Storage,
	videoRelay *video.Relay,
	closers *closeStack,
) (*session.HostManager, error) {
	availabilityTracker := devshardpkg.NewAvailabilityTracker(true, 0, 0)
	seedAvailabilityFromChain(ctx, chainRuntime.client, availabilityTracker)

	paramsSetup, err := newParamsProvider(ctx, chainRuntime.client, mlClient, availabilityTracker, slog.Default())
	if err != nil {
		return nil, fmt.Errorf("runtime params provider: %w", err)
	}
	closers.Add(paramsSetup.close)

	phase := chainRuntime.chainEvents.Phase()
	chainBridge := chainRuntime.chainEvents.Bridge()
	chainParams := paramsSetup.Provider
	mlNodeMgr := buildMLNodeManager(ctx)
	mlNodeCapacity := buildMLNodeCapacityCache(ctx, mlClient)
	vocabularySizes := vocabulary.NewResolver(chainBridge)
	eng := inference.NewEngine(mlClient, mlNodeMgr, mlNodeCapacity, payloadStore, chainParams, phase, cfg.LogprobsOptimizationEnabled, vocabularySizes)
	videos, err := video.NewLibrary(filepath.Join(cfg.DataDir, videoDirectory))
	if err != nil {
		return nil, err
	}
	videoRunner := video.NewRunner(videos, inference.NewNoRedirectClient(noClientTimeout))
	eng.UseVideos(videoRunner)

	instanceAddr := chainRuntime.identity.GetSignerAddress()
	leaseOwner, err := newLeaseOwner(instanceAddr)
	if err != nil {
		return nil, err
	}
	slog.Info("devshardd: validation lease identity",
		"instance_address", leaseOwner.Address,
		"instance_id", leaseOwner.InstanceID,
		"hostname", leaseOwner.Hostname,
	)

	hostInfoCached := shardbridge.NewCachingHostInfo(chainBridge)
	thresholds := inference.NewValidationThresholdResolver(paramsSetup.Provider, chainBridge)
	validator := inference.NewValidator(
		hostInfoCached,
		chainRuntime.identity,
		eng,
		phase,
		cfg.RuntimeVersion,
		chainParams,
		thresholds,
		vocabularySizes,
		cfg.VoteFalseOnFetchFailure,
		cfg.TapeValidation,
	)
	validator.SetTapeSettings(cfg.TapeSettings)
	validator.SetTapeChain(chainBridge)
	validator.SetPayloadRPC(chainRuntime.signer, transport.RPCEndpointsFromEnv())
	closers.Add(validator.ClosePayloadClients)

	innerStore, err := devshardstorage.NewStorage(ctx, cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("devshard storage: %w", err)
	}
	store := devshardstorage.NewManagedStorage(innerStore, sessionEpochRetain, chainParams)
	closers.Add(func() { _ = store.Close() })
	if credits, ok := devshardstorage.AsValidationCreditStore(store); ok {
		eng.UseSharedValidationCredits(credits, instanceAddr)
		slog.Info("devshardd: validation credits are shared across replicas", "participant", instanceAddr)
	}

	leaseValidator := inference.NewLeaseValidator(validator, phase, store, leaseOwner, cfg.ValidationLeaseTTL)

	// warmBridge lets lazy bind fall back to escrow_cache (populated by the
	// host-events long-poll warm) when the live chain escrow query is
	// unavailable. Only the session/bind read path is cache-aware for GetEscrow;
	// settlement keep using the live chainBridge. GetHostInfo is a 1-minute
	// Participant URL cache shared with validation.
	warmBridge := devshardbridge.NewCachingEscrowBridge(hostInfoCached, store, slog.Default())

	manager := session.NewHostManager(
		store,
		chainRuntime.signer,
		eng,
		leaseValidator,
		leaseValidator,
		cfg.RuntimeVersion,
		warmBridge,
		payloadStore,
		chainRuntime.identity,
	)
	manager.SetAvailabilityProvider(availabilityTracker)
	manager.SetMaxNonceProvider(runtimeparams.MaxNonceFromSnapshot(chainParams))
	manager.SetParamsProvider(runtimeparams.FromSnapshot(chainParams))
	manager.SetBinaryVersion(cfg.BinaryLogVersion)
	manager.SetVideos(videos)
	manager.SetVideoSteps(videoRunner)
	if videoRelay != nil {
		validator.UseVideoChecks(inference.VideoChecks{
			Checker:        video.NewChecker(videoRelay, inference.NewNoRedirectClient(noClientTimeout)),
			Randomness:     manager.VideoRandomness,
			IsInvalidVoted: isInvalidVideoVoted,
		})
	}
	if err := manager.SetHeightSyncFromEnv(ctx, chainRuntime.client, mlClient.NodeManagerClient()); err != nil {
		return nil, fmt.Errorf("height sync oracle: %w", err)
	}
	closers.Add(manager.CloseHeightSync)
	chainBridge.OnSettlementFinalizedHandler(manager.HandleSettlementFinalized)

	// Close hosts before the epoch-change cancel so LIFO shutdown cancels
	// epoch callbacks first. Do not use manager.Close(): store close and
	// height-sync close are already on this stack.
	closers.Add(manager.CloseHosts)
	closers.Add(manager.ClosePeerRPC)

	// Single epoch clock: runtime-config OnEpochChange (dapi long-poll or
	// chain-poll fallback) advances phase + managed-storage horizon, then
	// prunes DB and drops old payload epochs. evict closes in-memory hosts
	// for those epochs. Boot uses evict=false: prune runs before StartRecovery,
	// so recovery never lists rows PruneOnce already dropped and there is
	// nothing to evict from a just-rebuilt map. Live OnEpochChange uses
	// evict=true because sessions are already in RAM.
	applyEpoch := func(newEpoch uint64, pruneAsync, evict bool) {
		phase.SetEpoch(newEpoch)
		store.ObserveEpoch(newEpoch)
		if pruneAsync {
			store.PruneOnceAsync(ctx)
		} else {
			store.PruneOnce(ctx)
		}
		if evict {
			if cutoff := store.PruneCutoff(); cutoff > 0 {
				manager.EvictBefore(cutoff)
			}
		}
		if newEpoch >= sessionEpochRetain+1 {
			expiredPayloadEpoch := newEpoch - sessionEpochRetain
			if err := payloadStore.DropEpoch(ctx, expiredPayloadEpoch); err != nil {
				logCleanupError("payload epoch cleanup failed", err)
			}
		}
		if err := videos.RemoveExpired(time.Now()); err != nil {
			logCleanupError("video cleanup failed", err)
		}
	}
	if cancel := chainParams.OnEpochChange(func(_, newEpoch uint64) {
		applyEpoch(newEpoch, true, true)
	}); cancel != nil {
		closers.Add(cancel)
	}
	// Initial snapshot apply does not fire OnEpochChange; seed clocks and
	// prune before recovery so the backlog is already retention-trimmed.
	if epoch := chainParams.CurrentEpochID(); epoch > 0 {
		applyEpoch(epoch, false, false)
	} else if boot := phase.EpochID(); boot > 0 {
		applyEpoch(boot, false, false)
	} else {
		store.Start()
	}

	startHostEventsWarm(ctx, cfg, chainBridge, hostInfoCached, mlClient, store, manager.HandleSettlementFinalized, instanceAddr, closers)

	// Recovery used to run inline here, so a host with a large backlog kept the
	// listener closed and answered 502 until every session was rebuilt. Run it
	// in the background instead: /ready stays false until the backlog drains,
	// and any session requested before its turn is recovered on demand.
	closers.Add(manager.StartRecovery(ctx))
	// A validation-obs or sealed-index rebuild interrupted after its clear
	// leaves those rows empty, and recovery will not retry once a snapshot exists.
	closers.Add(manager.WaitRecoveryRepairs)

	validationRetry := session.NewValidationRetryLoop(store, validator, manager, phase, leaseOwner)
	validationRetry.WithInterval(cfg.ValidationRetryInterval)
	validationRetry.WithLeaseTTL(cfg.ValidationLeaseTTL)
	validationRetryCtx, cancelValidationRetry := context.WithCancel(ctx)
	validationRetryDone := make(chan struct{})
	closers.Add(func() {
		cancelValidationRetry()
		<-validationRetryDone
	})
	go func() {
		defer close(validationRetryDone)
		validationRetry.Run(validationRetryCtx)
	}()

	// Height-sync still needs Comet headers. Prune/evict stay on OnEpochChange.
	chainRuntime.chainEvents.OnNewBlock(func(_ context.Context, e events.NewBlockEvent) {
		slog.Debug("chain events: new block",
			"height", e.BlockHeight,
			"hash_len", len(e.BlockHash),
			"chain_id", e.ChainID)
		manager.ObserveChainHeader(blocks.HashOnlyHeader(e.BlockHeight, e.Time, e.ChainID, e.BlockHash))
	})

	return manager, nil
}

// startHostEventsWarm registers directory warm on chain escrow-created
// (the websocket already fetched the escrow) and, when enabled, the DAPI
// GetHostEvents long-poll. Neither path starts a host or stamps a runtime
// version. Disabled long-poll is a no-op against an old dapi that returns
// Unimplemented; lazy escrow create remains the fallback for never-warmed ids.
func startHostEventsWarm(
	ctx context.Context,
	cfg runtimeConfig,
	chainBridge *devshardbridge.ChainBridge,
	queryBridge shardbridge.MainnetBridge,
	mlClient *mlnodeclient.Client,
	store devshardstorage.Storage,
	onSettled func(escrowID string) error,
	localAddr string,
	closers *closeStack,
) {
	if queryBridge == nil {
		queryBridge = chainBridge
	}
	sink := newEscrowWarmSink(queryBridge, store, slog.Default(), onSettled, localAddr)
	chainBridge.OnEscrowCreatedHandler(func(info shardbridge.EscrowInfo) error {
		return sink.WarmFromInfo(&info)
	})
	if !cfg.HostEventsEnabled {
		slog.Info("hostevents: escrow long-poll warm disabled (DEVSHARD_HOST_EVENTS_ENABLED=false); chain create events still warm escrow_cache")
		return
	}
	hostCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	closers.Add(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		slog.Info("hostevents: starting escrow long-poll warm", "node_manager_addr", cfg.NodeManagerAddr)
		hostevents.Run(hostCtx, hostevents.Config{
			Client: mlClient.NodeManagerClient(),
			Log:    slog.Default(),
		}, sink)
	}()
}

// newVideoRelay returns nil when the ML nodes have no address of this host. It then checks no videos.
func newVideoRelay(cfg runtimeConfig) *video.Relay {
	if cfg.MLCallbackURL == "" {
		slog.Warn("devshardd: videos of other hosts are not checked: the ML nodes need this host's address", "env", mlCallbackURLEnv)
		return nil
	}
	return video.NewRelay(cfg.MLCallbackURL + devshardpkg.VersionedRoutePrefix(cfg.RuntimeVersion))
}

const availabilitySeedTimeout = 3 * time.Second

func seedAvailabilityFromChain(ctx context.Context, chainClient *chain.Client, tracker *devshardpkg.AvailabilityTracker) {
	if chainClient == nil || tracker == nil {
		return
	}
	seedCtx, cancel := context.WithTimeout(ctx, availabilitySeedTimeout)
	defer cancel()

	snap, err := commrc.NewChainFetcher(chainClient).FetchSnapshot(seedCtx)
	if err != nil {
		slog.Warn("availability seed: chain Params query failed; keeping optimistic seed", "err", err)
		return
	}
	tracker.Record(snap.DevshardRequestsEnabled, time.Now().Unix(), 0)
	slog.Info("availability seed: applied from chain", "devshard_requests_enabled", snap.DevshardRequestsEnabled)
}

func logCleanupError(msg string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	slog.Warn(msg, "error", err)
}

type appHTTPServer interface {
	Start(string) error
	Close() error
	Shutdown(context.Context) error
}

// h2cPublicServer is the session listen. versiond dials that port with
// http2.Transport. StartH2C enables cleartext HTTP/2 on the Server so
// Shutdown waits for in-flight streams.
type h2cPublicServer struct{ *echo.Echo }

func (s h2cPublicServer) Start(address string) error {
	return devshardserver.StartH2C(s.Echo, address)
}

func (a *devshardApp) Run(ctx context.Context) error {
	defer a.close()

	appCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	chainEventsErrCh := make(chan error, 1)
	go func() {
		chainEventsErrCh <- a.chainEvents.Start(appCtx)
	}()

	// Loopback only. versiond dials 127.0.0.1; the port is not a published hop.
	addr := fmt.Sprintf("127.0.0.1:%d", a.port)
	type serverError struct {
		name string
		err  error
	}
	errCh := make(chan serverError, 2)
	startServer := func(name string, server appHTTPServer, addr string) {
		go func() {
			slog.Info("listening", "server", name, "addr", addr)
			if err := server.Start(addr); err != nil && err != http.ErrServerClosed {
				errCh <- serverError{name: name, err: err}
			}
		}()
	}
	startServer("public", a.server, addr)
	if a.adminServer != nil {
		startServer("admin", a.adminServer, a.adminAddr)
	}

	var runErr error
	chainEventsStopped := false
	forceShutdown := false
	select {
	case <-ctx.Done():
		slog.Info("shutdown requested")
	case err := <-errCh:
		runErr = fmt.Errorf("%s server error: %w", err.name, err.err)
	case err := <-chainEventsErrCh:
		chainEventsStopped = true
		if err != nil {
			runErr = fmt.Errorf("chain events listener: %w", err)
		} else {
			runErr = fmt.Errorf("chain events listener stopped")
		}
	case err := <-a.storageErrors:
		runErr = fmt.Errorf("terminal storage failure: %w", err)
		forceShutdown = true
	}

	a.lifecycle.StartDrain()
	cancel()
	if forceShutdown {
		_ = a.server.Close()
		if a.adminServer != nil {
			_ = a.adminServer.Close()
		}
		slog.Warn("devshardd stopped after terminal storage failure")
		return runErr
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), a.shutdownGrace)
	defer shutdownCancel()
	_ = a.server.Shutdown(shutdownCtx)
	if a.adminServer != nil {
		_ = a.adminServer.Shutdown(shutdownCtx)
	}
	if !chainEventsStopped {
		select {
		case err := <-chainEventsErrCh:
			if err != nil && runErr == nil {
				runErr = fmt.Errorf("chain events listener: %w", err)
			}
		case <-shutdownCtx.Done():
			slog.Warn("chain events listener did not stop before shutdown timeout")
		}
	}
	slog.Info("devshardd stopped")
	return runErr
}

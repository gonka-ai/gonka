package main

import (
	"context"
	"decentralized-api/apiconfig"
	"decentralized-api/broker"
	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/internal/bls"
	"decentralized-api/internal/event_listener"
	"decentralized-api/internal/mlnodeping"
	"decentralized-api/internal/modelmanager"
	"decentralized-api/internal/nats/server"
	adminserver "decentralized-api/internal/server/admin"
	mlserver "decentralized-api/internal/server/mlnode"
	pserver "decentralized-api/internal/server/public"
	"decentralized-api/mlnodeclient"
	"decentralized-api/payloadstorage"
	"decentralized-api/poc"
	"decentralized-api/poc/artifacts"
	"decentralized-api/poc/earlyshare"
	"decentralized-api/statsstorage"
	"decentralized-api/upgrade"
	"net"

	nmgen "common/nodemanager/gen"
	commonobs "common/observability"
	"decentralized-api/nodemanager"

	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	"common/httpguard"
	"common/logging"
	"decentralized-api/observability"
	"decentralized-api/participant"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/productscience/inference/x/inference/types"
)

// envAllowPrivateAddresses disables the dial-time SSRF guard on outbound dials to
// participant-controlled URLs. Set true only in local dev / docker-compose / e2e,
// where participants register docker-internal hostnames that resolve to private
// IPs. Production leaves it unset (default false = private targets blocked).
const envAllowPrivateAddresses = "DAPI_ALLOW_PRIVATE_ADDRESSES"

// envBool parses a boolean env var. Unset or unparseable values return fallback.
func envBool(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

// buildEarlyShareGuard constructs the DAPI-only early-share guard from config.
// Returns nil (a valid disabled guard) when disabled or when the local sqlite
// database is unavailable.
func buildEarlyShareGuard(configManager *apiconfig.ConfigManager) *poc.EarlyShareGuard {
	esgCfg := configManager.GetEarlyShareGuardConfig()
	cfg := earlyshare.Config{
		Mode:                  earlyshare.Mode(esgCfg.Mode),
		FirstFraction:         esgCfg.FirstFraction,
		ThresholdRatio:        esgCfg.ThresholdRatio,
		RequireInclusionProof: esgCfg.RequireInclusionProof,
		InclusionSampleSize:   esgCfg.InclusionSampleSize,
	}.Normalized()
	if !cfg.Enabled() {
		return nil
	}

	sqlDb := configManager.SqlDb()
	if sqlDb == nil || sqlDb.GetDb() == nil {
		logging.Warn("Early-share guard enabled but sqlite db unavailable; disabling", types.PoC)
		return nil
	}

	store := earlyshare.NewStore(sqlDb.GetDb())
	if err := store.EnsureSchema(context.Background()); err != nil {
		logging.Error("Failed to initialize early-share guard schema; disabling", types.PoC, "error", err)
		return nil
	}
	return poc.NewEarlyShareGuard(cfg, store)
}

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "status" {
		logging.WithNoopLogger(func() (interface{}, error) {
			configManager, err := apiconfig.LoadDefaultConfigManager()
			if err != nil {
				log.Fatalf("Error loading config: %v", err)
			}
			returnStatus(configManager)
			return nil, nil
		})

		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "pre-upgrade" {
		os.Exit(1)
	}

	observability.InstallLogger(os.Getenv("LOG_FORMAT"))

	// Init installs the W3C propagator even with OTel disabled, which is what
	// lets inbound traceparent metadata reach the acquire/release log lines.
	shutdownObs, err := observability.Init(context.Background(), observability.Config{
		ServiceName: observability.ServiceName,
	})
	if err != nil {
		log.Printf("observability init: %v", err)
	}
	if shutdownObs != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := shutdownObs(shutdownCtx); err != nil {
				log.Printf("observability shutdown: %v", err)
			}
		}()
	}

	configManager, err := apiconfig.LoadDefaultConfigManager()
	if err != nil {
		log.Fatalf("Error loading config: %v", err)
	}

	if configManager.GetApiConfig().TestMode {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}

	// Wire the dial-time SSRF guard before anything can dial out. Guarded
	// clients read the flag per dial, so this covers clients built later
	// (notably poc.ProofClient, constructed per PoC validation round).
	allowPrivateAddresses := envBool(envAllowPrivateAddresses, false)
	httpguard.SetAllowPrivate(allowPrivateAddresses)
	if allowPrivateAddresses {
		slog.Warn("SSRF guard disabled: dials to private/internal addresses are allowed",
			"env", envAllowPrivateAddresses)
	}

	natssrv := server.NewServer(configManager.GetNatsConfig())
	if err := natssrv.Start(); err != nil {
		panic(err)
	}

	recorder, err := cosmosclient.NewInferenceCosmosClientWithRetry(
		context.Background(),
		"gonka",
		20,
		5*time.Second,
		configManager,
	)
	if err != nil {
		panic(err)
	}

	// Version sync is handled later in the event processing loop when blockchain is fully ready
	// This prevents EOF errors during startup from breaking the entire application

	chainPhaseTracker := &chainphase.ChainPhaseTracker{}
	// NOTE: getParams is waiting for rpc to be ready, don't add request before it
	params, err := getParams(context.Background(), *recorder)
	if err != nil {
		logging.Error("Failed to get params", types.System, "error", err)
		return
	}
	chainPhaseTracker.UpdateEpochParams(*params.Params.EpochParams)

	participantInfo, err := participant.NewCurrentParticipantInfo(recorder)
	if err != nil {
		logging.Error("Failed to get participant info", types.Participants, "error", err)
		return
	}
	chainBridge := broker.NewBrokerChainBridgeImpl(recorder, configManager.GetChainNodeConfig().Url)
	nodeBroker := broker.NewBroker(chainBridge, chainPhaseTracker, participantInfo, configManager.GetApiConfig().PoCCallbackUrl, &mlnodeclient.HttpClientFactory{}, configManager)

	nodes := configManager.GetNodes()
	for _, node := range nodes {
		responseChan := nodeBroker.LoadNodeToBroker(&node)
		if responseChan != nil {
			response := <-responseChan
			if response.Error != nil {
				logging.Error("Failed to load node to broker. Skipping", types.Nodes, "node_id", node.Id, "error", response.Error)
			} else if response.Node == nil {
				logging.Error("Failed to load node to broker, response.Node == nil and response.Error == nil. Skipping", types.Nodes, "node_id", node.Id)
			} else {
				logging.Info("Successfully loaded node to broker", types.Nodes, "node_id", response.Node.Id)
			}
		}
	}

	if err := participant.RegisterParticipantIfNeeded(recorder, configManager); err != nil {
		logging.Error("Failed to register participant", types.Participants, "error", err)
		return
	}

	logging.Debug("Initializing PoC off-chain validator",
		types.PoC, "name", recorder.GetApiAccount().SignerAccount.Name,
		"address", participantInfo.GetAddress(),
		"pubkey", participantInfo.GetPubKey())

	// DAPI-only early-share guard (disabled by default). When enabled it reuses
	// the embedded sqlite db for local persistence. See
	// proposals/poc/early-share-guard-dapi.md.
	earlyGuard := buildEarlyShareGuard(configManager)

	// Shared managed artifact store for off-chain PoC (used by the validator,
	// commit worker, and the mlnode/public servers). Manages per-height
	// directories with automatic pruning (retains last 10). Created before the
	// validator so the event listener never observes a partially wired validator.
	artifactStore := artifacts.NewManagedArtifactStore("/root/.dapi/data/poc-artifacts", 10)
	defer artifactStore.Close()

	// Prune early-share guard checkpoints on the same stage cadence as artifacts.
	if earlyGuard.Enabled() {
		artifactStore.AddPruneHook(func(stage int64) {
			earlyGuard.DeleteStage(context.Background(), stage)
		})
	}

	offChainValidator := poc.NewOffChainValidator(
		recorder,
		nodeBroker,
		chainPhaseTracker,
		configManager.GetApiConfig().PoCCallbackUrl,
		participantInfo.GetPubKey(),
		participantInfo.GetAddress(),
		configManager.GetChainNodeConfig().Url,
		poc.DefaultValidationConfig(),
		earlyGuard,
		artifactStore,
	)
	logging.Info("PoC off-chain validator initialized", types.PoC, "earlyShareGuardEnabled", earlyGuard.Enabled())

	// Create a cancellable context for the entire system
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // Ensure resources are cleaned up

	// Start periodic config auto-flush of dynamic data to DB
	configManager.StartAutoFlush(ctx, 60*time.Second)

	// Optional off-chain inference stats storage (PostgreSQL-backed when PGHOST is configured).
	statsStore, err := statsstorage.NewStatsStorage(ctx)
	if err != nil {
		logging.Error("Failed to initialize stats storage", types.System, "error", err)
		return
	}
	if statsStore != nil {
		defer statsStore.Close()
	}

	blsManager := bls.NewBlsManager(*recorder)
	if db := configManager.SqlDb().GetDb(); db != nil {
		if err := blsManager.SetDealerOpeningsDB(db); err != nil {
			logging.Warn("Failed to initialize dealer openings persistence", types.BLS, "error", err)
		}
	}
	hostEventRing := apiconfig.NewHostEventRing(0, uint64(time.Now().UnixNano()))
	const hostEventDataDir = "/root/.dapi/data"
	storeCtx, storeCancel := context.WithTimeout(ctx, 15*time.Second)
	hostStore, err := event_listener.NewHostEventStore(storeCtx, event_listener.HostEventStoreConfig{
		Writer:  participantInfo.GetAddress(),
		DataDir: hostEventDataDir,
	})
	storeCancel()
	if err != nil {
		log.Fatalf("Failed to open host event store: %v", err)
	}
	defer hostStore.Close()
	escrowLoadTracker := broker.NewEscrowLoadTracker(0)
	chainOracle, err := pserver.NewChainOracle(configManager.GetChainNodeConfig().Url)
	if err != nil {
		logging.Error("Failed to create chainoracle", types.Server, "error", err)
	}
	listenerOpts := []event_listener.EventListenerOption{
		event_listener.WithStatsStorage(statsStore),
		event_listener.WithHostEventRing(hostEventRing),
		event_listener.WithHostEventPersistence(hostStore, hostEventDataDir),
		event_listener.WithEscrowQuerier(event_listener.NewChainEscrowQuerier(recorder)),
	}
	if chainOracle != nil {
		o := chainOracle
		listenerOpts = append(listenerOpts, event_listener.WithOnNewBlockHeader(func(info chainphase.BlockInfo) {
			if err := o.ObserveHex(info.Height, info.Hash, info.Time, info.ChainID); err != nil {
				logging.Warn("chainoracle observe", types.EventProcessing, "error", err, "height", info.Height)
			}
		}))
	}
	listener := event_listener.NewEventListener(
		configManager,
		offChainValidator,
		nodeBroker,
		*recorder,
		chainPhaseTracker,
		cancel,
		blsManager,
		listenerOpts...,
	)
	go listener.Start(ctx)

	mlnodeBackgroundManager := modelmanager.NewMLNodeBackgroundManager(
		configManager,
		chainPhaseTracker,
		nodeBroker,
		&mlnodeclient.HttpClientFactory{},
		30*time.Minute,
	)
	go mlnodeBackgroundManager.Start(ctx)

	mlnodePingJob := mlnodeping.New(nodeBroker, mlnodeping.Config{
		Disabled: configManager.GetApiConfig().MLNodePingDisabled,
	})
	mlnodePingJob.Start(ctx)

	addr := fmt.Sprintf(":%v", configManager.GetApiConfig().PublicServerPort)
	logging.Info("start public server on addr", types.Server, "addr", addr)

	// Bridge external block queue
	blockQueue := pserver.NewBlockQueue(recorder, configManager.SqlDb().GetDb())

	// Shared payload storage for both public and admin servers
	// Uses PostgreSQL if PGHOST is set and accessible, otherwise file-based
	// ManagedStorage provides read caching + automatic epoch pruning (retains last 3 epochs)
	payloadStore := payloadstorage.NewManagedStorage(
		payloadstorage.NewPayloadStorage(ctx, "/root/.dapi/data/inference"),
		3,             // retain current + 2 previous epochs
		3*time.Minute, // cache TTL
	)

	// Create commit worker for time-based artifact commits and weight distribution
	// Worker owns flush lifecycle, commits periodically (not per-request), and handles distribution
	batchingCfg := configManager.GetTxBatchingConfig()
	commitInterval := time.Duration(batchingCfg.PocCommitIntervalSeconds) * time.Second
	commitWorker := poc.NewCommitWorker(artifactStore, recorder, chainPhaseTracker, participantInfo.GetAddress(), commitInterval)
	defer commitWorker.Close()

	publicOpts := []pserver.ServerOption{
		pserver.WithArtifactStore(artifactStore),
		pserver.WithStatsStorage(statsStore),
	}
	if chainOracle != nil {
		publicOpts = append(publicOpts, pserver.WithChainOracle(chainOracle))
	}
	publicServer := pserver.NewServer(
		nodeBroker,
		configManager,
		recorder,
		blockQueue,
		chainPhaseTracker,
		payloadStore,
		publicOpts...,
	)

	publicServer.Start(addr)

	addr = fmt.Sprintf(":%v", configManager.GetApiConfig().MLServerPort)
	logging.Info("start ml server on addr", types.Server, "addr", addr)
	mlServer := mlserver.NewServer(recorder, nodeBroker, mlserver.WithArtifactStore(artifactStore), mlserver.WithConfigManager(configManager))
	mlServer.Start(addr)

	addr = fmt.Sprintf(":%v", configManager.GetApiConfig().AdminServerPort)
	logging.Info("start admin server on addr", types.Server, "addr", addr)
	adminServer := adminserver.NewServer(recorder, nodeBroker, configManager, blockQueue, payloadStore)
	adminServer.Start(addr)

	nmGrpcPort := configManager.GetApiConfig().NodeManagerGrpcPort
	if nmGrpcPort == 0 {
		nmGrpcPort = 9400
	}
	// Negative ports explicitly disable the NodeManager gRPC server.
	if nmGrpcPort > 0 {
		// Same interceptor mock-dapi registers: continue the caller's trace and
		// bind x-request-id so stage=mlnode_acquire/release lines join Loki.
		nmGrpcServer := grpc.NewServer(
			grpc.ChainUnaryInterceptor(commonobs.UnaryServerTraceInterceptor("decentralized-api.nodemanager")),
		)
		nmOpts := []nodemanager.ServerOption{
			nodemanager.WithHostEventRing(hostEventRing),
			nodemanager.WithHostEventLog(hostStore),
			nodemanager.WithEscrowLoadTracker(escrowLoadTracker),
		}
		if feed := listener.HostEventFeed(); feed != nil {
			nmOpts = append(nmOpts, nodemanager.WithHostEventStatus(feed))
		}
		// Guard like the HTTP mount below: a nil *observer.Oracle passed as an
		// interface is not nil, so GetBlockHeader would answer NotFound for a
		// disabled oracle instead of FailedPrecondition.
		if chainOracle != nil {
			nmOpts = append(nmOpts, nodemanager.WithBlockOracle(chainOracle))
		}
		nmgen.RegisterNodeManagerServer(nmGrpcServer, nodemanager.NewServer(nodeBroker, configManager, chainPhaseTracker, nmOpts...))
		reflection.Register(nmGrpcServer)
		nodeManagerAddr := fmt.Sprintf(":%v", nmGrpcPort)
		nmLis, err := net.Listen("tcp", nodeManagerAddr)
		if err != nil {
			log.Fatalf("node manager failed to listen on %v: %v", nodeManagerAddr, err)
		}
		go func() {
			logging.Info("start node manager gRPC server", types.Server, "nodeManagerAddr", nodeManagerAddr)
			if err := nmGrpcServer.Serve(nmLis); err != nil {
				log.Fatalf("node manager gRPC server failed: %v", err)
			}
		}()
	}

	logging.Info("Servers started", types.Server, "addr", addr)

	<-ctx.Done()
	mlnodePingJob.Stop()

	ctxFlush, cancelFlush := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelFlush()
	logging.Info("Flushing config to the DB on app exit", types.Config)
	_ = configManager.FlushNow(ctxFlush)

	// Close DB gracefully. When an upgrade file was just published, stay alive
	// afterwards so cosmovisor's poller is the only CheckUpdate caller.
	if db := configManager.SqlDb().GetDb(); db != nil {
		_ = db.Close()
	}

	upgrade.FinishUpgradeForCosmovisor()
	os.Exit(1) // Exit with an error for cosmovisor to restart the process
}

func returnStatus(configManager *apiconfig.ConfigManager) {
	height := configManager.GetHeight()
	status := map[string]interface{}{
		"sync_info": map[string]string{
			"latest_block_height": strconv.FormatInt(height, 10),
		},
	}
	jsonData, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(jsonData))
	os.Exit(0)
}

func getParams(ctx context.Context, transactionRecorder cosmosclient.InferenceCosmosClient) (*types.QueryParamsResponse, error) {
	var params *types.QueryParamsResponse
	var err error
	for i := 0; i < 10; i++ {
		params, err = transactionRecorder.NewInferenceQueryClient().Params(ctx, &types.QueryParamsRequest{})
		if err == nil {
			return params, nil
		}

		if strings.HasPrefix(err.Error(), "rpc error: code = Unknown desc = inference is not ready") {
			logging.Info("Inference not ready, retrying...", types.System, "attempt", i+1, "error", err)
			time.Sleep(2 * time.Second) // Try a longer wait for specific inference delays
			continue
		}
		// If not an RPC error, log and return early
		logging.Error("Failed to get chain params", types.System, "error", err)
		return nil, err
	}
	logging.Error("Exhausted all retries to get chain params", types.System, "error", err)
	return nil, err
}

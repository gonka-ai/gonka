package admin

import (
	"decentralized-api/apiconfig"
	"decentralized-api/broker"
	cosmos_client "decentralized-api/cosmosclient"
	"decentralized-api/internal/server/middleware"
	pserver "decentralized-api/internal/server/public"
	"decentralized-api/payloadstorage"
	"net/http"
	_ "net/http/pprof"
	"sync"

	"github.com/cosmos/cosmos-sdk/x/feegrant"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	blstypes "github.com/productscience/inference/x/bls/types"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	authztypes "github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	v1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/labstack/echo/v4"
	"github.com/productscience/inference/app"
	collateraltypes "github.com/productscience/inference/x/collateral/types"
	"github.com/productscience/inference/x/inference/types"
	restrictionstypes "github.com/productscience/inference/x/restrictions/types"
)

// Server serves the admin API. It holds nodeChanges while a request changes a node in the broker and in the saved config, so both apply concurrent requests in the same order.
type Server struct {
	e              *echo.Echo
	nodeBroker     *broker.Broker
	configManager  *apiconfig.ConfigManager
	recorder       cosmos_client.CosmosMessageClient
	cdc            *codec.ProtoCodec
	blockQueue     *pserver.BridgeQueue
	payloadStorage payloadstorage.PayloadStorage
	nodeChanges    sync.Mutex
}

func NewServer(
	recorder cosmos_client.CosmosMessageClient,
	nodeBroker *broker.Broker,
	configManager *apiconfig.ConfigManager,
	blockQueue *pserver.BridgeQueue,
	payloadStorage payloadstorage.PayloadStorage) *Server {
	cdc := getCodec()

	e := echo.New()
	e.HTTPErrorHandler = middleware.TransparentErrorHandler
	s := &Server{
		e:              e,
		nodeBroker:     nodeBroker,
		configManager:  configManager,
		recorder:       recorder,
		cdc:            cdc,
		blockQueue:     blockQueue,
		payloadStorage: payloadStorage,
	}

	e.Use(middleware.LoggingMiddleware)
	e.Any("/debug/pprof/*", echo.WrapHandler(http.DefaultServeMux))
	g := e.Group("/admin/v1/")

	g.POST("nodes", s.createNewNode)
	g.POST("nodes/batch", s.createNewNodes)
	// For explicit updates, also allow PUT on a single node
	g.PUT("nodes/:id", s.createNewNode)
	g.GET("nodes/upgrade-status", s.getUpgradeStatus)
	g.POST("nodes/version-status", s.postVersionStatus)
	g.GET("nodes", s.getNodes)
	g.DELETE("nodes/:id", s.deleteNode)
	g.POST("nodes/:id/enable", s.enableNode)
	g.POST("nodes/:id/disable", s.disableNode)

	g.POST("unit-of-compute-price-proposal", s.postUnitOfComputePriceProposal)
	g.GET("unit-of-compute-price-proposal", s.getUnitOfComputePriceProposal)

	g.POST("models", s.registerModel)
	g.POST("tx/send", s.sendTransaction)

	g.POST("bls/request", blsRequestDeprecated)

	// Export DB state (human-readable JSON) for admin purposes
	g.GET("export/db", s.exportDb)

	// Return current unsanitized config as JSON
	g.GET("config", s.getConfig)
	g.GET("devshard/versions", s.getDevshardVersionOverrides)
	g.POST("devshard/versions", s.postDevshardVersionOverride)
	g.DELETE("devshard/versions", s.deleteDevshardVersionOverride)

	// Manual validation recovery and claim endpoint
	g.POST("claim-reward/recover", s.postClaimRewardRecover)

	// EXPERIMENTAL: Setup and health report endpoint for participant onboarding
	g.GET("setup/report", s.getSetupReport)

	g.GET("epoch-fee-budget", s.getEpochFeeBudget)

	// Bridge
	g.POST("bridge/block", s.postBridgeBlock)

	// Payload storage for testing (allows testermint to store payloads directly)
	g.POST("payloads", s.storePayload)

	return s
}

func getCodec() *codec.ProtoCodec {
	interfaceRegistry := codectypes.NewInterfaceRegistry()
	app.RegisterLegacyModules(interfaceRegistry)
	types.RegisterInterfaces(interfaceRegistry)
	banktypes.RegisterInterfaces(interfaceRegistry)
	authztypes.RegisterInterfaces(interfaceRegistry)
	feegrant.RegisterInterfaces(interfaceRegistry)
	v1.RegisterInterfaces(interfaceRegistry)
	upgradetypes.RegisterInterfaces(interfaceRegistry)
	collateraltypes.RegisterInterfaces(interfaceRegistry)
	restrictionstypes.RegisterInterfaces(interfaceRegistry)
	blstypes.RegisterInterfaces(interfaceRegistry)
	cdc := codec.NewProtoCodec(interfaceRegistry)
	return cdc
}

func (s *Server) Start(addr string) {
	go s.e.Start(addr)
}

// getConfig returns the current configuration as JSON (unsanitized)
func (s *Server) getConfig(c echo.Context) error {
	cfg := s.configManager.GetConfig()
	return c.JSONPretty(200, cfg, "  ")
}

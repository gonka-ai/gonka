package heights

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"common/chain"
	"common/chainoracle/blocks"
	"common/chainoracle/blocks/observer"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"

	"devshard/bridge"
	"devshard/chainoracle/blocks/headertime"
	"devshard/chainoracle/blocks/tipcache"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/hostevents"
	"devshard/logging"
)

// FeedConfig is the gateway's one GetHostEvents loop and the header-time map it writes.
type FeedConfig struct {
	Source          *headertime.Source
	Verified        blocks.BlockOracle
	Chain           *chain.Client
	NodeManagerAddr string
	StorageDir      string
}

// StartFeed runs the shared block and warm-key poller on the header-time map.
// When parent is the height follower, warm-key queries share its Comet socket.
// A nil parent still polls node-manager and does not open a Comet subscription.
// A node-manager dial that fails is logged; the gateway still serves.
func StartFeed(parent *Oracle, cfg FeedConfig) (*Oracle, error) {
	oracle := parent
	if oracle == nil {
		oracle = &Oracle{}
	}
	if oracle.feedCtx == nil {
		feedCtx, stopFeed := context.WithCancel(context.Background())
		oracle.feedCtx = feedCtx
		oracle.closers = append(oracle.closers, stopFeed)
	}
	if oracle.nmClient == nil {
		lookup, client, closeNodeManager, err := nodeManagerOracle(cfg.NodeManagerAddr)
		if err != nil {
			logging.Warn("the block feed has no node-manager",
				logkey.Subsystem, "heightsync", logkey.Addr, strings.TrimSpace(cfg.NodeManagerAddr), logkey.Error, err)
		} else {
			oracle.nodeManager = lookup
			oracle.nmClient = client
			if closeNodeManager != nil {
				oracle.closers = append(oracle.closers, closeNodeManager)
			}
		}
	}

	attachHeaderTimeCache(cfg.Source, cfg.StorageDir)
	oracle.headerTimes = cfg.Source
	verifier, _ := cfg.Verified.(*observer.Oracle)
	cometTrusted := seedGatewayMap(oracle.feedCtx, verifier, oracle.nodeManager, cfg.Source)

	addr := strings.TrimSpace(cfg.NodeManagerAddr)
	if oracle.nmClient != nil {
		logging.Info(hostevents.TrustedWarmKeyMessage(addr),
			logkey.Subsystem, "heightsync", logkey.Addr, addr)
	} else if addr == "" {
		logging.Info(hostevents.TrustedWarmKeyMessage(""),
			logkey.Subsystem, "heightsync")
	}

	trustDAPI := oracle.nmClient != nil && !cometTrusted
	var verify hostevents.BlockVerifier
	if cometTrusted {
		verify = gatewayBlockVerifier(verifier)
	}
	poller := hostevents.NewPoller(hostevents.PollerConfig{
		Config:         hostevents.Config{Client: oracle.nmClient},
		Source:         cfg.Source,
		TrustWarmFeed:  oracle.nmClient != nil,
		Warm:           bridge.WarmKeyCopyFor(cfg.Chain),
		BlocksVerified: trustDAPI,
		StartAtHead:    oracle.nmClient != nil,
		Verify:         verify,
	})
	if verifier != nil && verify != nil {
		verifier.SetOnDAPIFailure(poller.DAPIBlockRejected)
	}
	oracle.poller = poller
	if oracle.cometRPC != "" && !oracle.cometOn {
		var setConnected func(bool)
		if oracle.reading != nil {
			setConnected = oracle.reading.SetCometConnected
		}
		oracle.startComet(gatewayCometHooks(setConnected, func(h *blocks.Header) {
			observeCometHeader(oracle, verifier, h)
		}, poller))
	}
	go poller.Run(oracle.feedCtx)
	return oracle, nil
}

func attachHeaderTimeCache(src *headertime.Source, storageDir string) {
	if src == nil || strings.TrimSpace(storageDir) == "" {
		return
	}
	path := filepath.Join(storageDir, headertime.SQLiteFileName)
	cache, err := headertime.OpenCache(context.Background(), path)
	if err != nil {
		logging.Warn("header times: cache unavailable",
			logkey.Subsystem, "heightsync", logkey.Addr, path, logkey.Error, err)
		return
	}
	src.SetCache(cache)
}

// publishVerified writes a header the oracle verified into the map. A dapi
// header keeps the dapi origin. A live Comet header is comet, not a filler read.
func publishVerified(src *headertime.Source) func(*blocks.Header, bool) {
	return func(h *blocks.Header, fromDAPI bool) {
		if src == nil {
			return
		}
		origin := headertime.OriginComet
		if fromDAPI {
			origin = headertime.OriginDAPI
		}
		src.Observe(h, origin, true)
	}
}

// gatewayBlockVerifier is the poller's check for dapi BLOCK pages when Comet
// seed succeeded. Without a verifier the caller trusts dapi directly.
func gatewayBlockVerifier(verifier *observer.Oracle) hostevents.BlockVerifier {
	if verifier == nil {
		return nil
	}
	return verifier
}

// seedGatewayMap stores one trusted tip before the poller starts. Comet
// commit verification wins when it works. If it does not, and dapi is
// configured, its latest header is trusted. The map may stay empty.
func seedGatewayMap(ctx context.Context, verifier *observer.Oracle, dapi blocks.BlockOracle, src *headertime.Source) (cometTrusted bool) {
	if seedGatewayVerified(ctx, verifier) {
		return true
	}
	seedGatewayTrustedDAPI(ctx, dapi, src)
	return false
}

func seedGatewayVerified(ctx context.Context, verifier *observer.Oracle) bool {
	if verifier == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	header, err := verifier.Trusted(ctx)
	if err != nil || header == nil {
		logging.Warn("header times: trusted comet seed",
			logkey.Subsystem, "heightsync", logkey.Error, err)
		return false
	}
	logging.Info("header times: seeded trusted comet header",
		logkey.Subsystem, "heightsync", logkey.Height, header.Height)
	return true
}

func seedGatewayTrustedDAPI(ctx context.Context, oracle blocks.BlockOracle, src *headertime.Source) bool {
	if oracle == nil || src == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	header, err := oracle.Latest(ctx)
	if err != nil || header == nil || header.Height <= 0 || blocks.IsDummyHeader(header) {
		logging.Warn("header times: trusted dapi seed",
			logkey.Subsystem, "heightsync", logkey.Error, err)
		return false
	}
	src.Observe(header, headertime.OriginDAPI, true)
	logging.Info("header times: seeded trusted dapi header",
		logkey.Subsystem, "heightsync", logkey.Height, header.Height)
	return true
}

func gatewayCometHooks(setConnected func(bool), onHeader func(*blocks.Header), poller *hostevents.Poller) tipcache.CometHooks {
	return tipcache.CometHooks{
		OnConnected: func() {
			if setConnected != nil {
				setConnected(true)
			}
			if poller != nil {
				poller.OnCometConnected()
			}
		},
		OnDisconnected: func() {
			if setConnected != nil {
				setConnected(false)
			}
		},
		OnHeader: func(h *blocks.Header) {
			if poller != nil && h != nil {
				poller.NoteCometHeight(h.Height)
			}
			if onHeader != nil {
				onHeader(h)
			}
		},
		OnEvent: func(result ctypes.ResultEvent) {
			if poller != nil {
				poller.OfferCometWarm(hostevents.WarmKeysFromResult(result))
			}
		},
		ExtraQueries: hostevents.WarmKeyQueries(),
	}
}

func observeCometHeader(oracle *Oracle, verifier *observer.Oracle, header *blocks.Header) {
	if verifier != nil {
		verifier.Observe(header)
		return
	}
	if oracle != nil && oracle.headerTimes != nil {
		oracle.headerTimes.Observe(header, headertime.OriginComet, false)
	}
}

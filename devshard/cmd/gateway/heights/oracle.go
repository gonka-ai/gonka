package heights

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"common/chain"
	"common/chainoracle/blocks"
	"common/chainoracle/blocks/nmclient"
	"common/nodemanager"
	"common/nodemanager/gen"

	"devshard/chainoracle/blocks/direct"
	"devshard/chainoracle/blocks/failover"
	"devshard/chainoracle/blocks/headertime"
	"devshard/chainoracle/blocks/tipcache"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/hostevents"
	"devshard/logging"
)

// OracleSources are the places a follower can read mainnet from; every one is optional.
type OracleSources struct {
	NodeManagerAddr string
	CometRPC        string
	Chain           *chain.Client
	// DeferComet leaves the websocket unsubscribed until StartFeed adds the
	// warm-key queries to that same socket. The block feed must not open a second one.
	DeferComet bool
}

// Oracle is the gateway's own reading of mainnet. See README.md, "What it owns".
type Oracle struct {
	blocks.BlockOracle

	closeOnce   sync.Once
	closers     []func()
	cometRPC    string
	cache       *tipcache.Cache
	reading     *failover.Oracle
	nodeManager blocks.BlockOracle
	nmClient    gen.NodeManagerClient
	feedCtx     context.Context
	cometOn     bool
	headerTimes *headertime.Source
	poller      *hostevents.Poller
}

// NewOracle returns nil when the follower is off or has nothing to follow.
func NewOracle(settings config.HeightSync, sources OracleSources) (*Oracle, error) {
	if !settings.Enabled || !settings.ChainOracle {
		return nil, nil
	}
	nodeManager, nmClient, closeNodeManager, err := nodeManagerOracle(sources.NodeManagerAddr)
	if err != nil {
		return nil, err
	}
	var chainOracle blocks.BlockOracle
	if sources.Chain != nil {
		chainOracle = direct.NewFromChain(sources.Chain)
	}
	cometRPC := strings.TrimSpace(sources.CometRPC)
	if nodeManager == nil && chainOracle == nil && cometRPC == "" {
		if closeNodeManager != nil {
			closeNodeManager()
		}
		return nil, nil
	}

	cache := tipcache.New(failover.CometMaxAge)
	reading := failover.New(cache, nodeManager, chainOracle)
	feedCtx, stopFeed := context.WithCancel(context.Background())
	oracle := &Oracle{
		BlockOracle: reading,
		cometRPC:    cometRPC,
		cache:       cache,
		reading:     reading,
		nodeManager: nodeManager,
		nmClient:    nmClient,
		feedCtx:     feedCtx,
	}
	oracle.closers = append(oracle.closers, stopFeed)
	if closeNodeManager != nil {
		oracle.closers = append(oracle.closers, closeNodeManager)
	}
	if cometRPC != "" && !sources.DeferComet {
		oracle.startComet(tipcache.CometHooks{
			OnConnected:    func() { reading.SetCometConnected(true) },
			OnDisconnected: func() { reading.SetCometConnected(false) },
		})
	}
	logging.Info("height follower enabled", logkey.Subsystem, "heightsync",
		logkey.NodeManager, nodeManager != nil, logkey.DirectChain, chainOracle != nil, logkey.CometRPC, cometRPC != "")
	return oracle, nil
}

func (o *Oracle) Close() error {
	if o == nil {
		return nil
	}
	o.closeOnce.Do(func() {
		for _, closeFeed := range o.closers {
			closeFeed()
		}
		if o.headerTimes != nil {
			_ = o.headerTimes.CloseCache()
		}
	})
	return nil
}

// HeaderTimeView is the debug snapshot of the shared block feed. A nil oracle reports an empty view.
func (o *Oracle) HeaderTimeView() hostevents.HeaderTimeView {
	if o == nil || o.poller == nil {
		return hostevents.HeaderTimeView{}
	}
	return o.poller.HeaderTimeView()
}

func (o *Oracle) startComet(hooks tipcache.CometHooks) {
	if o == nil || o.cometOn || o.cometRPC == "" || o.cache == nil || o.feedCtx == nil {
		return
	}
	o.cometOn = true
	if err := tipcache.StartCometWithHooks(o.feedCtx, o.cometRPC, o.cache, hooks); err != nil {
		logging.Warn("the height follower has no block feed",
			logkey.Subsystem, "heightsync", logkey.Error, err)
	}
}

func nodeManagerOracle(addr string) (blocks.BlockOracle, gen.NodeManagerClient, func(), error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, nil, nil, nil
	}
	client, err := nodemanager.NewClient(addr)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("height follower node-manager dial: %w", err)
	}
	lookup, err := nmclient.New(client.NodeManagerClient())
	if err != nil {
		_ = client.Close()
		return nil, nil, nil, err
	}
	return lookup, client.NodeManagerClient(), func() { _ = client.Close() }, nil
}

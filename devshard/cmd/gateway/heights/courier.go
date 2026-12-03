// Package heights carries mainnet height into the escrow's log. See README.md.
package heights

import (
	"devshard/cmd/gateway/config"
	"devshard/heightsync"
	"devshard/transport"
)

// BuildCourier builds the envelope the gateway's host clients carry, or nil when height sync is off.
func BuildCourier(settings config.HeightSync, follower *Oracle) *transport.ClientConfig {
	if !settings.Enabled {
		return nil
	}
	peerTips := transport.NewHeightSyncPeerTips()
	scheduler := heightsync.MustNewAnchorScheduler(
		uint64(settings.AnchorK), uint64(settings.AnchorSlots),
		heightsync.NewPeerTipOracleSource(peerTips, peerTips.Freshness),
	)
	courier := &transport.ClientConfig{HeightSync: scheduler, HeightSyncPeerTips: peerTips}
	if follower != nil {
		courier.HeightSyncLogOracle = follower
	}
	return courier
}

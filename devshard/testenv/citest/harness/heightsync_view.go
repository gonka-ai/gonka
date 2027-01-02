package harness

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"devshard/heightsync"
	"devshard/hostevents"

	"github.com/stretchr/testify/require"
)

const (
	debugHeightSyncRoute       = "/v1/debug/heightsync"
	heightSyncViewPollInterval = 2 * time.Second
)

type HeightSyncTip struct {
	Slot   uint32 `json:"slot"`
	Height uint64 `json:"height"`
	Fresh  bool   `json:"fresh"`
}

type HeightSyncPeerSeen struct {
	Observer uint32 `json:"observer"`
	Count    int    `json:"count"`
}

type HeightSyncView struct {
	DevshardID          string               `json:"devshard_id"`
	Tips                []HeightSyncTip      `json:"tips"`
	CadenceCounts       map[string]uint64    `json:"cadence_counts"`
	AbandonedTurns      uint64               `json:"abandoned_turns"`
	PeerSeen            []HeightSyncPeerSeen `json:"peer_seen"`
	AnchorsLastSealed   *struct{}            `json:"anchors_last_sealed"`
	BlocksWithoutAnchor uint64               `json:"blocks_without_anchor"`
}

func (view HeightSyncView) HeightSpread() (uint64, bool) {
	if len(view.Tips) == 0 {
		return 0, false
	}
	lowest, highest := view.Tips[0].Height, view.Tips[0].Height
	for _, tip := range view.Tips[1:] {
		lowest, highest = min(lowest, tip.Height), max(highest, tip.Height)
	}
	return highest - lowest, true
}

func (view HeightSyncView) FreshTips() int { return view.countTips(true) }

func (view HeightSyncView) StaleTips() int { return view.countTips(false) }

func (view HeightSyncView) countTips(fresh bool) int {
	count := 0
	for _, tip := range view.Tips {
		if tip.Fresh == fresh {
			count++
		}
	}
	return count
}

func (view HeightSyncView) CadenceCount(event heightsync.CadenceEventKind) uint64 {
	return view.CadenceCounts[string(event)]
}

func GetHeightSyncViews(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string) []HeightSyncView {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	var body struct {
		Escrows []HeightSyncView `json:"escrows"`
	}
	require.NoError(t, getGatewayJSONWithKey(client, strings.TrimRight(gatewayURL, "/")+debugHeightSyncRoute, adminAPIKey, &body))
	return body.Escrows
}

func GetHeightSyncView(t *testing.T, client *http.Client, gatewayURL, adminAPIKey, escrowID string) (HeightSyncView, bool) {
	t.Helper()
	for _, view := range GetHeightSyncViews(t, client, gatewayURL, adminAPIKey) {
		if view.DevshardID == escrowID {
			return view, true
		}
	}
	return HeightSyncView{}, false
}

func WaitHeightSyncView(t *testing.T, client *http.Client, gatewayURL, escrowID string, timeout time.Duration, accept func(HeightSyncView) bool) HeightSyncView {
	t.Helper()
	var last HeightSyncView
	listed := false
	ok := AssertEventually(t, timeout, heightSyncViewPollInterval, func() bool {
		last, listed = GetHeightSyncView(t, client, gatewayURL, TestenvAdminAPIKey, escrowID)
		return listed && accept(last)
	})
	require.True(t, ok, "height-sync view of escrow %s not accepted within %s (listed=%t): %+v", escrowID, timeout, listed, last)
	return last
}

type gatewayDebugHeaderTime struct {
	HeaderTime hostevents.HeaderTimeView `json:"header_time"`
}

func GetGatewayHeaderTime(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string) hostevents.HeaderTimeView {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	var body gatewayDebugHeaderTime
	require.NoError(t, getGatewayJSONWithKey(client, strings.TrimRight(gatewayURL, "/")+debugHeightSyncRoute, adminAPIKey, &body))
	return body.HeaderTime
}

func WaitGatewayHeaderTime(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, timeout time.Duration, pred func(hostevents.HeaderTimeView) bool) hostevents.HeaderTimeView {
	t.Helper()
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	var last hostevents.HeaderTimeView
	ok := AssertEventually(t, timeout, 500*time.Millisecond, func() bool {
		last = GetGatewayHeaderTime(t, client, gatewayURL, adminAPIKey)
		return pred(last)
	})
	require.True(t, ok, "gateway header_time predicate not met within %s: high_water=%d tip_height=%d tip_origin=%s tip_verified=%v block_feed_live=%v",
		timeout, last.HighWater, last.TipHeight, last.TipOrigin, last.TipVerified, last.BlockFeedLive)
	return last
}

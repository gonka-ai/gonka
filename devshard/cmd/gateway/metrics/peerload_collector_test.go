package metrics

import (
	"testing"
	"time"

	"devshard/cmd/gateway/peerload"
)

type fakePeerLoadSource struct {
	view *peerload.View
}

func (f fakePeerLoadSource) View() *peerload.View { return f.view }

func (f fakePeerLoadSource) HandshakeCounts() map[peerload.HandshakeResult]uint64 {
	return map[peerload.HandshakeResult]uint64{peerload.HandshakeFingerprint: 2}
}

// Test flow:
//  1. Register the collector over a view holding one fresh peer's load.
//  2. Gather.
//  3. Assert the discount, the foreign load, the last-seen age and the handshake count are exported.
func TestPeerLoadCollectorExportsTheDiscount(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	view := peerload.NewView(30*time.Second, func(string, string) (int64, int64) { return 1000, 100 }, func() time.Time { return now })
	view.Store(peerload.PeerID{Address: "gonka1a", Instance: "one"}, []peerload.HostLoad{{Participant: "gonka1host", Model: "model", InflightInputTokens: 500}}, now.UnixMilli())
	telemetry := New()
	telemetry.Register(NewPeerLoadCollector(fakePeerLoadSource{view: view}, func() bool { return false }))

	hostLabels := labels{"participant": "gonka1host", "model": "model"}
	discount := matching(family(t, telemetry, "devshard_gateway_peer_discount").GetMetric(), hostLabels)
	if discount == nil || discount.GetGauge().GetValue() != 0.5 {
		t.Fatalf("discount = %v, want 0.5", discount)
	}
	foreign := matching(family(t, telemetry, "devshard_gateway_peer_foreign_load_share").GetMetric(), hostLabels)
	if foreign == nil || foreign.GetGauge().GetValue() != 0.5 {
		t.Fatalf("foreign = %v, want 0.5", foreign)
	}
	lastSeen := matching(family(t, telemetry, "devshard_gateway_peer_last_seen_seconds").GetMetric(), labels{"peer": "gonka1a", "peer_instance": "one"})
	if lastSeen == nil || lastSeen.GetGauge().GetValue() != 0 {
		t.Fatalf("last seen = %v, want 0", lastSeen)
	}
	handshakes := matching(family(t, telemetry, "devshard_gateway_peer_handshakes_total").GetMetric(), labels{"result": string(peerload.HandshakeFingerprint)})
	if handshakes == nil || handshakes.GetCounter().GetValue() != 2 {
		t.Fatalf("handshakes = %v, want 2", handshakes)
	}
}

// Test flow:
//  1. Register the collector with a switch that reads off, gather, and read the sharing gauge.
//  2. Flip the switch on and gather again.
//  3. Assert the gauge reads 0 and then 1, following the switch at each scrape.
func TestPeerLoadCollectorExportsWhetherSharingIsOn(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	view := peerload.NewView(30*time.Second, func(string, string) (int64, int64) { return 1000, 100 }, func() time.Time { return now })
	sharing := false
	telemetry := New()
	telemetry.Register(NewPeerLoadCollector(fakePeerLoadSource{view: view}, func() bool { return sharing }))

	read := func() float64 {
		metric := family(t, telemetry, "devshard_gateway_peer_load_sharing_enabled").GetMetric()
		if len(metric) != 1 {
			t.Fatalf("sharing gauge has %d series, want 1", len(metric))
		}
		return metric[0].GetGauge().GetValue()
	}
	if got := read(); got != 0 {
		t.Fatalf("sharing gauge = %v with the switch off, want 0", got)
	}
	sharing = true
	if got := read(); got != 1 {
		t.Fatalf("sharing gauge = %v with the switch on, want 1", got)
	}
}

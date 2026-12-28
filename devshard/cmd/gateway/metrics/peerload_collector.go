package metrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"devshard/cmd/gateway/peerload"
)

// PeerLoadSource is the channel's state the collector reads at each scrape.
type PeerLoadSource interface {
	View() *peerload.View
	HandshakeCounts() map[peerload.HandshakeResult]uint64
}

// PeerLoadCollector exports the peer channel; it is registered only when the channel is active.
type PeerLoadCollector struct {
	source     PeerLoadSource
	sharing    func() bool
	lastSeen   *prometheus.Desc
	handshakes *prometheus.Desc
	foreign    *prometheus.Desc
	discount   *prometheus.Desc
	sharingOn  *prometheus.Desc
}

// NewPeerLoadCollector reports through sharing whether routing applies the discount, read at each scrape.
func NewPeerLoadCollector(source PeerLoadSource, sharing func() bool) *PeerLoadCollector {
	return &PeerLoadCollector{
		source:     source,
		sharing:    sharing,
		lastSeen:   gaugeDesc("devshard_gateway_peer_last_seen_seconds", "Seconds since this peer instance's last accepted snapshot.", "peer", "peer_instance"),
		handshakes: counterDesc("devshard_gateway_peer_handshakes_total", "Peer channel handshakes, by the verifier's result.", "result"),
		foreign:    gaugeDesc("devshard_gateway_peer_foreign_load_share", "Share of this host's priced token windows that other gateways report in flight, the fuller of input and output, clamped to 1 per peer address and summed over addresses.", "participant", "model"),
		discount:   gaugeDesc("devshard_gateway_peer_discount", "The discount computed from peer load. The escrow score applies it while devshard_gateway_peer_load_sharing_enabled is 1; no limit reads it.", "participant", "model"),
		sharingOn:  gaugeDesc("devshard_gateway_peer_load_sharing_enabled", "1 while routing applies the peer discount to the escrow score, 0 while the channel only reports it."),
	}
}

func (c *PeerLoadCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.lastSeen
	ch <- c.handshakes
	ch <- c.foreign
	ch <- c.discount
	ch <- c.sharingOn
}

func (c *PeerLoadCollector) Collect(ch chan<- prometheus.Metric) {
	view := c.source.View()
	gauge(ch, c.sharingOn, boolGauge(c.sharing()))
	for peer, seconds := range view.LastSeenSeconds() {
		gauge(ch, c.lastSeen, seconds, peer.Address, peer.Instance)
	}
	for result, count := range c.source.HandshakeCounts() {
		counter(ch, c.handshakes, float64(count), string(result))
	}
	for _, row := range view.Rows() {
		gauge(ch, c.foreign, row.Foreign, row.Participant, row.Model)
		gauge(ch, c.discount, row.Discount, row.Participant, row.Model)
	}
}

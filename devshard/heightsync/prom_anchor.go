package heightsync

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// See devshard/docs/height-sync-implementation.md#metrics-logs-and-the-operator-view.
const (
	MetricOutboundAnchorsTotal  = "devshard_heightsync_outbound_anchors_total"
	MetricInboundAnchorsTotal   = "devshard_heightsync_inbound_anchors_total"
	MetricOracleFailuresTotal   = "devshard_heightsync_oracle_failures_total"
	MetricLazyAnchorsTotal      = "devshard_heightsync_lazy_anchor_total"
	MetricStaleOriginRejected   = "devshard_heightsync_stale_origin_rejected_total"
	MetricOriginSigInvalidTotal = "devshard_heightsync_origin_sig_invalid_total"
	MetricOverlayClampedTotal   = "devshard_heightsync_overlay_clamped_total"
)

var (
	anchorPromMu            sync.RWMutex
	outboundAnchorsCounter  *prometheus.CounterVec
	inboundAnchorsCounter   *prometheus.CounterVec
	oracleFailuresCounter   *prometheus.CounterVec
	lazyAnchorsCounter      prometheus.Counter
	staleOriginCounter      prometheus.Counter
	originSigInvalidCounter prometheus.Counter
	overlayClampedCounter   prometheus.Counter
)

func RegisterAnchorMetrics(reg prometheus.Registerer) error {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	anchorPromMu.Lock()
	defer anchorPromMu.Unlock()
	if outboundAnchorsCounter != nil {
		return nil
	}
	outboundAnchorsCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: MetricOutboundAnchorsTotal,
			Help: "Height-sync Anchor sections emitted (request=user outbound, response=host outbound).",
		},
		[]string{"direction", "escrow_id", "host_id"},
	)
	inboundAnchorsCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: MetricInboundAnchorsTotal,
			Help: "Height-sync Anchor sections observed inbound (request=user->host, response=host->user SSE).",
		},
		[]string{"direction", "trust_level", "escrow_id"},
	)
	oracleFailuresCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: MetricOracleFailuresTotal,
			Help: "Block oracle failures while an Anchor emission was required (cadence/forced/session-start).",
		},
		[]string{"host_id"},
	)
	lazyAnchorsCounter = prometheus.NewCounter(prometheus.CounterOpts{
		Name: MetricLazyAnchorsTotal,
		Help: "Inbound user Anchors classified VALID_LAZY_ANCHOR (omit-window carry-forward).",
	})
	staleOriginCounter = prometheus.NewCounter(prometheus.CounterOpts{
		Name: MetricStaleOriginRejected,
		Help: "Inbound carry-forward Anchors rejected for stale originator timestamp.",
	})
	originSigInvalidCounter = prometheus.NewCounter(prometheus.CounterOpts{
		Name: MetricOriginSigInvalidTotal,
		Help: "Response-leg height-sync Anchors dropped due to invalid or missing originator signature.",
	})
	overlayClampedCounter = prometheus.NewCounter(prometheus.CounterOpts{
		Name: MetricOverlayClampedTotal,
		Help: "Runtime height-sync overlays that failed Validate and were replaced with compiled defaults.",
	})
	if err := reg.Register(outboundAnchorsCounter); err != nil {
		return err
	}
	if err := reg.Register(inboundAnchorsCounter); err != nil {
		return err
	}
	if err := reg.Register(oracleFailuresCounter); err != nil {
		return err
	}
	if err := reg.Register(lazyAnchorsCounter); err != nil {
		return err
	}
	if err := reg.Register(staleOriginCounter); err != nil {
		return err
	}
	if err := reg.Register(originSigInvalidCounter); err != nil {
		return err
	}
	if err := reg.Register(overlayClampedCounter); err != nil {
		return err
	}
	return nil
}

func noteOverlayClamped() {
	anchorPromMu.RLock()
	c := overlayClampedCounter
	anchorPromMu.RUnlock()
	if c == nil {
		return
	}
	c.Inc()
}

func IncOutboundAnchor(direction, escrowID, hostID string) {
	anchorPromMu.RLock()
	c := outboundAnchorsCounter
	anchorPromMu.RUnlock()
	if c == nil {
		return
	}
	c.WithLabelValues(direction, escrowID, hostID).Inc()
}

func IncInboundAnchor(direction, trustLevel, escrowID string) {
	anchorPromMu.RLock()
	c := inboundAnchorsCounter
	anchorPromMu.RUnlock()
	if c == nil {
		return
	}
	if trustLevel == "" {
		trustLevel = "unset"
	}
	c.WithLabelValues(direction, trustLevel, escrowID).Inc()
}

func IncOracleFailure(hostID string) {
	anchorPromMu.RLock()
	c := oracleFailuresCounter
	anchorPromMu.RUnlock()
	if c == nil {
		return
	}
	if hostID == "" {
		hostID = "unknown"
	}
	c.WithLabelValues(hostID).Inc()
}

func IncLazyAnchor() {
	anchorPromMu.RLock()
	c := lazyAnchorsCounter
	anchorPromMu.RUnlock()
	if c != nil {
		c.Inc()
	}
}

func IncStaleOriginRejected() {
	anchorPromMu.RLock()
	c := staleOriginCounter
	anchorPromMu.RUnlock()
	if c != nil {
		c.Inc()
	}
}

func counterSnapshot(c prometheus.Counter) float64 {
	if c == nil {
		return 0
	}
	var m dto.Metric
	if err := c.(prometheus.Metric).Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

func StaleOriginRejectedTotal() float64 {
	anchorPromMu.RLock()
	c := staleOriginCounter
	anchorPromMu.RUnlock()
	return counterSnapshot(c)
}

func LazyAnchorTotal() float64 {
	anchorPromMu.RLock()
	c := lazyAnchorsCounter
	anchorPromMu.RUnlock()
	return counterSnapshot(c)
}

func IncOriginSigInvalid() {
	anchorPromMu.RLock()
	c := originSigInvalidCounter
	anchorPromMu.RUnlock()
	if c != nil {
		c.Inc()
	}
}

func OriginSigInvalidTotal() float64 {
	anchorPromMu.RLock()
	c := originSigInvalidCounter
	anchorPromMu.RUnlock()
	return counterSnapshot(c)
}

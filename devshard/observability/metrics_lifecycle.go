package observability

import (
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	registryOnce          sync.Once
	runtimeCollectorsOnce sync.Once
	registry              *prometheus.Registry

	inflight                 *prometheus.GaugeVec
	requestTerminalTotal     *prometheus.CounterVec
	interruptionTotal        *prometheus.CounterVec
	sessionResolutionTotal   *prometheus.CounterVec
	receiptOrphanTotal       *prometheus.CounterVec
	validationTotal          *prometheus.CounterVec
	validationOrphanTotal    *prometheus.CounterVec
	validationFaultTotal     *prometheus.CounterVec
	validationQueueDrops     prometheus.Counter
	payloadRequestTotal      *prometheus.CounterVec
	payloadFetchTTFB         prometheus.Histogram
	mlnodeAttemptsTotal      *prometheus.CounterVec
	mlnodeCallSeconds        *prometheus.HistogramVec
	mlnodeTokens             *prometheus.HistogramVec
	httpConnections          *prometheus.GaugeVec
	httpConnectionsTotal     *prometheus.CounterVec
	validationQueueDepth     *prometheus.GaugeVec
	validationOwed           *prometheus.GaugeVec
	mempoolSize              *prometheus.GaugeVec
	buildInfo                *prometheus.GaugeVec
	lifecycleInflight        prometheus.Gauge
	fallbackDivisor          *prometheus.GaugeVec
	postgresHealthProbeTotal *prometheus.CounterVec
	postgresPoolSaturated    prometheus.Gauge
	sessionRecovery          *prometheus.GaugeVec
	memorySessions           prometheus.Gauge
	memoryLiveInferences     prometheus.Gauge
	memorySealedInferences   prometheus.Gauge
	memoryMempool            prometheus.Gauge
	memoryExecuting          prometheus.Gauge
	memoryValidating         prometheus.Gauge
	memoryFattestLive        *prometheus.GaugeVec

	// HA diff/persist consistency (see docs/proposals/ha-diff-persist-consistency.md).
	diffPersistRetryTotal     *prometheus.CounterVec
	diffForkDetectedTotal     *prometheus.CounterVec
	reconcileFastForwardTotal prometheus.Counter

	peerRPCEnabled          prometheus.Gauge
	peerRPCAttachTotal      *prometheus.CounterVec
	peerRPCGateTotal        *prometheus.CounterVec
	peerRPCChatDroppedTotal *prometheus.CounterVec

	peerSessionState         *prometheus.GaugeVec
	peerAttachTotal          *prometheus.CounterVec
	peerReattachTotal        *prometheus.CounterVec
	peerPoolExhaustedTotal   *prometheus.CounterVec
	peerRPCBudgetWaitTotal   *prometheus.CounterVec
	peerRPCBudgetWaitSeconds *prometheus.CounterVec
	peerRPCBudgetWaitSkipped *prometheus.CounterVec
	peerRPCRequestsTotal     *prometheus.CounterVec
	peerRPCBannedTotal       *prometheus.CounterVec
	peerRPCAttachBannedTotal *prometheus.CounterVec

	refusalChallengePages  *prometheus.CounterVec
	refusalChallengeBytes  prometheus.Histogram
	challengeDiffsTotal    *prometheus.CounterVec
	challengeClaimRetries  *prometheus.CounterVec
	structuralStrikeTotal  *prometheus.CounterVec
	gatewayChallengesTotal *prometheus.CounterVec
	challengeVotesTotal    *prometheus.CounterVec

	// Concrete counters resolved once so a request increments with one atomic.
	pageOK           prometheus.Counter
	pageAnswered     prometheus.Counter
	pageUnreachable  prometheus.Counter
	pageTooLarge     prometheus.Counter
	pageDeadline     prometheus.Counter
	diffsClaimed     prometheus.Counter
	diffsApplied     prometheus.Counter
	diffsWaited      prometheus.Counter
	retryClaimFailed prometheus.Counter
	retryGap         prometheus.Counter
)

var durationBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

func Registry() *prometheus.Registry {
	registryOnce.Do(initRegistry)
	return registry
}

func ensureMetrics() {
	Registry()
}

func Handler() http.Handler {
	return promhttp.HandlerFor(Registry(), promhttp.HandlerOpts{})
}

func initRegistry() {
	registry = prometheus.NewRegistry()

	inflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshard_inflight",
		Help: "In-flight devshard operations by stage.",
	}, []string{"stage"})
	requestTerminalTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_request_terminal_total",
		Help: "Terminal outcome for devshard inference requests.",
	}, []string{"terminal", "reason"})
	interruptionTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_interruption_total",
		Help: "Operator-actionable devshard interruptions.",
	}, []string{"class", "reason"})
	sessionResolutionTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_session_resolution_total",
		Help: "Lazy devshard session resolution outcomes.",
	}, []string{"route", "status", "reason"})
	receiptOrphanTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_receipt_orphan_total",
		Help: "Requests that produced a receipt but did not publish finish.",
	}, []string{"reason"})

	validationTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_validation_total",
		Help: "Devshard validation lifecycle events.",
	}, []string{"stage", "status"})
	validationOrphanTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_validation_orphan_total",
		Help: "Validation jobs that did not publish expected validation txs.",
	}, []string{"reason"})
	validationFaultTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_validation_executor_fault_total",
		Help: "Validations that voted false because the executor did not serve usable payloads.",
	}, []string{"reason"})
	validationQueueDrops = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "devshard_validation_queue_drops_total",
		Help: "Validation jobs dropped because the queue was full.",
	})
	payloadRequestTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_payload_request_total",
		Help: "Executor payload-serving request outcomes.",
	}, []string{"status", "reason"})
	payloadFetchTTFB = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "devshard_payload_fetch_ttfb_seconds",
		Help:    "Validator payload GET time-to-first-byte (headers received, body not yet read).",
		Buckets: durationBuckets,
	})

	mlnodeAttemptsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_mlnode_attempts_total",
		Help: "ML node attempts for devshard execute and validate paths.",
	}, []string{"path", "outcome", "node_id"})
	mlnodeCallSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "devshard_mlnode_call_seconds",
		Help:    "ML node call latency for devshard paths.",
		Buckets: durationBuckets,
	}, []string{"path", "node_id", "phase"})
	mlnodeTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "devshard_mlnode_tokens",
		Help:    "Token distributions for devshard ML node calls.",
		Buckets: []float64{1, 4, 8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384, 32768},
	}, []string{"path", "node_id", "kind"})

	httpConnections = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshard_http_connections",
		Help: "Current HTTP connections for devshard-serving HTTP servers.",
	}, []string{"server", "state"})
	httpConnectionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_http_connections_total",
		Help: "HTTP connection state transitions for devshard-serving HTTP servers.",
	}, []string{"server", "state"})
	validationQueueDepth = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshard_validation_queue_depth",
		Help: "Current validation queue depth per devshard session.",
	}, []string{"escrow_id"})
	validationOwed = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshard_validation_owed",
		Help: "Live inferences this host still owes a validation for.",
	}, []string{"escrow_id"})
	mempoolSize = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshard_mempool_size",
		Help: "Current devshard mempool size per session.",
	}, []string{"escrow_id"})
	buildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshard_build_info",
		Help: "Devshard build and runtime information.",
	}, []string{"binary", "version", "commit"})
	lifecycleInflight = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshardd_lifecycle_inflight_requests",
		Help: "In-flight HTTP requests counted by devshardd lifecycle drain state.",
	})
	fallbackDivisor = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshardd_fallback_divisor",
		Help: "Fallback capacity divisor (max(active_escrows, 4)); source is load_map or floor4.",
	}, []string{"source"})
	postgresHealthProbeTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_postgres_health_probe_total",
		Help: "PostgreSQL storage health probe outcomes.",
	}, []string{"result"})
	postgresPoolSaturated = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshard_postgres_pool_saturated",
		Help: "Whether all PostgreSQL application-pool connections were in use at the latest health probe.",
	})
	sessionRecovery = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshardd_session_recovery",
		Help: "Devshardd session recovery progress: total, recovered, failed, version_skipped, pending, complete.",
	}, []string{"kind"})
	memorySessions = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshard_memory_sessions",
		Help: "Escrows loaded in this process at the latest memory snapshot.",
	})
	memoryLiveInferences = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshard_memory_live_inferences",
		Help: "Live inference records across loaded escrows at the latest memory snapshot.",
	})
	memorySealedInferences = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshard_memory_sealed_inferences",
		Help: "Sealed inference records across loaded escrows at the latest memory snapshot.",
	})
	memoryMempool = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshard_memory_mempool_entries",
		Help: "Host mempool transactions across loaded escrows at the latest memory snapshot.",
	})
	memoryExecuting = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshard_memory_executing",
		Help: "Inferences claimed for execution at the latest memory snapshot.",
	})
	memoryValidating = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshard_memory_validating",
		Help: "Inferences claimed for validation at the latest memory snapshot.",
	})
	memoryFattestLive = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshard_memory_fattest_live_inferences",
		Help: "Live inference count of the escrow that holds the most. One series, replaced each snapshot.",
	}, []string{"escrow_id"})

	diffPersistRetryTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_diff_persist_retry_total",
		Help: "AppendDiff persist retries by result (success, exhausted, identical).",
	}, []string{"result"})
	diffForkDetectedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_diff_fork_detected_total",
		Help: "Conflicting diff payloads at the same (escrow, nonce).",
	}, []string{"escrow_id"})
	reconcileFastForwardTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "devshard_reconcile_fast_forward_total",
		Help: "Times a host fast-forwarded in-memory state from durable diffs (HA stale standby).",
	})
	peerRPCEnabled = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "devshard_peer_rpc_enabled",
		Help: "Whether the Connect peer-RPC mux is mounted on this child (1) or not (0).",
	})
	peerRPCAttachTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_attach_total",
		Help: "Peer RPC Attach outcomes by Connect code (ok, invalid_argument, unauthenticated, permission_denied, resource_exhausted, failed_precondition, unavailable).",
	}, []string{"result"})
	peerRPCGateTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_gate_total",
		Help: "Peer RPC handshake-gate outcomes (admitted, missing, forged, expired, oversized).",
	}, []string{"reason"})
	peerRPCChatDroppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_chat_dropped_total",
		Help: "Inbound Chat streams the child ended or refused before or during inference (pending_cap, read_timeout, send_timeout).",
	}, []string{"reason"})
	peerSessionState = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "devshard_peer_session_state",
		Help: "Client PeerConn state (1 on the current state, 0 on the others) per destination host child (addr@version).",
	}, []string{"peer", "state"})
	peerAttachTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_attach_total",
		Help: "Client Attach attempts by destination host child (addr@version) and result (ok or a Connect code).",
	}, []string{"peer", "result"})
	peerReattachTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_reattach_total",
		Help: "Client PeerConn re-attach reasons (watch, ttl) per destination host child (addr@version).",
	}, []string{"peer", "reason"})
	peerPoolExhaustedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_pool_exhausted_total",
		Help: "Times a PeerConn HTTP/1.1 pool had more in-flight RPCs than MaxConnsPerHost.",
	}, []string{"peer"})
	peerRPCBudgetWaitTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_budget_wait_total",
		Help: "Client PeerConn waits on advertised messages/min before an opted-in unary RPC.",
	}, []string{"endpoint"})
	peerRPCBudgetWaitSeconds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_budget_wait_seconds_total",
		Help: "Seconds the client slept on advertised messages/min before an opted-in unary RPC.",
	}, []string{"endpoint"})
	peerRPCBudgetWaitSkipped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_budget_wait_skipped_total",
		Help: "Times the client skipped advertised pacing because the wait could not fit in the retry budget or RPC deadline.",
	}, []string{"endpoint"})
	peerRPCRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_requests_total",
		Help: "Inbound peer RPC classified attempts by endpoint and result (ok, banned). No peer/ip labels.",
	}, []string{"endpoint", "result"})
	peerRPCBannedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_banned_total",
		Help: "Inbound peer RPCs refused by the channel limiter (resource_exhausted) by endpoint and zone.",
	}, []string{"endpoint", "zone"})
	peerRPCAttachBannedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_peer_rpc_attach_banned_total",
		Help: "Attach refusals by reason (floor, origin, other). No peer/ip labels.",
	}, []string{"reason"})
	refusalChallengePages = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_refusal_challenge_pages_total",
		Help: "Refused-timeout challenge pages by result (ok, answered_error, unreachable, too_large, deadline).",
	}, []string{"result"})
	refusalChallengeBytes = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "devshard_refusal_challenge_bytes",
		Help: "Refused-timeout challenge request body size in bytes.",
		Buckets: []float64{
			1024, 4096, 16384, 65536, 262144,
			1 << 20, 2 << 20, 4 << 20, 8 << 20, 10 << 20,
		},
	})
	challengeDiffsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_challenge_diffs_total",
		Help: "Diffs in a challenge request by outcome (claimed, applied, waited).",
	}, []string{"outcome"})
	challengeClaimRetries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_challenge_claim_retries_total",
		Help: "Challenge claim retries by cause (claim_failed, gap).",
	}, []string{"cause"})
	structuralStrikeTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_structural_strike_total",
		Help: "Applied structural strike challenges by kind (empty_chunk, signed_count, token_count, context_limit, validation).",
	}, []string{"kind"})
	gatewayChallengesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_gateway_challenges_total",
		Help: "Gateway Case 1 challenges by kind and outcome. A soft mismatch does not increment this.",
	}, []string{"kind", "outcome"})
	challengeVotesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devshard_challenge_votes_total",
		Help: "Host Case 1 votes by kind and fault (none, strike).",
	}, []string{"kind", "fault"})

	registry.MustRegister(
		inflight,
		requestTerminalTotal,
		interruptionTotal,
		sessionResolutionTotal,
		receiptOrphanTotal,
		validationTotal,
		validationOrphanTotal,
		validationFaultTotal,
		validationQueueDrops,
		payloadRequestTotal,
		payloadFetchTTFB,
		mlnodeAttemptsTotal,
		mlnodeCallSeconds,
		mlnodeTokens,
		httpConnections,
		httpConnectionsTotal,
		validationQueueDepth,
		validationOwed,
		mempoolSize,
		buildInfo,
		lifecycleInflight,
		fallbackDivisor,
		postgresHealthProbeTotal,
		postgresPoolSaturated,
		sessionRecovery,
		memorySessions,
		memoryLiveInferences,
		memorySealedInferences,
		memoryMempool,
		memoryExecuting,
		memoryValidating,
		memoryFattestLive,
		diffPersistRetryTotal,
		diffForkDetectedTotal,
		reconcileFastForwardTotal,
		peerRPCEnabled,
		peerRPCAttachTotal,
		peerRPCGateTotal,
		peerRPCChatDroppedTotal,
		peerSessionState,
		peerAttachTotal,
		peerReattachTotal,
		peerPoolExhaustedTotal,
		peerRPCBudgetWaitTotal,
		peerRPCBudgetWaitSeconds,
		peerRPCBudgetWaitSkipped,
		peerRPCRequestsTotal,
		peerRPCBannedTotal,
		peerRPCAttachBannedTotal,
		refusalChallengePages,
		refusalChallengeBytes,
		challengeDiffsTotal,
		challengeClaimRetries,
		structuralStrikeTotal,
		gatewayChallengesTotal,
		challengeVotesTotal,
	)
	pageOK = refusalChallengePages.WithLabelValues("ok")
	pageAnswered = refusalChallengePages.WithLabelValues("answered_error")
	pageUnreachable = refusalChallengePages.WithLabelValues("unreachable")
	pageTooLarge = refusalChallengePages.WithLabelValues("too_large")
	pageDeadline = refusalChallengePages.WithLabelValues("deadline")
	diffsClaimed = challengeDiffsTotal.WithLabelValues("claimed")
	diffsApplied = challengeDiffsTotal.WithLabelValues("applied")
	diffsWaited = challengeDiffsTotal.WithLabelValues("waited")
	retryClaimFailed = challengeClaimRetries.WithLabelValues("claim_failed")
	retryGap = challengeClaimRetries.WithLabelValues("gap")
}

// RegisterRuntimeCollectors registers the standard Go runtime / process
// collectors against the devshard private registry. Opt-in: when this
// registry is later merged with another process' default registry (e.g.
// dapi's MergedMetricsHandler), registering Go/process collectors here would
// create duplicate metric families and trigger scrape errors. Call this only
// from the standalone devshardd binary, where this registry is the sole
// source for /metrics.
func RegisterRuntimeCollectors() {
	ensureMetrics()
	runtimeCollectorsOnce.Do(func() {
		registry.MustRegister(
			collectors.NewGoCollector(),
			collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		)
	})
}

// MemoryInventory is the session-map portion of a memory snapshot.
// Byte totals stay on the standard Go collectors (go_memstats_*).
type MemoryInventory struct {
	Sessions    int
	Live        int
	Sealed      int
	Mempool     int
	Executing   int
	Validating  int
	Fattest     string
	FattestLive int
}

// SetMemoryInventory publishes the latest 10-minute snapshot. The fattest
// series is replaced, so a previous escrow id does not linger.
func SetMemoryInventory(inv MemoryInventory) {
	ensureMetrics()
	memorySessions.Set(float64(inv.Sessions))
	memoryLiveInferences.Set(float64(inv.Live))
	memorySealedInferences.Set(float64(inv.Sealed))
	memoryMempool.Set(float64(inv.Mempool))
	memoryExecuting.Set(float64(inv.Executing))
	memoryValidating.Set(float64(inv.Validating))
	memoryFattestLive.Reset()
	if inv.Fattest != "" {
		memoryFattestLive.WithLabelValues(inv.Fattest).Set(float64(inv.FattestLive))
	}
}

func IncInflight(stage Stage) func() {
	ensureMetrics()
	inflight.WithLabelValues(string(stage)).Inc()
	return func() { inflight.WithLabelValues(string(stage)).Dec() }
}

func SetLifecycleInflight(n int64) {
	ensureMetrics()
	lifecycleInflight.Set(float64(n))
}

func SetSessionRecovery(total, recovered, failed, versionSkipped, pending int64, complete bool) {
	ensureMetrics()
	sessionRecovery.WithLabelValues("total").Set(float64(total))
	sessionRecovery.WithLabelValues("recovered").Set(float64(recovered))
	sessionRecovery.WithLabelValues("failed").Set(float64(failed))
	sessionRecovery.WithLabelValues("version_skipped").Set(float64(versionSkipped))
	sessionRecovery.WithLabelValues("pending").Set(float64(pending))
	completeVal := 0.0
	if complete {
		completeVal = 1
	}
	sessionRecovery.WithLabelValues("complete").Set(completeVal)
}

func IncTerminal(terminal Terminal, reason Reason) {
	ensureMetrics()
	requestTerminalTotal.WithLabelValues(string(terminal), string(reason)).Inc()
}

func IncInterruption(class, reason Reason) {
	ensureMetrics()
	interruptionTotal.WithLabelValues(string(class), string(reason)).Inc()
}

func IncSessionResolution(route string, metricStatus MetricStatus, reason Reason) {
	ensureMetrics()
	sessionResolutionTotal.WithLabelValues(route, string(metricStatus), string(reason)).Inc()
}

func IncReceiptOrphan(reason Reason) {
	ensureMetrics()
	receiptOrphanTotal.WithLabelValues(string(reason)).Inc()
}

func IncValidation(stage Stage, metricStatus MetricStatus) {
	ensureMetrics()
	validationTotal.WithLabelValues(string(stage), string(metricStatus)).Inc()
}

func IncValidationOrphan(reason Reason) {
	ensureMetrics()
	validationOrphanTotal.WithLabelValues(string(reason)).Inc()
}

// IncValidationExecutorFault counts executor-attributable payload failures that
// were converted into a Valid:false vote. Kept off validationTotal so the
// published verdict is not counted as both an error and a success.
func IncValidationExecutorFault(reason Reason) {
	ensureMetrics()
	validationFaultTotal.WithLabelValues(string(reason)).Inc()
}

func IncValidationQueueDrop() {
	ensureMetrics()
	validationQueueDrops.Inc()
}

func IncPayloadRequest(metricStatus MetricStatus, reason Reason) {
	ensureMetrics()
	payloadRequestTotal.WithLabelValues(string(metricStatus), string(reason)).Inc()
}

func ObservePayloadFetchTTFB(d time.Duration) {
	ensureMetrics()
	payloadFetchTTFB.Observe(d.Seconds())
}

func IncMLNodeAttempt(path Path, outcome Reason, nodeID string) {
	ensureMetrics()
	mlnodeAttemptsTotal.WithLabelValues(string(path), string(outcome), nodeID).Inc()
}

// ClassifyMLNodeHTTP maps the (response, transport-error, context-error)
// triple from a single ML-node HTTP attempt to the canonical Reason used by
// the mlnode_attempts counter. ctxErr is consulted only when postErr != nil to
// distinguish a client-cancel/timeout from a generic transport failure.
func ClassifyMLNodeHTTP(resp *http.Response, postErr, ctxErr error) Reason {
	if postErr != nil {
		if ctxErr != nil {
			return ReasonTimeout
		}
		return ReasonTransportErr
	}
	if resp == nil {
		return ReasonTransportErr
	}
	switch {
	case resp.StatusCode >= 500:
		return ReasonHTTP5xx
	case resp.StatusCode >= 400:
		return ReasonHTTP4xx
	default:
		return ReasonOK
	}
}

func ObserveMLNodeCall(path Path, nodeID string, phase MetricPhase, started time.Time) {
	ensureMetrics()
	mlnodeCallSeconds.WithLabelValues(string(path), nodeID, string(phase)).Observe(time.Since(started).Seconds())
}

func ObserveTokens(path Path, nodeID string, kind TokenKind, tokens uint64) {
	ensureMetrics()
	mlnodeTokens.WithLabelValues(string(path), nodeID, string(kind)).Observe(float64(tokens))
}

func SetValidationQueueDepth(escrowID string, depth int) {
	ensureMetrics()
	validationQueueDepth.WithLabelValues(escrowID).Set(float64(depth))
}

// SetValidationOwed records how many live inferences this host still owes a
// validation for. A series that grows for the whole escrow lifetime is a leak
// in the owed set.
func SetValidationOwed(escrowID string, n int) {
	ensureMetrics()
	if escrowID == "" {
		return
	}
	validationOwed.WithLabelValues(escrowID).Set(float64(n))
}

func SetMempoolSize(escrowID string, size int) {
	ensureMetrics()
	mempoolSize.WithLabelValues(escrowID).Set(float64(size))
}

// DeleteEscrowMetrics drops per-escrow gauge series so settled/evicted
// sessions do not leave permanent labels in the /metrics registry.
func DeleteEscrowMetrics(escrowID string) {
	ensureMetrics()
	if escrowID == "" {
		return
	}
	validationQueueDepth.DeleteLabelValues(escrowID)
	validationOwed.DeleteLabelValues(escrowID)
	mempoolSize.DeleteLabelValues(escrowID)
}

func SetBuildInfo(binary, version, commit string) {
	ensureMetrics()
	buildInfo.WithLabelValues(binary, version, commit).Set(1)
}

// SetFallbackDivisor records the current fallback capacity divisor.
// source is "load_map" (tier 1) or "floor4" (tier 2 / no usable map).
func SetFallbackDivisor(source string, divisor int) {
	ensureMetrics()
	if source == "" {
		source = "floor4"
	}
	fallbackDivisor.Reset()
	fallbackDivisor.WithLabelValues(source).Set(float64(divisor))
}

// ObservePostgresHealthProbe records database reachability independently from
// application-pool saturation.
func ObservePostgresHealthProbe(healthy, saturated bool) {
	ensureMetrics()
	result := "database_error"
	if healthy {
		result = "success"
	}
	postgresHealthProbeTotal.WithLabelValues(result).Inc()
	saturationValue := 0.0
	if saturated {
		saturationValue = 1
	}
	postgresPoolSaturated.Set(saturationValue)
}

// IncDiffPersistRetry records one AppendDiff retry outcome (Phase 3).
// result is typically "success", "exhausted", or "identical".
func IncDiffPersistRetry(result string) {
	ensureMetrics()
	if result == "" {
		result = "unknown"
	}
	diffPersistRetryTotal.WithLabelValues(result).Inc()
}

// IncDiffForkDetected records a same-nonce conflicting diff payload.
func IncDiffForkDetected(escrowID string) {
	ensureMetrics()
	if escrowID == "" {
		escrowID = "unknown"
	}
	diffForkDetectedTotal.WithLabelValues(escrowID).Inc()
}

// IncReconcileFastForward records a host RAM catch-up from durable diffs (Phase 2).
func IncReconcileFastForward() {
	ensureMetrics()
	reconcileFastForwardTotal.Inc()
}

// SetPeerRPCEnabled records whether the Connect mux is mounted.
func SetPeerRPCEnabled(enabled bool) {
	ensureMetrics()
	if enabled {
		peerRPCEnabled.Set(1)
		return
	}
	peerRPCEnabled.Set(0)
}

// IncPeerRPCAttach counts one Attach outcome. result is a Connect code
// string or "ok". No peer address label.
func IncPeerRPCAttach(result string) {
	ensureMetrics()
	peerRPCAttachTotal.WithLabelValues(result).Inc()
}

// IncPeerRPCGate counts one handshake-gate outcome. reason is admitted,
// missing, forged, expired, or oversized.
func IncPeerRPCGate(reason string) {
	ensureMetrics()
	peerRPCGateTotal.WithLabelValues(reason).Inc()
}

const (
	PeerRPCChatDroppedPendingCap  = "pending_cap"
	PeerRPCChatDroppedReadTimeout = "read_timeout"
	PeerRPCChatDroppedSendTimeout = "send_timeout"
)

// IncPeerRPCChatDropped counts one inbound Chat the child refused while
// its envelope was unread, or ended on a read or send deadline.
func IncPeerRPCChatDropped(reason string) {
	ensureMetrics()
	peerRPCChatDroppedTotal.WithLabelValues(reason).Inc()
}

// PeerRPCChatDroppedForTest is the counter behind IncPeerRPCChatDropped.
func PeerRPCChatDroppedForTest(reason string) prometheus.Counter {
	ensureMetrics()
	return peerRPCChatDroppedTotal.WithLabelValues(reason)
}

// IncPeerRPCRequests counts one classified inbound RPC. result is ok or banned.
func IncPeerRPCRequests(endpoint, result string) {
	ensureMetrics()
	if endpoint == "" {
		endpoint = "other"
	}
	if result == "" {
		result = "ok"
	}
	peerRPCRequestsTotal.WithLabelValues(endpoint, result).Inc()
}

// IncPeerRPCBanned counts a rate-limited inbound RPC. zone is shared,
// streams, or attach_floor.
func IncPeerRPCBanned(endpoint, zone string) {
	ensureMetrics()
	if endpoint == "" {
		endpoint = "other"
	}
	if zone == "" {
		zone = "shared"
	}
	peerRPCBannedTotal.WithLabelValues(endpoint, zone).Inc()
}

// IncPeerRPCAttachBanned counts an Attach resource_exhausted. reason is
// floor (process Attach cap), origin (one X-Real-IP), or other (oversized,
// too many sessions).
func IncPeerRPCAttachBanned(reason string) {
	ensureMetrics()
	if reason == "" {
		reason = "other"
	}
	peerRPCAttachBannedTotal.WithLabelValues(reason).Inc()
}

const (
	PeerSessionUnauthenticated = "unauthenticated"
	PeerSessionAttaching       = "attaching"
	PeerSessionReady           = "ready"
)

// SetPeerSessionState records the client PeerConn state machine. peer is
// addr@version (same as the PeerConn registry). Exactly one of
// unauthenticated / attaching / ready is 1.
func SetPeerSessionState(peer, state string) {
	ensureMetrics()
	if peer == "" {
		return
	}
	for _, s := range []string{PeerSessionUnauthenticated, PeerSessionAttaching, PeerSessionReady} {
		v := 0.0
		if s == state {
			v = 1
		}
		peerSessionState.WithLabelValues(peer, s).Set(v)
	}
}

// ClearPeerSessionState drops the three state series for a closed PeerConn.
func ClearPeerSessionState(peer string) {
	ensureMetrics()
	if peer == "" {
		return
	}
	for _, s := range []string{PeerSessionUnauthenticated, PeerSessionAttaching, PeerSessionReady} {
		peerSessionState.DeleteLabelValues(peer, s)
	}
}

// IncPeerAttach counts one client Attach attempt.
func IncPeerAttach(peer, result string) {
	ensureMetrics()
	if peer == "" {
		peer = "unknown"
	}
	peerAttachTotal.WithLabelValues(peer, result).Inc()
}

// IncPeerReattach counts a client re-attach after the first successful Attach.
func IncPeerReattach(peer, reason string) {
	ensureMetrics()
	if peer == "" {
		peer = "unknown"
	}
	peerReattachTotal.WithLabelValues(peer, reason).Inc()
}

// IncPeerPoolExhausted counts one HTTP/1.1 pool overflow on a PeerConn.
func IncPeerPoolExhausted(peer string) {
	ensureMetrics()
	if peer == "" {
		peer = "unknown"
	}
	peerPoolExhaustedTotal.WithLabelValues(peer).Inc()
}

func rpcBudgetEndpoint(endpoint string) string {
	if endpoint == "" {
		return "other"
	}
	return endpoint
}

// ObservePeerRPCBudgetWait records one client-side wait on advertised
// messages/min. endpoint is the Connect method name (GetDiffs).
func ObservePeerRPCBudgetWait(endpoint string, wait time.Duration) {
	if wait <= 0 {
		return
	}
	ensureMetrics()
	endpoint = rpcBudgetEndpoint(endpoint)
	peerRPCBudgetWaitTotal.WithLabelValues(endpoint).Inc()
	peerRPCBudgetWaitSeconds.WithLabelValues(endpoint).Add(wait.Seconds())
}

// IncPeerRPCBudgetWaitSkipped counts a wait that was not slept because it
// could not fit in the retry budget or RPC deadline.
func IncPeerRPCBudgetWaitSkipped(endpoint string) {
	ensureMetrics()
	peerRPCBudgetWaitSkipped.WithLabelValues(rpcBudgetEndpoint(endpoint)).Inc()
}

// PeerRPCBudgetWaitCounter is the client pacing-wait counter for tests.
func PeerRPCBudgetWaitCounter(endpoint string) prometheus.Counter {
	ensureMetrics()
	return peerRPCBudgetWaitTotal.WithLabelValues(rpcBudgetEndpoint(endpoint))
}

// PeerRPCBudgetWaitSecondsCounter is the client pacing-wait duration counter for tests.
func PeerRPCBudgetWaitSecondsCounter(endpoint string) prometheus.Counter {
	ensureMetrics()
	return peerRPCBudgetWaitSeconds.WithLabelValues(rpcBudgetEndpoint(endpoint))
}

// PeerRPCBudgetWaitSkippedCounter is the skipped-pacing counter for tests.
func PeerRPCBudgetWaitSkippedCounter(endpoint string) prometheus.Counter {
	ensureMetrics()
	return peerRPCBudgetWaitSkipped.WithLabelValues(rpcBudgetEndpoint(endpoint))
}

// PeerAttachCounter is the client Attach counter for tests.
func PeerAttachCounter(peer, result string) prometheus.Counter {
	ensureMetrics()
	return peerAttachTotal.WithLabelValues(peer, result)
}

// PeerReattachCounter is the client re-attach counter for tests.
func PeerReattachCounter(peer, reason string) prometheus.Counter {
	ensureMetrics()
	return peerReattachTotal.WithLabelValues(peer, reason)
}

// PeerSessionStateGauge is the client session-state gauge for tests.
func PeerSessionStateGauge(peer, state string) prometheus.Gauge {
	ensureMetrics()
	return peerSessionState.WithLabelValues(peer, state)
}

// PeerPoolExhaustedCounter is the pool-overflow counter for tests.
func PeerPoolExhaustedCounter(peer string) prometheus.Counter {
	ensureMetrics()
	return peerPoolExhaustedTotal.WithLabelValues(peer)
}

// IncRefusalChallengePage counts one refused-timeout challenge page.
// result is ok, answered_error, unreachable, too_large, or deadline.
func IncRefusalChallengePage(result string) {
	ensureMetrics()
	switch result {
	case "ok":
		pageOK.Inc()
	case "unreachable":
		pageUnreachable.Inc()
	case "too_large":
		pageTooLarge.Inc()
	case "deadline":
		pageDeadline.Inc()
	default:
		pageAnswered.Inc()
	}
}

// ObserveRefusalChallengeBytes records one refused-timeout request body.
func ObserveRefusalChallengeBytes(n int) {
	if n < 0 {
		return
	}
	ensureMetrics()
	refusalChallengeBytes.Observe(float64(n))
}

// AddChallengeDiffs counts diffs in one challenge request.
// outcome is claimed (decoded by this request), applied (already at or below
// latest), or waited (covered by another request's claim).
func AddChallengeDiffs(outcome string, n int) {
	if n <= 0 {
		return
	}
	ensureMetrics()
	switch outcome {
	case "applied":
		diffsApplied.Add(float64(n))
	case "waited":
		diffsWaited.Add(float64(n))
	default:
		diffsClaimed.Add(float64(n))
	}
}

// ChallengeDiffCounter is the challenge-diff counter for tests.
func ChallengeDiffCounter(outcome string) prometheus.Counter {
	ensureMetrics()
	if outcome == "" {
		outcome = "claimed"
	}
	return challengeDiffsTotal.WithLabelValues(outcome)
}

// IncStructuralStrike counts one applied structural strike (log-only chain
// effect until Step 16). kind is empty_chunk, signed_count, token_count,
// context_limit, or validation.
func IncStructuralStrike(kind string) {
	ensureMetrics()
	if kind == "" {
		kind = "unspecified"
	}
	structuralStrikeTotal.WithLabelValues(kind).Inc()
}

// IncGatewayChallenge counts one RunChallenge outcome. kind is the structural
// label. A below-threshold mismatch does not call this.
func IncGatewayChallenge(kind, outcome string) {
	ensureMetrics()
	if kind == "" {
		kind = "unspecified"
	}
	if outcome == "" {
		outcome = "failed"
	}
	gatewayChallengesTotal.WithLabelValues(kind, outcome).Inc()
}

// GatewayChallengeCounter is the gateway challenge counter for tests.
func GatewayChallengeCounter(kind, outcome string) prometheus.Counter {
	ensureMetrics()
	if kind == "" {
		kind = "unspecified"
	}
	if outcome == "" {
		outcome = "failed"
	}
	return gatewayChallengesTotal.WithLabelValues(kind, outcome)
}

// IncChallengeVote counts one host vote. fault is none or strike.
func IncChallengeVote(kind, fault string) {
	ensureMetrics()
	if kind == "" {
		kind = "unspecified"
	}
	if fault == "" {
		fault = "unspecified"
	}
	challengeVotesTotal.WithLabelValues(kind, fault).Inc()
}

// ChallengeVoteCounter is the host vote counter for tests.
func ChallengeVoteCounter(kind, fault string) prometheus.Counter {
	ensureMetrics()
	if kind == "" {
		kind = "unspecified"
	}
	if fault == "" {
		fault = "unspecified"
	}
	return challengeVotesTotal.WithLabelValues(kind, fault)
}

// StructuralStrikeCounter is the structural-strike counter for tests.
func StructuralStrikeCounter(kind string) prometheus.Counter {
	ensureMetrics()
	if kind == "" {
		kind = "unspecified"
	}
	return structuralStrikeTotal.WithLabelValues(kind)
}

// ChallengeClaimRetryCounter is the claim-retry counter for tests.
func ChallengeClaimRetryCounter(cause string) prometheus.Counter {
	ensureMetrics()
	if cause == "" {
		cause = "claim_failed"
	}
	return challengeClaimRetries.WithLabelValues(cause)
}

// IncChallengeClaimRetry counts one claim retry. cause is claim_failed or gap.
func IncChallengeClaimRetry(cause string) {
	ensureMetrics()
	if cause == "gap" {
		retryGap.Inc()
		return
	}
	retryClaimFailed.Inc()
}

package limits

// The named string vocabulary of this package: the words it puts on the wire and the ones its callers
// branch on. They are a contract with everything downstream, so they are declared here once and
// referenced by name. See README.md, "When a host stops taking work".

// Admission is why a host would or would not take one more request. See capacity.md, "The participant limiter: IOCW".
type Admission string

const (
	AdmissionOpen       Admission = "open"
	AdmissionWindowFull Admission = "window_full"
	AdmissionCutOff     Admission = "cut_off"
	AdmissionPoCCeiling Admission = "poc_ceiling"
)

// PoCCeilingSource is what prices a host's PoC ceiling. See capacity.md, "The PoC ceiling".
type PoCCeilingSource string

const (
	PoCCeilingOff       PoCCeilingSource = "off"
	PoCCeilingPreserved PoCCeilingSource = "preserved"
	PoCCeilingFloorOnly PoCCeilingSource = "floor_only"
)

// AllPoCCeilingSources lets metrics enumerate without restating them. See rules.md, "11. Labels, ordering and determinism".
func AllPoCCeilingSources() []PoCCeilingSource {
	return []PoCCeilingSource{PoCCeilingOff, PoCCeilingPreserved, PoCCeilingFloorOnly}
}

// PoCPath is the admission path that was refused at a PoC ceiling: the plain acquire, or the forced send that crosses a full window.
type PoCPath string

const (
	PoCPathAcquire   PoCPath = "acquire"
	PoCPathOverdraft PoCPath = "overdraft"
)

// CutoffState is how far a host's cut-off is open. See README.md, "When a host stops taking work".
type CutoffState string

const (
	CutoffClosed   CutoffState = "closed"
	CutoffOpen     CutoffState = "open"
	CutoffHalfOpen CutoffState = "half_open"
)

// AllCutoffStates lets metrics enumerate without restating them. See rules.md, "11. Labels, ordering and determinism".
func AllCutoffStates() []CutoffState {
	return []CutoffState{CutoffClosed, CutoffOpen, CutoffHalfOpen}
}

// CapSource is the term of the admission that sets a limit. See capacity.md, "The gateway limiter".
type CapSource string

const (
	CapConfigured  CapSource = "configured_cap"
	CapScaled      CapSource = "scaled_cap"
	CapWeight      CapSource = "weight"
	CapHostWindows CapSource = "host_windows"
	CapUnlimited   CapSource = "unlimited"
)

// Which trigger cut a host off.
const (
	cutoffReasonConsecutiveFaults = "consecutive_transport_faults"
	cutoffReasonProbeFailed       = "half_open_probe_failed"
)

// Why a request was turned away or left before it was admitted, as the metric label and the log field name it.
const (
	RejectionConcurrentRequests = "concurrent_requests"
	RejectionInputTokens        = "input_tokens"
	RejectionOutputTokens       = "output_tokens"
	RejectionQueueDepth         = "queue_depth"
	RejectionQueueBytes         = "queue_bytes"
	RejectionNoLiveWeight       = "no_live_weight"
	RejectionClientGone         = "client_gone"
	RejectionUnnamed            = "unnamed"
)

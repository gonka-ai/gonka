package api

// The strings the HTTP boundary puts on the wire and into the record: response headers a client reads,
// the verdict a finished request is logged under, and the trigger a capture file is named for. Declared
// here so a rename reaches the log, the tests and the docs through the compiler.

// Headers a client can read off any chat reply.
const (
	EscrowHeader    = "X-Devshard-ID"
	RequestIDHeader = "X-Request-Id"
)

// Legacy request header names. The gateway ignores these for all callers.
// Enablement comes from GATEWAY_CHAT_FRAMES_ENABLED and /v1/admin/settings;
// Join comes from the frozen session.
const (
	ChatFramesHeader    = "X-Devshard-Chat-Frames"
	ChatFrameJoinHeader = "X-Devshard-Chat-Frame-Join"
)

const chatFramesSampleUniverse = 100

// The content type of a streamed reply.
const contentTypeEventStream = "text/event-stream"

// How a finished request was delivered. A stream commits 200 on its first byte, so this is the only
// place that tells a reply the client can retry from one it cannot.
const (
	deliveryServed                = "served"
	deliveryFailedMidStream       = "failed_mid_stream"
	deliveryFailedBeforeFirstByte = "failed_before_first_byte"
)

// The cache's own refusals, beside the ones filters can name from the body alone.
const (
	cacheRefusedTooLarge    = "too_large"
	cacheRefusedWriteFailed = "write_failed"
	cacheRefusedRaceFailed  = "race_failed"
	cacheRefusedNoEscrow    = "no_escrow"
	cacheRefusedInvalidated = "invalidated"
)

const cacheResultStored = "stored"

const (
	cacheControlHeader      = "Cache-Control"
	directiveListSeparator  = ","
	directiveValueSeparator = "="
)

type cacheDirective string

const (
	cacheDirectiveNone    cacheDirective = ""
	cacheDirectiveNoCache cacheDirective = "no-cache"
	cacheDirectiveNoStore cacheDirective = "no-store"
)

const servedNonceNone uint64 = 0

// Why a request was captured. Capture has these two triggers and no others.
const (
	captureFilterRejected = "filter_rejected"
	captureAttemptsFailed = "all_attempts_failed"
)

// How a chain inference record reads in an admin answer, one name per protocol status.
const (
	statusNamePending     = "pending"
	statusNameStarted     = "started"
	statusNameFinished    = "finished"
	statusNameChallenged  = "challenged"
	statusNameValidated   = "validated"
	statusNameInvalidated = "invalidated"
	statusNameTimedOut    = "timed_out"
	statusNameUnknown     = "unknown"
)

// What phase an escrow session is in, as an admin answer names it.
const (
	phaseNameActive     = "active"
	phaseNameFinalizing = "finalizing"
	phaseNameSettlement = "settlement"
	phaseNameUnknown    = "unknown"
)

// What /v1/status says the process is; the PoC request mode is reported beside it, not in its place.
const statusMode = "gateway"

type (
	apiKeySource string
	filterSource string
	limitsSource string
)

// Where a client API key comes from.
const (
	apiKeySourceDatabase apiKeySource = "database"
	apiKeySourceEnv      apiKeySource = "env"
)

// Where a model filter entry's profile comes from, and where its read-only limits come from.
const (
	filterSourceStored     filterSource = "stored"
	filterSourceBuiltIn    filterSource = "built_in"
	filterSourceDefault    filterSource = "default"
	filterSourceUnreadable filterSource = "unreadable"
	limitsSourceModel      limitsSource = "models"
	limitsSourceGlobal     limitsSource = "global"
)

// The model-filter routes' error codes and the query parameter that skips the chain check.
const (
	errorCodeModelNotOnChain        = "model_not_on_chain"
	errorCodeChainModelsUnavailable = "chain_models_unavailable"
	allowOffChainParameter          = "allow_off_chain"
	allowOffChainAbsent             = ""
)

// The OpenAI error type and code a prompt past the model's context is answered with.
const (
	errorTypeInvalidRequest        = "invalid_request_error"
	errorCodeContextLengthExceeded = "context_length_exceeded"
)

// A stored filter row the gateway read without a problem.
const problemNone = ""

// What a request record names as its caller when no client API key matched.
const (
	callerAdmin     = "admin"
	callerAnonymous = "none"
)

// What a client reads when a host's error ends its request. See README.md, "Errors and statuses".
const (
	hostRejectedRequestMessage = "an upstream host rejected the request"
	hostFailedMessage          = "an upstream host failed to answer the request"
	hostsOverloadedMessage     = "upstream hosts are overloaded; retry the request"
	hostExcerptSeparator       = ": "
)

// The reason a refused request's log line carries when the limiter did not turn it away. See../docs/observability.md, "The request record".
const (
	refusalAccessDenied       = "access_denied"
	refusalBodyShareFull      = "body_share_full"
	refusalBodyBudgetFull     = "body_budget_full"
	refusalNormalizationsFull = "normalizations_full"
	refusalBodyTooLarge       = "body_too_large"
	refusalFilterRejected     = "filter_rejected"
	refusalContextLength      = "context_length"
	refusalUnsupportedModel   = "unsupported_model"
	refusalModelUnavailable   = "model_unavailable"
	refusalChainBlocked       = "chain_blocked"
	refusalChainStale         = "chain_stale"
	refusalOther              = "other"
)

// Which side of /v1/admin/capacity sets a model's headroom.
type headroomSource string

const (
	headroomBoundByGateway headroomSource = "gateway"
	headroomBoundByHosts   headroomSource = "hosts"
)

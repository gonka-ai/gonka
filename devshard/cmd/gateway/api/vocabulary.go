package api

import "devshard/cmd/gateway/store"

// The strings the HTTP boundary puts on the wire and into the record: response headers a client reads,
// the verdict a finished request is logged under, and the trigger a capture file is named for. Declared
// here so a rename reaches the log, the tests and the docs through the compiler.

// Headers a client can read off any chat reply.
const (
	EscrowHeader    = "X-Devshard-ID"
	RequestIDHeader = "X-Request-Id"
)

// The content type of a streamed reply, and of a generated video whatever its host calls it.
const (
	contentTypeEventStream = "text/event-stream"
	contentTypeVideo       = "video/mp4"
)

// How a client asks for a part of a video and is told which part it got.
const (
	rangeHeader        = "Range"
	contentRangeHeader = "Content-Range"
)

// How a video is named in OpenAI's video API.
const (
	videoIDPrefix      = "video_"
	videoObject        = "video"
	videoObjectDeleted = "video.deleted"
)

// What a client reads about a video that was not made, by the reason it is stored under.
var videoFailureMessages = map[store.VideoFailure]string{
	store.VideoFailureRequestRefused: "the host refused the request",
	store.VideoFailureHostBusy:       "the host was already generating as many videos as it can; send the request again",
	store.VideoFailureGeneration:     "the host failed to generate the video",
	store.VideoFailureTimedOut:       "the video was not ready in time",
	store.VideoFailureHostSilent:     "the host stopped answering",
	store.VideoFailureInterrupted:    "the gateway and the host restarted while the video was being generated; send the request again",
}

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

// The Cache-Control request header and the grammar of its value. See README.md, "What the client controls".
const (
	cacheControlHeader      = "Cache-Control"
	directiveListSeparator  = ","
	directiveValueSeparator = "="
)

type cacheDirective string

// The Cache-Control request directives the gateway acts on; every other directive is ignored.
const (
	cacheDirectiveNone    cacheDirective = ""
	cacheDirectiveNoCache cacheDirective = "no-cache"
	cacheDirectiveNoStore cacheDirective = "no-store"
)

// Why a request was captured. Capture has these two triggers and no others.
const (
	captureFilterRejected = "filter_rejected"
	captureAttemptsFailed = "all_attempts_failed"
)

type captureOmission string

const captureOmittedMedia captureOmission = "media"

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

// How a model list writes its modality, as in "text+image->text".
const (
	modalitySeparator = "+"
	modalityArrow     = "->"
)

// The model-filter routes' error codes and the query parameter that skips the chain check.
const (
	errorCodeUnreadableModelFilter  = "stored_filter_unreadable"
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

// The reason a refused request's log line carries when the limiter did not turn it away. See ../docs/operations.md, "The request record".
const (
	refusalAccessDenied       = "access_denied"
	refusalBodyShareFull      = "body_share_full"
	refusalBodyBudgetFull     = "body_budget_full"
	refusalMediaShareFull     = "media_share_full"
	refusalMediaBudgetFull    = "media_budget_full"
	refusalNormalizationsFull = "normalizations_full"
	refusalBodyTooLarge       = "body_too_large"
	refusalFilterRejected     = "filter_rejected"
	refusalContextLength      = "context_length"
	refusalUnsupportedModel   = "unsupported_model"
	refusalModelUnavailable   = "model_unavailable"
	refusalChainBlocked       = "chain_blocked"
	refusalChainStale         = "chain_stale"
	refusalVideoHostsFull     = "video_hosts_full"
	refusalOther              = "other"
)

// Which side of /v1/admin/capacity sets a model's headroom.
type headroomSource string

const (
	headroomBoundByGateway headroomSource = "gateway"
	headroomBoundByHosts   headroomSource = "hosts"
)

// What a /v1/admin/capacity query parameter holds when the request does not narrow the answer by it.
const (
	unfiltered = ""
)

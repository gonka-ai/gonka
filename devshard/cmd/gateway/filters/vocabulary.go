package filters

import "devshard/cmd/gateway/internal/tokensource"

const (
	tokenBanMessage  = "banning tokens is not supported by the Gonka network because bans can make an honest output token count look inflated after re-tokenizing the answer text (see: https://github.com/gonka-ai/gonka/blob/main/docs/chat-api/troubleshooting.md#reject-token-bans)"
	logitBiasMessage = "biasing tokens is not supported by the Gonka network because a bias can make an honest output token count look inflated after re-tokenizing the answer text (see: https://github.com/gonka-ai/gonka/blob/main/docs/chat-api/troubleshooting.md#reject-logit-bias)"
)

// The response fields the shape limits read before a payload is decoded. See README.md, "Response shape limits".
const (
	choicesField = "choices"
	objectField  = "object"
)

// The strings a cacheability answer puts into the record, one per reason a reply may not be stored.
const (
	CacheStorable          = ""
	CacheRefusedEmptyBody  = "empty_body"
	CacheRefusedFailure    = "transient_failure"
	CacheRefusedUnreadable = "unreadable_event"
	CacheRefusedUnfinished = "unfinished_answer"
	CacheRefusedStatus     = "unreplayable_status"
)

// How a host names a failure of the moment rather than of the request: in prose, and as a class in `type`
// or in a `code` that is not a status. A class is matched with its separators removed, so it lists only
// what no phrase above already spells. See README.md, "Cacheability".
var (
	momentaryFailureMessages = []string{
		"context canceled",
		"context cancelled",
		"client disconnected",
		"request canceled",
		"request cancelled",
		"timeout",
		"timed out",
		"rate limit",
		"overloaded",
		"temporarily unavailable",
		"service unavailable",
		"internal server error",
		"unsupported model",
		"model not found",
		"model_not_found",
		"does not exist",
		"not supported on this model",
	}

	momentaryFailureClasses = []string{
		"server",
		"toomanyrequests",
		"notfound",
		"connection",
		"quota",
		"cancel",
		"disconnect",
	}
)

// InputTokensSource names where the gateway's count of a request's prompt tokens came from.
type InputTokensSource = tokensource.Source

const (
	InputTokensTokenizerExact   = tokensource.TokenizerExact
	InputTokensTokenizerSampled = tokensource.TokenizerSampled
	InputTokensBytesEstimate    = tokensource.BytesEstimate
)

// PresetName names a built-in filter preset an operator binds a model to. See README.md, "Model profiles".
type PresetName string

const (
	PresetDefault PresetName = "default"
	presetUnnamed PresetName = ""
)

type thinkingWire string

const (
	thinkingWireNormalize      thinkingWire = "normalize"
	thinkingWireMirrorToKwargs thinkingWire = "mirror_to_kwargs"
	thinkingWireStrip          thinkingWire = "strip"
	thinkingWireForceOn        thinkingWire = "force_on"
	thinkingWireUnknown        thinkingWire = ""
)

// ReasoningEffortMode is whether a model's requests carry reasoning_effort on to the host.
type ReasoningEffortMode string

const (
	ReasoningEffortForward ReasoningEffortMode = "forward"
	ReasoningEffortStrip   ReasoningEffortMode = "strip"

	reasoningEffortModeUnset ReasoningEffortMode = ""
)

// ToolsPolicy is whether a model's chat template and parser take tools at all.
type ToolsPolicy string

const (
	ToolsAllow  ToolsPolicy = "allow"
	ToolsReject ToolsPolicy = "reject"
)

// ParallelToolCallsPolicy is whether parallel_tool_calls reaches the host.
type ParallelToolCallsPolicy string

const (
	ParallelToolCallsKeep  ParallelToolCallsPolicy = "keep"
	ParallelToolCallsStrip ParallelToolCallsPolicy = "strip"
)

var jsonStringStart = []byte(`"`)

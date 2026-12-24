package inference

import (
	"common/vocabulary"
	"devshard/observability"
)

const noExecutorPayloadFault observability.Reason = ""

const (
	usageContentTypeHeader         = "Content-Type"
	usageJSONMediaType             = "application/json"
	usageRenderPath                = "/v1/chat/completions/render"
	usageRenderDisabledMessage     = "Scale-out endpoints are disabled. Restart vllm serve with --enable-scale-out to enable them."
	usageMissingRoute              = "Not Found"
	usagePermissionDenied          = "PermissionDeniedError"
	usageModelNotFound             = "NotFoundError"
	usageModelField                = "model"
	usageLengthFinish              = "length"
	usageAssistantRole             = "assistant"
	usageCallIDPrefix              = "call_"
	usageStringType                = "string"
	usageNullType                  = "null"
	usageToolsField                = "tools"
	usageStreamField               = "stream"
	usageStreamOptionsField        = "stream_options"
	usageMaxTokensField            = "max_tokens"
	usageMaxCompletionTokensField  = "max_completion_tokens"
	usageMinTokensField            = "min_tokens"
	usageLogprobsModeField         = "logprobs_mode"
	usageMessagesField             = "messages"
	usageAddGenerationPromptField  = "add_generation_prompt"
	usageContinueFinalMessageField = "continue_final_message"
	usageRoleField                 = "role"
	usageContentField              = "content"
	usageChatTemplateKwargsField   = "chat_template_kwargs"
	usageReasoningField            = "reasoning"
	usageIDField                   = "id"
	usageTypeField                 = "type"
	usageFunctionField             = "function"
	usageNameField                 = "name"
	usageArgumentsField            = "arguments"
	usageToolCallsField            = "tool_calls"
	usageParametersField           = "parameters"
	usagePropertiesField           = "properties"
)

// VocabularyResolver returns the vocab size of the model the chain pins for an (epoch, model), or 0 when it is unknown.
// The Hugging Face implementation lives in common/vocabulary, shared with the gateway.
type VocabularyResolver = vocabulary.Resolver

package inference

import "common/vocabulary"

// VocabularyResolver returns the vocab size of the model the chain pins for an (epoch, model), or 0 when it is unknown.
// The Hugging Face implementation lives in common/vocabulary, shared with the gateway.
type VocabularyResolver = vocabulary.Resolver

// contentPartAudioKey is the key of a message part that carries audio.
const contentPartAudioKey = "input_audio"

// Reasons of an invalid vote, as they appear in the vote's log line.
const (
	refusalClaimsTokensReason = "refusal_claims_tokens"
	refusalServableReason     = "refused_request_is_servable"
	linkedMediaServedReason   = "linked_media_was_served"
	falseVideoClaimReason     = "false_video_claim"
	falseVideoReason          = "video_check_failed"
	videoNotOpenedReason      = "video_not_opened"
)

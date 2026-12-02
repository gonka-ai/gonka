package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"devshard/cmd/gateway/internal/logkey"
	"devshard/logging"
)

// LegacyModelLimits is one entry of the settings key model_limits; its two token fields are required as a pair.
//
// Deprecated: set the same fields under models.<id>; removal is planned for v7 or v8.
type LegacyModelLimits struct {
	DefaultMaxTokens       int64  `json:"default_max_tokens"`
	MaxTokensCap           int64  `json:"max_tokens_cap"`
	MaxModelLen            *int64 `json:"max_model_len,omitempty"`
	MaxConcurrentRequests  *int64 `json:"max_concurrent_requests,omitempty"`
	MaxInputTokensInFlight *int64 `json:"max_input_tokens_in_flight,omitempty"`
}

// LegacyModelAccess is the settings key model_access, a tier per model id.
//
// Deprecated: set access under models.<id>; removal is planned for v7 or v8.
type LegacyModelAccess map[string]string

const (
	legacyModelLimitsKey = "model_limits"
	legacyModelAccessKey = "model_access"
)

func (o Overrides) legacyModelSettings() map[string]ModelSettings {
	translated := make(map[string]ModelSettings, len(o.ModelLimits)+len(o.ModelAccess))
	for model, limits := range o.ModelLimits {
		translated[model] = ModelSettings{
			DefaultMaxTokens:       &limits.DefaultMaxTokens,
			MaxTokensCap:           &limits.MaxTokensCap,
			MaxModelLen:            limits.MaxModelLen,
			MaxConcurrentRequests:  limits.MaxConcurrentRequests,
			MaxInputTokensInFlight: limits.MaxInputTokensInFlight,
		}
	}
	for model, access := range o.ModelAccess {
		settings := translated[model]
		settings.Access = &access
		translated[model] = settings
	}
	return translated
}

// WarnLegacyKeys logs one warning for each deprecated settings key the document holds.
func (o Overrides) WarnLegacyKeys() {
	if len(o.ModelLimits) > 0 {
		warnLegacyKey(legacyModelLimitsKey, "the same fields under models.<id>")
	}
	if len(o.ModelAccess) > 0 {
		warnLegacyKey(legacyModelAccessKey, "models.<id>.access")
	}
	for _, group := range o.removedKeysHeld {
		logging.Warn(fmt.Sprintf("settings keys %s are no longer read: set %s instead; what they were set for runs on the token defaults",
			strings.Join(group.keys, " and "), group.replacement), logkey.Subsystem, "config")
	}
}

type removedKeys struct {
	keys        []string
	replacement string
}

var removedKeyGroups = []removedKeys{
	{
		keys:        []string{"max_concurrent_requests_per_10000_weight", "poc_max_concurrent_requests_per_10000_weight"},
		replacement: "input_tokens_per_10000_weight and output_tokens_per_10000_weight (poc_input_tokens_per_10000_weight and poc_output_tokens_per_10000_weight for the PoC budget), in tokens",
	},
	{
		keys:        []string{"host_input_window_min_requests", "host_input_window_initial_requests", "host_output_window_min_requests", "host_output_window_initial_requests"},
		replacement: "input_tokens_per_10000_weight and output_tokens_per_10000_weight, in tokens, with every host holding at least one full request of its model: its context length and output cap",
	},
}

func heldRemovedKeys(raw []byte) []removedKeys {
	var document map[string]json.RawMessage
	if json.Unmarshal(raw, &document) != nil {
		return nil
	}
	var models map[string]map[string]json.RawMessage
	_ = json.Unmarshal(document["models"], &models)
	scopes := []map[string]json.RawMessage{document}
	for _, model := range models {
		scopes = append(scopes, model)
	}
	var held []removedKeys
	for _, group := range removedKeyGroups {
		if slices.ContainsFunc(scopes, func(scope map[string]json.RawMessage) bool { return holdsAny(scope, group.keys) }) {
			held = append(held, group)
		}
	}
	return held
}

func holdsAny(scope map[string]json.RawMessage, keys []string) bool {
	return slices.ContainsFunc(keys, func(key string) bool {
		_, held := scope[key]
		return held
	})
}

func warnLegacyKey(key, replacement string) {
	logging.Warn(fmt.Sprintf("settings key %s is deprecated: set %s instead; removal is planned for v7 or v8", key, replacement),
		logkey.Subsystem, "config")
}

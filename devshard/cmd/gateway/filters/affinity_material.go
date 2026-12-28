package filters

import (
	stdjson "encoding/json"
	"maps"
	"slices"
	"strings"
)

// MaxAffinityLeadingBytes caps the prompt_cache_key and the leading messages a host-affinity key reads, and appendBounded stops there, so a huge system prompt is not marshalled whole; NoPromptCacheKey is what a request without a usable prompt_cache_key reads as.
const (
	MaxAffinityLeadingBytes = 64 << 10
	NoPromptCacheKey        = ""
)

// AffinityMaterial is what a host-affinity key is derived from: the client's prompt_cache_key, else the leading messages.
type AffinityMaterial struct {
	PromptCacheKey  string
	LeadingMessages []byte
}

func readPromptCacheKey(document *Document) string {
	raw, present := document.Get("prompt_cache_key")
	if !present {
		return NoPromptCacheKey
	}
	key, isString := raw.(string)
	if !isString {
		return NoPromptCacheKey
	}
	return strings.Clone(key[:min(len(key), MaxAffinityLeadingBytes)])
}

func leadingMessages(document *Document) []byte {
	raw, present := document.Get("messages")
	messages, isList := raw.([]any)
	if !present || !isList {
		return nil
	}
	var leading []byte
	for _, message := range messages {
		leading = appendBounded(leading, message)
		if len(leading) >= MaxAffinityLeadingBytes {
			return leading[:MaxAffinityLeadingBytes]
		}
		if fields, isObject := message.(map[string]any); isObject && fields["role"] == "user" {
			break
		}
	}
	return leading
}

func appendBounded(leading []byte, value any) []byte {
	room := MaxAffinityLeadingBytes - len(leading)
	if room <= 0 {
		return leading
	}
	switch typed := value.(type) {
	case map[string]any:
		leading = append(leading, '{')
		for index, name := range slices.Sorted(maps.Keys(typed)) {
			if index > 0 {
				leading = append(leading, ',')
			}
			leading = appendBounded(leading, name)
			leading = append(leading, ':')
			leading = appendBounded(leading, typed[name])
			if len(leading) >= MaxAffinityLeadingBytes {
				return leading
			}
		}
		return append(leading, '}')
	case []any:
		leading = append(leading, '[')
		for index, element := range typed {
			if index > 0 {
				leading = append(leading, ',')
			}
			leading = appendBounded(leading, element)
			if len(leading) >= MaxAffinityLeadingBytes {
				return leading
			}
		}
		return append(leading, ']')
	case string:
		value = typed[:min(len(typed), room)]
	}
	encoded, err := stdjson.Marshal(value)
	if err != nil {
		return leading
	}
	return append(leading, encoded[:min(len(encoded), room)]...)
}

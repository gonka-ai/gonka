package devshard

import (
	"bytes"
	"encoding/json"
)

var promptKey = []byte(`"prompt"`)

// IsVideoRequest reports whether a canonical prompt asks for a video: a text prompt and no chat messages.
func IsVideoRequest(canonicalPrompt []byte) bool {
	if !bytes.Contains(canonicalPrompt, promptKey) {
		return false
	}
	var request struct {
		Prompt   *string         `json:"prompt"`
		Messages json.RawMessage `json:"messages"`
	}
	return json.Unmarshal(canonicalPrompt, &request) == nil && request.Prompt != nil && request.Messages == nil
}

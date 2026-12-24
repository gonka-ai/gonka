package host

import (
	"bytes"

	"devshard"
	"devshard/types"
)

// videoPrompt returns the canonical form of prompt when it asks for a video, and nil otherwise.
func videoPrompt(prompt []byte) []byte {
	canonical, err := devshard.CanonicalizeJSON(prompt)
	if err != nil || !devshard.IsVideoRequest(canonical) {
		return nil
	}
	return canonical
}

// VideoRequest returns the signed prompt of the video this host is making for inferenceID, or nil when it makes none. Read the mempool after it: a run that ended in between has its finish there.
func (h *Host) VideoRequest(inferenceID uint64) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.executing[inferenceID]
}

// provesVideo reports whether prompt asks for a video and is the one rec committed to. The hash keeps a host from passing a text off as one.
func provesVideo(prompt []byte, rec *types.InferenceRecord) bool {
	promptHash, err := devshard.CanonicalPromptHash(prompt)
	return err == nil && bytes.Equal(promptHash, rec.PromptHash) && videoPrompt(prompt) != nil
}

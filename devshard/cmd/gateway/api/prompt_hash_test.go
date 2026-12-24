package api

import (
	"bytes"
	"net/http"
	"testing"

	"devshard"
	"devshard/user"
)

// Test flow:
//  1. Send a chat request and read what the race was handed.
//  2. Assert it brings the hash of the body it sends, so no escrow session computes it under its own lock.
func TestARaceBringsThePromptsHash(t *testing.T) {
	live := newHarness(t)
	if got := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, nil).Code; got != http.StatusOK {
		t.Fatalf("status = %d, want 200", got)
	}
	params := live.inference.raced.Load().Params.(user.InferenceParams)
	want, err := devshard.CanonicalPromptHash(params.Prompt)
	if err != nil || !bytes.Equal(params.PromptHash, want) {
		t.Errorf("hash = %x, want %x (error %v)", params.PromptHash, want, err)
	}
}

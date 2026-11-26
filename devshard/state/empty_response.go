package state

import "devshard/sseclass"

// ResponseHasNoTokens reports that a response body has no content tokens.
// An error body and a 200 with no tokens are both empty.
func ResponseHasNoTokens(payload []byte) bool {
	return sseclass.CountTokens(payload).Content == 0
}

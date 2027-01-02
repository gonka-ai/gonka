// Package probe holds the token budget of a probe: its reservation and its declared input length. See README.md.
package probe

import (
	"devshard/state"
	"devshard/user"
)

// See devshard/docs/gateway-protocol-library.md, "Probe budget".
const MaxTokens = uint64(state.MinReservationTokens)

func Params(model string, startedAt int64, prompt []byte) user.InferenceParams {
	return user.InferenceParams{
		Model:       model,
		Prompt:      prompt,
		InputLength: uint64(len(prompt)),
		MaxTokens:   MaxTokens,
		StartedAt:   startedAt,
	}
}

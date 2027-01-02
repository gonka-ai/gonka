package devshard

import (
	"errors"
	"net/http"
)

// See docs/engine-contract.md, "Execution and recovery".
type Recovery uint8

const (
	RecoveryNone Recovery = iota
	RecoveryStoredFirst
	RecoveryStoredOnly
)

var ErrNoStoredResponse = errors.New("no stored response to recover")

type ExecuteRequest struct {
	InferenceID uint64
	Model       string
	Prompt      []byte
	PromptHash  []byte
	InputLength uint64
	MaxTokens   uint64
	EscrowID    string
	EpochID     uint64

	Recovery Recovery

	ResponseWriter http.ResponseWriter

	LogprobsOptimizationOverride *bool
	SessionKey                   string

	ResponseEnvelopeHeight uint64
	ResponseEnvelopeHash   []byte
}

type ExecuteResult struct {
	ResponseHash          []byte
	ServedHash            []byte
	InputTokens           uint64
	OutputTokens          uint64
	ResponseBody          []byte
	PartialResponse       bool
	PartialResponseReason string
	PartialResponseWhere  string
}

type ValidateRequest struct {
	InferenceID  uint64
	Model        string
	PromptHash   []byte
	ResponseHash []byte
	ServedHash   []byte
	InputTokens  uint64
	OutputTokens uint64

	EscrowID        string
	EpochID         uint64
	ExecutorAddress string
}

type ValidateResult struct {
	Valid   bool
	Reason  string
	Details []any
}

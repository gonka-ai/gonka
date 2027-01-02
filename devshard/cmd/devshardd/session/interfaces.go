package session

import (
	"context"

	inferenceTypes "github.com/productscience/inference/x/inference/types"
)

type InferenceQueryClientProvider interface {
	NewInferenceQueryClient() inferenceTypes.QueryClient
}

type PayloadAuthClient interface {
	InferenceQueryClientProvider
	GetAccountAddress() string
	GetSignerAddress() string
	SignBytes(data []byte) (string, error)
}

type PayloadStore interface {
	Retrieve(ctx context.Context, escrowId string, inferenceId, epochId uint64) (promptPayload, responsePayload []byte, err error)
}

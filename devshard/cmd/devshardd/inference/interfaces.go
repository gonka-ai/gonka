package inference

import (
	"context"

	inferenceTypes "github.com/productscience/inference/x/inference/types"
)

type ChainParamsProvider interface {
	LogprobsMode() string
}

type PayloadAuthClient interface {
	NewInferenceQueryClient() inferenceTypes.QueryClient
	GetAccountAddress() string
	GetSignerAddress() string
	SignBytes(data []byte) (string, error)
}

type PayloadStore interface {
	Store(ctx context.Context, escrowId string, inferenceId, epochId uint64, promptPayload, responsePayload []byte) error
}

type PayloadReader interface {
	Retrieve(ctx context.Context, escrowId string, inferenceId, epochId uint64) (prompt, response []byte, err error)
}

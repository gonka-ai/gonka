package mockdapi

import (
	"context"
	"fmt"

	"common/chain"
	"common/chainoracle/blocks"

	"devshard/chainoracle/blocks/direct"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type chainBlocks struct {
	blocks.BlockOracle
}

func newChainBlocks(client *chain.Client) chainBlocks {
	return chainBlocks{BlockOracle: direct.NewFromChain(client)}
}

func (c chainBlocks) At(ctx context.Context, height int64) (*blocks.Header, error) {
	header, err := c.BlockOracle.At(ctx, height)
	if status.Code(err) == codes.InvalidArgument {
		return nil, fmt.Errorf("%w: %v", blocks.ErrHeaderNotFound, err)
	}
	return header, err
}

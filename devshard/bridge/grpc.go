package bridge

import (
	"context"
	"fmt"
	"time"

	"common/chain"
	devshardpkg "devshard"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const hostInfoQueryTimeout = 10 * time.Second

// See README.md, "gRPC bridge".
type GRPCBridge struct {
	client   *chain.Client
	warmKeys *WarmKeyLogCopy
}

func NewGRPCBridge(client *chain.Client) *GRPCBridge {
	return &GRPCBridge{client: client, warmKeys: sharedWarmKeyCopy(client)}
}

func (b *GRPCBridge) WarmKeys() *WarmKeyLogCopy {
	if b == nil {
		return nil
	}
	return b.warmKeys
}

func (b *GRPCBridge) LiveWarmKeys(granter string) ([]WarmKeyEntry, error) {
	if b == nil || b.warmKeys == nil {
		return nil, fmt.Errorf("grpc bridge: chain client is nil")
	}
	return b.warmKeys.LiveWarmKeys(granter)
}

func (b *GRPCBridge) WarmKeyEntry(granter string, id uint64) (WarmKeyEntry, bool, error) {
	if b == nil || b.warmKeys == nil {
		return WarmKeyEntry{}, false, fmt.Errorf("grpc bridge: chain client is nil")
	}
	return b.warmKeys.WarmKeyEntry(granter, id)
}

func NewGRPCBridgeFromURL(grpcURL string) (*GRPCBridge, error) {
	client, err := chain.New(grpcURL)
	if err != nil {
		return nil, err
	}
	return NewGRPCBridge(client), nil
}

func parseEscrowID(escrowID string) (uint64, error) {
	return devshardpkg.ParseEscrowID(escrowID)
}

func (b *GRPCBridge) GetEscrow(escrowID string) (*EscrowInfo, error) {
	if b == nil || b.client == nil {
		return nil, fmt.Errorf("grpc bridge: chain client is nil")
	}
	id, err := parseEscrowID(escrowID)
	if err != nil {
		return nil, err
	}

	resp, err := b.client.InferenceQueryClient().DevshardEscrow(context.Background(),
		&inferencetypes.QueryGetDevshardEscrowRequest{Id: id})
	if err != nil {
		return nil, ClassifyQueryError(fmt.Errorf("DevshardEscrow %s: %w", escrowID, err))
	}
	if resp == nil || !resp.Found || resp.Escrow == nil {
		return nil, ErrEscrowNotFound
	}

	return EscrowInfoFromQuery(id, resp.Escrow)
}

func (b *GRPCBridge) GetHostInfo(address string) (*HostInfo, error) {
	if b == nil || b.client == nil {
		return nil, fmt.Errorf("grpc bridge: chain client is nil")
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostInfoQueryTimeout)
	defer cancel()
	resp, err := b.client.InferenceQueryClient().Participant(ctx,
		&inferencetypes.QueryGetParticipantRequest{Index: address})
	if status.Code(err) == codes.NotFound {
		return nil, fmt.Errorf("Participant %s: %w", address, ErrParticipantNotFound)
	}
	if err != nil {
		return nil, ClassifyQueryError(fmt.Errorf("Participant %s: %w", address, err))
	}
	if resp == nil || resp.Participant.Address == "" {
		return nil, ErrParticipantNotFound
	}

	return &HostInfo{
		Address: resp.Participant.Address,
		URL:     resp.Participant.InferenceUrl,
	}, nil
}

func (b *GRPCBridge) GetValidationThreshold(epochID uint64, modelID string) (*Decimal, error) {
	if b == nil || b.client == nil {
		return nil, fmt.Errorf("grpc bridge: chain client is nil")
	}
	resp, err := b.client.InferenceQueryClient().EpochGroupData(context.Background(),
		&inferencetypes.QueryGetEpochGroupDataRequest{
			EpochIndex: epochID,
			ModelId:    modelID,
		})
	if err != nil {
		return nil, fmt.Errorf("EpochGroupData epoch=%d model=%s: %w", epochID, modelID, err)
	}
	if resp == nil {
		return nil, fmt.Errorf("validation threshold not found for epoch %d model %s", epochID, modelID)
	}
	egd := resp.EpochGroupData
	if egd.ModelSnapshot == nil || egd.ModelSnapshot.ValidationThreshold == nil {
		return nil, fmt.Errorf("validation threshold not found for epoch %d model %s", epochID, modelID)
	}
	threshold := egd.ModelSnapshot.ValidationThreshold
	return &Decimal{
		Value:    threshold.Value,
		Exponent: threshold.Exponent,
	}, nil
}

func (b *GRPCBridge) VerifyWarmKey(warmAddress, validatorAddress string) (bool, error) {
	if b == nil || b.warmKeys == nil {
		return false, fmt.Errorf("grpc bridge: chain client is nil")
	}
	return IsWarmKeyLive(b.warmKeys, validatorAddress, warmAddress, time.Now())
}

func (b *GRPCBridge) ConsensusWarmKey(warmAddress, validatorAddress string) (bool, error) {
	if b == nil || b.warmKeys == nil {
		return false, fmt.Errorf("grpc bridge: chain client is nil")
	}
	return b.warmKeys.HasUnendedGrant(validatorAddress, warmAddress)
}

func (b *GRPCBridge) OnEscrowCreated(_ EscrowInfo) error {
	return ErrNotImplemented
}

func (b *GRPCBridge) OnSettlementProposed(_ string, _ []byte, _ uint64) error {
	return ErrNotImplemented
}

func (b *GRPCBridge) OnSettlementFinalized(_ string) error {
	return ErrNotImplemented
}

func (b *GRPCBridge) SubmitDisputeState(_ string, _ []byte, _ uint64, _ map[uint32][]byte) error {
	return ErrNotImplemented
}

package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"common/chain"
	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/cmd/devshardd/events"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

const warmKeyMsgTypeGRPC = "/inference.inference.MsgStartInference"

// warmKeyQueryTimeout bounds a single grantee lookup. WarmKeyResolver has no
// context parameter, so the deadline has to be applied here.
const warmKeyQueryTimeout = 10 * time.Second

// hostInfoQueryTimeout bounds a single Participant lookup. GetHostInfo has no
// context parameter, so a stalled chain endpoint would otherwise hold the
// caller forever.
const hostInfoQueryTimeout = 10 * time.Second

type warmCacheKey struct {
	host string
	warm string
}

// Submitter broadcasts dispute state to the chain.
// Implemented by the wiring layer (e.g. common/chain/tx.Manager).
type Submitter interface {
	SubmitDisputeState(escrowID uint64, stateRoot []byte, nonce uint64, sigs map[uint32][]byte) error
}

// ChainBridge implements bridge.MainnetBridge using common/chain for all queries and actions.
// Handlers are registered by the session layer and dispatched on chain events.
type ChainBridge struct {
	client    *chain.Client
	submitter Submitter

	escrowCreatedHandler       func(bridge.EscrowInfo) error
	settlementProposedHandler  func(escrowID string, stateRoot []byte, nonce uint64) error
	settlementFinalizedHandler func(escrowID string) error

	warmCache sync.Map // warmCacheKey -> bool
}

var (
	_ bridge.MainnetBridge = (*ChainBridge)(nil)
)

// NewChainBridge creates a ChainBridge. submitter may be nil if SubmitDisputeState is not needed.
func NewChainBridge(client *chain.Client, submitter Submitter) *ChainBridge {
	return &ChainBridge{client: client, submitter: submitter}
}

func (b *ChainBridge) Subscribe(l *events.Listener) {
	l.OnDevshardEscrowCreated(func(_ context.Context, e events.DevshardEscrowCreatedEvent) {
		// The websocket event is id-only. Fetch once and hand the escrow to
		// OnEscrowCreatedHandler (directory warm). Do not CreateSession here.
		info, err := b.GetEscrow(e.EscrowID)
		if err != nil {
			slog.Warn("chain events: failed to fetch escrow", "escrow_id", e.EscrowID, "error", err)
			return
		}
		if err := b.OnEscrowCreated(*info); err != nil {
			slog.Warn("chain events: escrow created handler failed", "escrow_id", e.EscrowID, "error", err)
		}
	})
	// TODO: OnSettlementProposed?
	l.OnDevshardEscrowSettled(func(_ context.Context, e events.DevshardEscrowSettledEvent) {
		if err := b.OnSettlementFinalized(e.EscrowID); err != nil {
			slog.Warn("chain events: settlement finalized handler failed", "escrow_id", e.EscrowID, "error", err)
		}
	})
}

func (b *ChainBridge) OnEscrowCreatedHandler(fn func(bridge.EscrowInfo) error) {
	b.escrowCreatedHandler = fn
}

func (b *ChainBridge) OnSettlementProposedHandler(fn func(string, []byte, uint64) error) {
	b.settlementProposedHandler = fn
}

func (b *ChainBridge) OnSettlementFinalizedHandler(fn func(string) error) {
	b.settlementFinalizedHandler = fn
}

func parseEscrowID(escrowID string) (uint64, error) {
	return devshardpkg.ParseEscrowID(escrowID)
}

// -- MainnetBridge query methods --

func (b *ChainBridge) GetEscrow(escrowID string) (*bridge.EscrowInfo, error) {
	id, err := parseEscrowID(escrowID)
	if err != nil {
		return nil, err
	}

	resp, err := b.client.InferenceQueryClient().DevshardEscrow(context.Background(),
		&inferencetypes.QueryGetDevshardEscrowRequest{Id: id})
	if err != nil {
		return nil, bridge.ClassifyQueryError(fmt.Errorf("DevshardEscrow %s: %w", escrowID, err))
	}
	if resp == nil || !resp.Found || resp.Escrow == nil {
		return nil, bridge.ErrEscrowNotFound
	}

	return bridge.EscrowInfoFromQuery(id, resp.Escrow)
}

func (b *ChainBridge) GetHostInfo(address string) (*bridge.HostInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), hostInfoQueryTimeout)
	defer cancel()
	resp, err := b.client.InferenceQueryClient().Participant(ctx,
		&inferencetypes.QueryGetParticipantRequest{Index: address})
	if err != nil {
		return nil, bridge.ClassifyQueryError(fmt.Errorf("Participant %s: %w", address, err))
	}

	return &bridge.HostInfo{
		Address: resp.Participant.Address,
		URL:     resp.Participant.InferenceUrl,
	}, nil
}

func (b *ChainBridge) GetValidationThreshold(epochID uint64, modelID string) (*bridge.Decimal, error) {
	snapshot, err := b.modelSnapshot(context.Background(), epochID, modelID)
	if err != nil {
		return nil, err
	}
	if snapshot.ValidationThreshold == nil {
		return nil, fmt.Errorf("validation threshold not found for epoch %d model %s", epochID, modelID)
	}
	return &bridge.Decimal{
		Value:    snapshot.ValidationThreshold.Value,
		Exponent: snapshot.ValidationThreshold.Exponent,
	}, nil
}

// GetTapeModel checks that the epoch has a model snapshot.
// The current chain schema has no tape thresholds. Zero selects the local defaults.
func (b *ChainBridge) GetTapeModel(epochID uint64, modelID string) (flipRate, endGapLimit float64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), hostInfoQueryTimeout)
	defer cancel()
	_, err = b.modelSnapshot(ctx, epochID, modelID)
	return 0, 0, err
}

// GetModelSource returns the Hugging Face repo and commit the chain pins for the model in the epoch.
func (b *ChainBridge) GetModelSource(ctx context.Context, epochID uint64, modelID string) (hfRepo, hfCommit string, err error) {
	snapshot, err := b.modelSnapshot(ctx, epochID, modelID)
	if err != nil {
		return "", "", err
	}
	return snapshot.HfRepo, snapshot.HfCommit, nil
}

func (b *ChainBridge) modelSnapshot(ctx context.Context, epochID uint64, modelID string) (*inferencetypes.Model, error) {
	resp, err := b.client.InferenceQueryClient().EpochGroupData(ctx,
		&inferencetypes.QueryGetEpochGroupDataRequest{
			EpochIndex: epochID,
			ModelId:    modelID,
		})
	if err != nil {
		return nil, fmt.Errorf("EpochGroupData epoch=%d model=%s: %w", epochID, modelID, err)
	}
	if resp == nil || resp.EpochGroupData.ModelSnapshot == nil {
		return nil, fmt.Errorf("model snapshot not found for epoch %d model %s", epochID, modelID)
	}
	return resp.EpochGroupData.ModelSnapshot, nil
}

// GetTapeModel returns zero for each threshold missing from the epoch snapshot.
func (b *ChainBridge) GetTapeModel(epochID uint64, modelID string) (flipRate, endGapLimit float64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	snapshot, err := b.modelSnapshot(ctx, epochID, modelID)
	if err != nil {
		return 0, 0, err
	}
	if d := snapshot.TapeFlipRate; d != nil {
		flipRate = d.ToFloat()
	}
	if d := snapshot.TapeEndGapLimit; d != nil {
		endGapLimit = d.ToFloat()
	}
	return flipRate, endGapLimit, nil
}

func (b *ChainBridge) modelSnapshot(ctx context.Context, epochID uint64, modelID string) (*inferencetypes.Model, error) {
	resp, err := b.client.InferenceQueryClient().EpochGroupData(ctx,
		&inferencetypes.QueryGetEpochGroupDataRequest{
			EpochIndex: epochID,
			ModelId:    modelID,
		})
	if err != nil {
		return nil, fmt.Errorf("EpochGroupData epoch=%d model=%s: %w", epochID, modelID, err)
	}
	if resp == nil || resp.EpochGroupData.ModelSnapshot == nil {
		return nil, fmt.Errorf("model snapshot not found for epoch %d model %s", epochID, modelID)
	}
	return resp.EpochGroupData.ModelSnapshot, nil
}

func (b *ChainBridge) VerifyWarmKey(warmAddress, validatorAddress string) (bool, error) {
	key := warmCacheKey{host: validatorAddress, warm: warmAddress}
	if cached, ok := b.warmCache.Load(key); ok {
		return cached.(bool), nil
	}

	// Callers reach this from state-machine apply while holding session locks,
	// so an unresponsive node must not stall the escrow indefinitely.
	ctx, cancel := context.WithTimeout(context.Background(), warmKeyQueryTimeout)
	defer cancel()
	resp, err := b.client.InferenceQueryClient().GranteesByMessageType(ctx,
		&inferencetypes.QueryGranteesByMessageTypeRequest{
			GranterAddress: validatorAddress,
			MessageTypeUrl: warmKeyMsgTypeGRPC,
		})
	if err != nil {
		return false, fmt.Errorf("GranteesByMessageType: %w", err)
	}

	found := false
	for _, g := range resp.Grantees {
		if g.Address == warmAddress {
			found = true
			break
		}
	}
	b.warmCache.Store(key, found)
	return found, nil
}

// -- MainnetBridge notification methods --

func (b *ChainBridge) OnEscrowCreated(escrow bridge.EscrowInfo) error {
	if b.escrowCreatedHandler != nil {
		return b.escrowCreatedHandler(escrow)
	}
	return nil
}

func (b *ChainBridge) OnSettlementProposed(escrowID string, stateRoot []byte, nonce uint64) error {
	if b.settlementProposedHandler != nil {
		return b.settlementProposedHandler(escrowID, stateRoot, nonce)
	}
	return nil
}

func (b *ChainBridge) OnSettlementFinalized(escrowID string) error {
	if b.settlementFinalizedHandler != nil {
		return b.settlementFinalizedHandler(escrowID)
	}
	return nil
}

// -- MainnetBridge action methods --

func (b *ChainBridge) SubmitDisputeState(escrowID string, stateRoot []byte, nonce uint64, sigs map[uint32][]byte) error {
	if b.submitter == nil {
		return bridge.ErrNotImplemented
	}
	id, err := parseEscrowID(escrowID)
	if err != nil {
		return err
	}
	return b.submitter.SubmitDisputeState(id, stateRoot, nonce, sigs)
}

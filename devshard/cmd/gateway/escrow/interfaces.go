package escrow

import (
	"context"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store"
	"devshard/gatewayprotocol/settlement"
	"devshard/signing"
	"devshard/types"
)

// Satisfied by *chain.TxClient. See README.md, "What this package expects of others".
type escrowTxClient interface {
	CreateEscrow(ctx context.Context, signer *signing.Secp256k1Signer, amount uint64, modelID string, onPrepared func(txHash string) error) (chain.CreateEscrowResult, error)
	SettleEscrow(ctx context.Context, signer *signing.Secp256k1Signer, input settlement.Message, onPrepared func(txHash string) error) (chain.SettleEscrowResult, error)
	TxCommitted(ctx context.Context, txHash string) (bool, error)
	GetTxEscrowID(ctx context.Context, txHash string) (escrowID uint64, found bool, err error)
	GetEscrow(ctx context.Context, escrowID string) (chain.EscrowInfo, bool, error)
}

// Satisfied by *chain.TxClient; it turns on everything that reads chain epochs. See README.md, "Chain epochs and amounts".
type escrowLookup interface {
	GetEscrow(ctx context.Context, escrowID string) (chain.EscrowInfo, bool, error)
}

// Satisfied by store.Store.
type escrowStore interface {
	ListDevshards(ctx context.Context) ([]store.DevshardRecord, error)
	Devshard(ctx context.Context, escrowID string) (store.DevshardRecord, bool, error)
	UpsertDevshard(ctx context.Context, record store.DevshardRecord) error
	SetDevshardActive(ctx context.Context, escrowID string, active bool) error
	MarkDevshardGoneFromChain(ctx context.Context, escrowID string) error
	SetDevshardChainFacts(ctx context.Context, escrowID string, chainEpoch, amount uint64) error
	SetDevshardSettlementPending(ctx context.Context, escrowID string, pending bool) error
	ParkForSettlement(ctx context.Context, escrowID string) error
	ParkForSettlementIfActive(ctx context.Context, escrowID string) (bool, error)
	DevshardSettleTxHash(ctx context.Context, escrowID string) (string, time.Time, error)
	SetDevshardRotationRole(ctx context.Context, escrowID string, role store.Role) error
	SetDevshardSettleTxHash(ctx context.Context, escrowID, txHash string) error
	DeleteDevshard(ctx context.Context, escrowID string) error
	SaveCommitment(ctx context.Context, c store.Commitment) error
	LoadCommitments(ctx context.Context) ([]store.Commitment, error)
	DeleteCommitment(ctx context.Context, txHash string) error
	SaveRotationStatus(ctx context.Context, s store.RotationStatus) error
	WithRetry(ctx context.Context, fn func() error) error
}

// Satisfied by *chain.PhaseObserver.
type snapshotSource interface {
	Snapshot() chain.PhaseSnapshot
}

// SignerSource resolves the signer holding the key named by a PrivateKeyEnv.
type SignerSource interface {
	SignerFor(privateKeyEnv string) (*signing.Secp256k1Signer, error)
}

// TimeoutSweeper posts the votes still due on an escrow before it finalizes. The schedule posts them; a tick does not. See README.md, "Settlement and retirement".
type TimeoutSweeper interface {
	SweepBeforeFinalize(ctx context.Context, escrowID string, budget int) (due, applied, failed int, err error)
}

// SweepRecorder counts what one sweep tick did.
type SweepRecorder interface {
	RecordSweep(due, applied, failed int)
}

type SettlementSource interface {
	Retire(escrowID string) error // synchronous: no nonce can be committed on the escrow after it returns
	IsBusy(escrowID string) bool
	Finalize(ctx context.Context, escrowID string) error // idempotent: no-op if already finalized
	FinalizeForced(ctx context.Context, escrowID string) ([]uint64, error)
	BuildSettlement(ctx context.Context, escrowID string) (settlement.Message, error)
}

// spareSignatureCollector is a SettlementSource that can ask the hosts missing from a settled escrow's signatures again. See README.md, "Reconciling a settle that may already have landed".
type spareSignatureCollector interface {
	CollectSpareSignatures(ctx context.Context, escrowID string) error
}

// nonceCapRetirer is a SettlementSource whose Retire for a nonce cap still lets the escrow's running races escalate on it while it stays busy. See ../docs/routing.md, "Picking an escrow".
type nonceCapRetirer interface {
	RetireAtNonceCap(escrowID string) error
}

// ExhaustionProbe names the reason routing would retire an escrow on, empty while it may still be picked. See README.md, "Depletion marks".
type ExhaustionProbe interface {
	Exhaustion(escrowID string) scheduler.ExhaustionReason
}

// EscrowMoney is one live escrow's money as the funding planner reads it. See README.md, "The funding planner".
type EscrowMoney struct {
	Config      types.SessionConfig
	Balance     uint64
	TokenPrice  uint64
	FeePerNonce uint64
	Open        []types.InferenceRecord
	Holds       uint64
}

// FundingReader reads a live escrow's money for the funding planner; the composition root satisfies it.
type FundingReader interface {
	EscrowMoney(escrowID string) (EscrowMoney, bool)
}

// lifecycleNarrator is satisfied by *journal.Journal; each method names one transition an operator reads the log for. See README.md, "What this package expects of others".
type lifecycleNarrator interface {
	EscrowCreated(escrowID, model string, role store.Role, reason string, epoch uint64, txHash string)
	EscrowRecovered(escrowID, model string, role store.Role, epoch uint64, txHash string)
	EscrowCreateUnderfunded(model string, role store.Role, have, need uint64)
	EscrowCreateBelowFloor(model string, role store.Role, amount, floor uint64)
	EscrowReserveTaken(escrowID string)
	CommitmentCleared(txHash, model string, role store.Role, epoch uint64, reason string)
	EscrowGoneFromChain(escrowID string)
	EscrowDeadlineReached(escrowID string, chainEpoch uint64, settleBy int64)
	EscrowDeadlineUnsettled(escrowID string, settleBy int64, reason string)
	SettleMarginShort(marginBlocks int64, blockTime, need time.Duration)
	EscrowDeadlinesProjected(height, projected int64, staleFor time.Duration)
	EscrowChainFactsUnresolved(escrowID, reason string)
	EscrowMarkedForReplacement(escrowID, reason string)
	RotationSkipped(model string, role store.Role, epoch uint64)
	RegularsPromotedToTemp(model string, epoch uint64, promoted int)
	BridgePrepared(model string, epoch uint64, created, retired int)
	BridgeFinished(model string, epoch uint64, created, retired int)
	EscrowParked(escrowID string)
	EscrowSettled(escrowID, model, txHash, settler string)
	SettlementReconciled(escrowID, txHash string)
	SettledRecordDropped(escrowID string)
	EscrowTickFailed(err error)
	TimeoutsSwept(due, applied, failed int)
	SweepGraceIgnored(graceSeconds int64)
	EscrowSettledPastUnresolved(escrowID string, nonces []uint64)
	EscrowPlanned(model string, creates, retires int, reasons string, moneyShort bool, need, liquid uint64, fullCount int)
	EscrowStarved(escrowID string, free uint64)
	EscrowFull(escrowID string, free uint64)
	FundingGuaranteeBroken(model string, have, want int)
	FundingMisconfigured(model string, amount, need uint64)
	EscrowBudgetReached(model string, counted, maxUnsettled int)
	FundingPlanFailed(err error)
}

package escrow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/store"
)

// ErrUnknownEscrow means the registry has no row for the escrow, ErrEscrowPruned that the chain pruned it after its settlement window, ErrEscrowSettledOnChain that the chain already holds its settlement. See README.md, "Settlement and retirement".
var (
	ErrDevshardBusy = chain.ErrDevshardBusy

	ErrUnknownEscrow = errors.New("unknown escrow")

	ErrSettlementInFlight = errors.New("settlement already in flight")

	ErrEscrowPruned = errors.New("escrow pruned on chain")

	ErrEscrowSettledOnChain = errors.New("escrow already settled on chain")
)

type (
	parkNarration bool

	retirementCause bool
)

// See escrows.md, "Settlement and retirement".
const (
	pendingSettleBudget    = 4
	urgentSettleBudget     = 8
	failedSweepRetryWindow = 4 * TickInterval

	narratePark       parkNarration = true
	skipParkNarration parkNarration = false

	retireOrdinary    retirementCause = false
	retireForNonceCap retirementCause = true
)

// parkedToSettle is the settlement order: the nearest deadline first, then the escrow id.
func (m *Manager) parkedToSettle(snapshot chain.PhaseSnapshot, devshards []store.DevshardRecord) []pendingSettle {
	policy := newSettlementPolicy(m.config.Load().Rotation)
	var parked []pendingSettle
	for _, record := range devshards {
		if record.Active || !record.SettlementPending || goneFromChain(record) {
			continue
		}
		if !policy.settles(record.Model, ownEpochOver(record, snapshot)) {
			continue
		}
		parked = append(parked, pendingSettle{record: record, deadline: m.deadlineOf(record, snapshot)})
	}
	slices.SortStableFunc(parked, func(left, right pendingSettle) int {
		return cmp.Or(cmp.Compare(left.deadline.order(), right.deadline.order()), cmp.Compare(left.record.EscrowID, right.record.EscrowID))
	})
	return parked
}

func (m *Manager) settleParked(ctx context.Context, parked []pendingSettle) error {
	admitted := m.admitParked(parked)
	var (
		settling  sync.WaitGroup
		collected sync.Mutex
		failures  []error
	)
	for _, settle := range admitted {
		settling.Go(func() {
			defer settle.leave()
			_, err := m.settleAndDrop(ctx, settle.record, settle.urgent, retireOrdinary)
			if err == nil || nothingLeftToSettle(err) || deferredRetire(err) || errors.Is(err, store.ErrDevshardNotFound) {
				return
			}
			collected.Lock()
			failures = append(failures, err)
			collected.Unlock()
		})
	}
	settling.Wait()
	return errors.Join(failures...)
}

func (m *Manager) admitParked(parked []pendingSettle) []admittedSettle {
	var admitted []admittedSettle
	for _, pending := range parked {
		if m.settling.inFlight.has(pending.record.EscrowID) {
			continue
		}
		urgent := pending.deadline.inMargin
		slots, limit := &m.settling.budgeted, pendingSettleBudget
		if urgent {
			slots, limit = &m.settling.urgent, urgentSettleBudget
		}
		if leave, entered := slots.enterWithin(pending.record.EscrowID, limit); entered {
			admitted = append(admitted, admittedSettle{record: pending.record, urgent: urgent, leave: leave})
		}
	}
	return admitted
}

type admittedSettle struct {
	record store.DevshardRecord
	urgent bool
	leave  func()
}

type pendingSettle struct {
	record   store.DevshardRecord
	deadline settleDeadline
}

// Settle settles one escrow on demand, on the same path the rotation lifecycle uses; force crosses the busy check alone. See ../docs/operations.md.
func (m *Manager) Settle(ctx context.Context, escrowID string, force bool) (chain.SettleEscrowResult, error) {
	record, found, err := m.store.Devshard(ctx, escrowID)
	if err != nil {
		return chain.SettleEscrowResult{}, fmt.Errorf("reading devshard %s: %w", escrowID, err)
	}
	if !found {
		return chain.SettleEscrowResult{}, fmt.Errorf("settling escrow %s: %w", escrowID, ErrUnknownEscrow)
	}
	return m.settleAndDrop(ctx, record, force, retireOrdinary)
}

func (m *Manager) park(ctx context.Context, escrowID string) error {
	return m.parkAs(ctx, escrowID, narratePark, retireOrdinary)
}

// parkAs writes inactive and pending in one statement, then stops routing -- the order the busy check relies on.
func (m *Manager) parkAs(ctx context.Context, escrowID string, narration parkNarration, cause retirementCause) error {
	if err := m.store.WithRetry(ctx, func() error {
		return m.store.ParkForSettlement(ctx, escrowID)
	}); err != nil {
		return fmt.Errorf("parking escrow %s for settlement: %w", escrowID, err)
	}
	return m.stopRouting(escrowID, narration, cause)
}

// parkIfServing parks only a serving escrow and reports whether this call parked it. See README.md, "Depletion marks".
func (m *Manager) parkIfServing(ctx context.Context, escrowID string) (bool, error) {
	var parked bool
	if err := m.store.WithRetry(ctx, func() error {
		var err error
		parked, err = m.store.ParkForSettlementIfActive(ctx, escrowID)
		return err
	}); err != nil {
		return false, fmt.Errorf("parking escrow %s for settlement: %w", escrowID, err)
	}
	if !parked {
		return false, nil
	}
	return true, m.stopRouting(escrowID, narratePark, retireOrdinary)
}

func (m *Manager) stopRouting(escrowID string, narration parkNarration, cause retirementCause) error {
	retire := m.settlementSource.Retire
	if capped, ok := m.settlementSource.(nonceCapRetirer); ok && cause == retireForNonceCap {
		retire = capped.RetireAtNonceCap
	}
	if err := retire(escrowID); err != nil {
		return fmt.Errorf("retiring escrow %s from routing: %w", escrowID, err)
	}
	if narration == narratePark {
		m.narrator.EscrowParked(escrowID)
	}
	return nil
}

func parkNarrationOf(record store.DevshardRecord) parkNarration {
	if !record.Active && record.SettlementPending {
		return skipParkNarration
	}
	return narratePark
}

// settle clears SettlementPending only once the broadcast is confirmed. See README.md, "Settlement and retirement".
func (m *Manager) settle(ctx context.Context, record store.DevshardRecord, force bool) (chain.SettleEscrowResult, error) {
	leave, busy := m.settling.inFlight.enter(record.EscrowID)
	if busy {
		return chain.SettleEscrowResult{}, ErrSettlementInFlight
	}
	defer leave()
	return m.settleEntered(ctx, record, force, retireOrdinary)
}

func (m *Manager) settleEntered(ctx context.Context, record store.DevshardRecord, force bool, cause retirementCause) (chain.SettleEscrowResult, error) {
	// Parked before the reconciliation: the caller deletes the row on success, and a row that is gone can no longer un-publish the escrow.
	if err := m.parkAs(ctx, record.EscrowID, parkNarrationOf(record), cause); err != nil {
		return chain.SettleEscrowResult{}, err
	}

	if hash, settled, err := m.alreadySettled(ctx, record); err != nil {
		return chain.SettleEscrowResult{}, err
	} else if settled {
		return chain.SettleEscrowResult{EscrowID: numericEscrowID(record.EscrowID), TxHash: hash}, nil
	}

	// busy is a deferred-settle signal, not a failure: the now-retired escrow drains, then a retrigger settles it.
	if !force && m.settlementSource.IsBusy(record.EscrowID) {
		return chain.SettleEscrowResult{}, ErrDevshardBusy
	}

	onChain, chainAnswered, ended := m.endedOnChain(ctx, record)
	if ended != nil {
		return chain.SettleEscrowResult{}, fmt.Errorf("settling escrow %s: %w", record.EscrowID, ended)
	}

	signer, err := m.signer.SignerFor(record.PrivateKeyEnv)
	if err != nil {
		return chain.SettleEscrowResult{}, fmt.Errorf("resolving signer for escrow %s: %w", record.EscrowID, err)
	}
	if err := m.sweepBeforeFinalize(ctx, record.EscrowID, force); err != nil {
		return chain.SettleEscrowResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return chain.SettleEscrowResult{}, fmt.Errorf("settling escrow %s: %w", record.EscrowID, err)
	}
	if err := m.settlementSource.Finalize(ctx, record.EscrowID); err != nil {
		return chain.SettleEscrowResult{}, fmt.Errorf("finalizing escrow %s: %w", record.EscrowID, err)
	}
	input, err := m.settlementSource.BuildSettlement(ctx, record.EscrowID)
	if err != nil {
		return chain.SettleEscrowResult{}, fmt.Errorf("building settlement for escrow %s: %w", record.EscrowID, err)
	}
	recordHash := func(txHash string) error {
		return m.store.WithRetry(ctx, func() error { return m.store.SetDevshardSettleTxHash(ctx, record.EscrowID, txHash) })
	}

	// Screen the settlement against the chain's own signature rule before spending a fee. The chain rejects a settle deterministically when a slot signature recovers to the wrong address or the payload cannot reach quorum, and re-broadcasting that payload only burns the fee again. Drop the signatures the chain would refuse; if what remains still meets quorum, send only those; if it does not, keep the escrow parked rather than broadcast a guaranteed rejection. The slots screened against are the escrow's real ones, already read by the endedOnChain lookup above: slots never change once an escrow exists, so reusing that answer costs no extra round trip. When the chain did not answer, or answered with an escrow carrying no slots, there is nothing to screen against and the settlement goes out as built, exactly as before the pre-check existed; the chain's own quorum check still refuses a payload it cannot verify, and the TxFailureError backstop below stops re-broadcasting what it refused deterministically. See README.md, "Settlement and retirement".
	if chainAnswered && len(onChain.Slots) > 0 {
		builtFingerprint := settlementFingerprint(input)
		screen, screenErr := screenSlotSigs(ctx, input, onChain.Slots, settlementSigVerifier, m.tx.WarmKeyGranted)
		if screenErr != nil {
			// Only the signature content's proto marshal can fail here, and that is a bug in this process, not a chain state: broadcast nothing and let the tick retry.
			return chain.SettleEscrowResult{}, fmt.Errorf("settling escrow %s: %w", record.EscrowID, screenErr)
		}
		// One log line per dropped signature, once per drop set: a parked escrow re-screens the same payload every tick, and the same drops are not new news every time. The key carries the dropped slot ids because the built payload can stay identical while a warm-key grant revoked on chain makes the screen drop one more signature; that new drop is new news.
		if m.dropsNarrated.markChanged(record.EscrowID, dropSetKey(builtFingerprint, screen.dropped)) {
			for _, drop := range screen.dropped {
				m.narrator.SettlementSignatureDropped(record.EscrowID, drop.Slot, drop.Recovered, drop.Expected, drop.Reason)
			}
		}
		if screen.belowQuorum() {
			if m.unsignableNarrated.markChanged(record.EscrowID, builtFingerprint) {
				m.narrator.SettlementUnsignable(record.EscrowID, input.Nonce, fmt.Sprintf("%d of %d slot signatures verify on chain; quorum needs %d", len(screen.kept), len(input.SlotSigs), screen.quorum))
			}
			return chain.SettleEscrowResult{}, fmt.Errorf("settling escrow %s: %w", record.EscrowID, ErrSettlementUnsignable)
		}
		input.SlotSigs = screen.kept
	}
	// The fingerprint identifies the payload about to be broadcast, after filtering: the chain's refusal of an earlier, byte-identical payload is what stops the re-broadcast.
	fingerprint := settlementFingerprint(input)
	// A payload the signatures no longer produce must not inherit an earlier payload's refusal or the narration of it: clear both unless this exact payload is the one the chain refused, so a refusal that returns after the signatures changed and back is narrated again instead of parking silently.
	m.chainRefused.clearUnless(record.EscrowID, fingerprint)
	m.chainRefusedNarrated.clearUnless(record.EscrowID, fingerprint)
	if m.chainRefused.matches(record.EscrowID, fingerprint) {
		// The chain already refused this exact payload with a deterministic signature error; re-broadcasting it would only burn the fee again. Narrate once that the gateway has stopped retrying it, so a parked escrow is not silent about why it is not settling.
		if m.chainRefusedNarrated.markChanged(record.EscrowID, fingerprint) {
			m.narrator.SettlementUnsignable(record.EscrowID, input.Nonce, "chain refused this settlement payload; not re-broadcasting until signatures change")
		}
		return chain.SettleEscrowResult{}, fmt.Errorf("settling escrow %s: %w", record.EscrowID, ErrSettlementUnsignable)
	}

	result, err := m.tx.SettleEscrow(ctx, signer, input, recordHash)
	if err != nil {
		var txFail *chain.TxFailureError
		if errors.As(err, &txFail) && isDeterministicSignatureRejection(txFail.RawLog) {
			// Remember the refused payload so the next tick does not re-broadcast it; a transient refusal is not recorded and keeps retrying.
			m.chainRefused.remember(record.EscrowID, fingerprint)
		}
		failure := fmt.Errorf("settling escrow %s: %w", record.EscrowID, err)
		if errors.Is(err, chain.ErrTxRejected) {
			return chain.SettleEscrowResult{}, errors.Join(failure, m.clearSettleTxHash(ctx, record.EscrowID))
		}
		return chain.SettleEscrowResult{}, failure
	}
	m.narrator.EscrowSettled(record.EscrowID, record.Model, result.TxHash, result.Settler)

	if err := m.store.WithRetry(ctx, func() error {
		return m.store.SetDevshardSettlementPending(ctx, record.EscrowID, false)
	}); err != nil {
		return result, fmt.Errorf("clearing settlement pending for escrow %s: %w", record.EscrowID, err)
	}
	return result, nil
}

func (m *Manager) sweepBeforeFinalize(ctx context.Context, escrowID string, force bool) error {
	if m.timeoutSweeper == nil {
		return nil
	}
	budget := int(m.config.Load().TimeoutSweep.BudgetPerTick)
	if budget <= 0 {
		return nil
	}
	due, applied, failed, err := m.timeoutSweeper.SweepBeforeFinalize(ctx, escrowID, budget)
	m.recordSweep(due, applied, failed)
	if err != nil {
		return fmt.Errorf("sweeping execution timeouts of escrow %s: %w", escrowID, err)
	}
	if !force && due >= budget && applied > 0 {
		return fmt.Errorf("%w: escrow %s spent its timeout sweep budget with votes still landing", ErrDevshardBusy, escrowID)
	}
	if !force && failed > 0 && ctx.Err() == nil && m.settling.sweepRetries.retrying(escrowID, m.now()) {
		return fmt.Errorf("%w: escrow %s failed %d timeout votes; finalize waits to retry them", ErrDevshardBusy, escrowID, failed)
	}
	m.settling.sweepRetries.forget(escrowID)
	return nil
}

// endedOnChain fails open: only the chain answering that the escrow is already settled, or absent once its epoch can have been pruned, counts. It also hands back the chain's view of the escrow and whether the chain answered at all, so the settlement pre-check can screen slot signatures against the escrow's real slots without a second lookup. See escrows.md, "An escrow the chain has pruned".
func (m *Manager) endedOnChain(ctx context.Context, record store.DevshardRecord) (chain.EscrowInfo, bool, error) {
	onChain, found, err := m.tx.GetEscrow(ctx, record.EscrowID)
	answered := err == nil
	switch {
	case answered && !found && m.prunableOnChain(record):
		return chain.EscrowInfo{}, false, ErrEscrowPruned
	case answered && onChain.Settled:
		return chain.EscrowInfo{}, false, ErrEscrowSettledOnChain
	}
	return onChain, answered, nil
}

func nothingLeftToSettle(err error) bool {
	return errors.Is(err, ErrEscrowPruned) || errors.Is(err, ErrEscrowSettledOnChain)
}

// settleAndDrop drops the row once nothing is left to settle: after a confirmed settlement, or once the chain has pruned or already settled the escrow.
func (m *Manager) settleAndDrop(ctx context.Context, record store.DevshardRecord, force bool, cause retirementCause) (chain.SettleEscrowResult, error) {
	leave, busy := m.settling.inFlight.enter(record.EscrowID)
	if busy {
		return chain.SettleEscrowResult{}, ErrSettlementInFlight
	}
	defer leave()
	result, err := m.settleEntered(ctx, record, force, cause)
	if err != nil && !nothingLeftToSettle(err) {
		return result, err
	}
	if dropErr := m.deleteSettled(ctx, record.EscrowID); dropErr != nil {
		return result, dropErr
	}
	return result, err
}

// alreadySettled reports whether the transaction this escrow last broadcast landed. See escrows.md, "Settlement and retirement".
func (m *Manager) alreadySettled(ctx context.Context, record store.DevshardRecord) (string, bool, error) {
	hash, broadcastAt, err := m.store.DevshardSettleTxHash(ctx, record.EscrowID)
	if err != nil {
		return "", false, fmt.Errorf("reading settle tx of escrow %s: %w", record.EscrowID, err)
	}
	if hash == "" {
		return "", false, nil
	}
	succeeded, err := m.tx.TxCommitted(ctx, hash)
	switch {
	case errors.Is(err, chain.ErrTxNotFound) && m.settleTxMayStillLand(broadcastAt):
		// Not indexed yet is not never landed: an unordered tx stays landable for its whole TTL.
		return "", false, ErrSettlementInFlight
	case errors.Is(err, chain.ErrTxNotFound):
		return "", false, m.clearSettleTxHash(ctx, record.EscrowID) // past its TTL: a fresh transaction is right
	case err != nil:
		return "", false, fmt.Errorf("checking settle tx %s for escrow %s: %w", hash, record.EscrowID, err)
	case !succeeded:
		return "", false, m.clearSettleTxHash(ctx, record.EscrowID) // committed and rejected: retry is right
	}
	m.narrator.SettlementReconciled(record.EscrowID, hash)
	return hash, true, nil
}

// A missing broadcast stamp counts as past the window -- the create path defaults the other way. See README.md, "Reconciling a settle that may already have landed".
func (m *Manager) settleTxMayStillLand(broadcastAt time.Time) bool {
	if broadcastAt.IsZero() {
		return false
	}
	return m.now().Sub(broadcastAt) <= commitmentReconcileGrace
}

func (m *Manager) clearSettleTxHash(ctx context.Context, escrowID string) error {
	if err := m.store.WithRetry(ctx, func() error { return m.store.SetDevshardSettleTxHash(ctx, escrowID, "") }); err != nil {
		return fmt.Errorf("clearing settle tx hash for escrow %s: %w", escrowID, err)
	}
	return nil
}

func numericEscrowID(escrowID string) uint64 {
	parsed, err := strconv.ParseUint(escrowID, 10, 64)
	if err != nil {
		return 0
	}
	return parsed
}

// retire honors the model's settlement policy. See README.md, "Settlement and retirement".
func (m *Manager) retire(ctx context.Context, record store.DevshardRecord) error {
	return m.retireFor(ctx, record, retireOrdinary)
}

func (m *Manager) retireFor(ctx context.Context, record store.DevshardRecord, cause retirementCause) error {
	// Parked only: the row names the sole key that can settle this escrow later, so it outlives retirement.
	if !newSettlementPolicy(m.config.Load().Rotation).settlesAtRetirement(record.Model) {
		return m.parkAs(ctx, record.EscrowID, narratePark, cause)
	}

	if _, err := m.settleAndDrop(ctx, record, false, cause); err != nil && !nothingLeftToSettle(err) {
		return err // busy, deduped or broadcast failure: stays registered, inactive, pending -- not deleted.
	}
	return nil
}

// deleteSettled drops the row that named the only key able to settle the escrow, so it runs only after success.
func (m *Manager) deleteSettled(ctx context.Context, escrowID string) error {
	if err := m.store.WithRetry(ctx, func() error { return m.store.DeleteDevshard(ctx, escrowID) }); err != nil {
		return fmt.Errorf("deleting settled escrow %s: %w", escrowID, err)
	}
	m.settling.sweepRetries.forget(escrowID)
	m.unsignableNarrated.forget(escrowID)
	m.dropsNarrated.forget(escrowID)
	m.chainRefused.forget(escrowID)
	m.chainRefusedNarrated.forget(escrowID)
	m.narrator.SettledRecordDropped(escrowID)
	return nil
}

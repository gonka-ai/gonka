package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"common/completionapi"

	"devshard/state"
	"devshard/types"
)

type FinishProposerVerifier interface {
	VerifyFinishProposerSig(msg *types.MsgFinishInference) error
}

// See docs/host-timeout-verification.md, "Evidence".
type EvidenceVerifier interface {
	CheckEvidence(rec *types.InferenceRecord, txs ...*types.DevshardTx) error
	TimeoutDue(inferenceID uint64, reason types.TimeoutReason) error
}

const maxEvidenceChecks = 4

type TimeoutArtifacts struct {
	FinishTx        []byte
	ResponsePayload []byte
}

func (h *Host) VerifyFinishProposerSig(msg *types.MsgFinishInference) error {
	return h.sm.VerifyFinishProposerSig(msg)
}

func (h *Host) CheckEvidence(rec *types.InferenceRecord, txs ...*types.DevshardTx) error {
	return h.sm.CheckEvidence(rec, txs...)
}

func (h *Host) TimeoutDue(inferenceID uint64, reason types.TimeoutReason) error {
	return h.sm.TimeoutDue(inferenceID, reason)
}

func (h *Host) RefusalProofClosed(inferenceID uint64) bool {
	return h.sm.RefusalProofClosed(inferenceID)
}

type RefusalProofCloser interface {
	RefusalProofClosed(inferenceID uint64) bool
}

func refusalProofClosed(ev EvidenceVerifier, inferenceID uint64) bool {
	c, ok := ev.(RefusalProofCloser)
	return ok && c.RefusalProofClosed(inferenceID)
}

func timeoutDue(ev EvidenceVerifier, inferenceID uint64, reason types.TimeoutReason) bool {
	return ev != nil && ev.TimeoutDue(inferenceID, reason) == nil
}

var (
	_ FinishProposerVerifier = (*Host)(nil)
	_ EvidenceVerifier       = (*Host)(nil)
	_ RefusalProofCloser     = (*Host)(nil)
)

func verifiedConfirm(ev EvidenceVerifier, inferenceID uint64, rec *types.InferenceRecord, receipt []byte, pool []*types.DevshardTx) *types.DevshardTx {
	return verifiedConfirmIn(ev, inferenceID, rec, receipt, pool)
}

func verifiedConfirmIn(ev EvidenceVerifier, inferenceID uint64, rec *types.InferenceRecord, receipt []byte, pool []*types.DevshardTx) *types.DevshardTx {
	if ev == nil || rec == nil {
		return nil
	}
	checks := 0
	for _, tx := range pool {
		cs := tx.GetConfirmStart()
		if cs == nil || cs.InferenceId != inferenceID || len(cs.ExecutorSig) == 0 {
			continue
		}
		if receipt != nil && !bytes.Equal(receipt, cs.ExecutorSig) {
			continue
		}
		if checks == maxEvidenceChecks {
			return nil
		}
		checks++
		seq := state.EvidenceSequence(rec, nil, tx)
		if ev.CheckEvidence(rec, seq...) == nil {
			return tx
		}
	}
	return nil
}

func verifiedFinish(ev EvidenceVerifier, escrowID string, inferenceID uint64, rec *types.InferenceRecord, confirm *types.DevshardTx, pool []*types.DevshardTx) *types.DevshardTx {
	return verifiedFinishIn(ev, escrowID, inferenceID, rec, confirm, pool)
}

func verifiedFinishIn(ev EvidenceVerifier, escrowID string, inferenceID uint64, rec *types.InferenceRecord, confirm *types.DevshardTx, pool []*types.DevshardTx) *types.DevshardTx {
	if ev == nil || rec == nil {
		return nil
	}
	checks := 0
	for _, tx := range pool {
		fi := tx.GetFinishInference()
		// CheckEvidence would reject a finish for another escrow or slot, so it is skipped here.
		if fi == nil || fi.InferenceId != inferenceID || fi.EscrowId != escrowID || fi.ExecutorSlot != rec.ExecutorSlot {
			continue
		}
		seq := state.EvidenceSequence(rec, confirm, tx)
		if len(seq) == 0 {
			continue
		}
		if checks == maxEvidenceChecks {
			return nil
		}
		checks++
		if ev.CheckEvidence(rec, seq...) == nil {
			return tx
		}
	}
	return nil
}

type ExecutorClient interface {
	GetMempool(ctx context.Context) ([]*types.DevshardTx, error)

	ChallengeCatchUp(ctx context.Context, inferenceID uint64, diffs []types.DiffWire, protocolVersion string) error

	ChallengeReceipt(ctx context.Context, inferenceID uint64, payload *InferencePayload, diffs []types.Diff) (receipt []byte, mempool []*types.DevshardTx, err error)
}

type SessionTip interface {
	SessionHead(ctx context.Context) (nonce uint64, stateRoot []byte, err error)
}

// See docs/host-timeout-verification.md, "Paging".
type RefusalJournal interface {
	Anchor(nonce uint64, root []byte) (bool, error)
	Pages(ctx context.Context, from, to uint64, next func() uint64, fn func(page []types.DiffWire, more bool) (send func(context.Context) error, err error)) error
}

type TxSink interface {
	AddTx(tx *types.DevshardTx)
}

func RecoveryTxsFor(txs []*types.DevshardTx, inferenceID uint64) []*types.DevshardTx {
	var out []*types.DevshardTx
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == inferenceID {
			out = append(out, tx)
			continue
		}
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == inferenceID {
			out = append(out, tx)
		}
	}
	return out
}

func (h *Host) RecoveryTxList(inferenceID uint64, receipt []byte) ([]*types.DevshardTx, error) {
	pool, confirm, finish := h.mempool.recoveryTxs(inferenceID, receipt)
	if len(pool) <= types.MaxTxListSize {
		prioritized := make([]*types.DevshardTx, 0, len(pool))
		if confirm != nil {
			prioritized = append(prioritized, confirm)
		}
		if finish != nil {
			prioritized = append(prioritized, finish)
		}
		for _, tx := range pool {
			if tx != confirm && tx != finish {
				prioritized = append(prioritized, tx)
			}
		}
		return prioritized, nil
	}
	if confirm == nil || finish == nil {
		st, rec, ok := h.SnapshotForTimeout(inferenceID)
		if ok && rec != nil {
			if confirm == nil && rec.Status == types.StatusPending {
				confirm = verifiedConfirmIn(h, inferenceID, rec, receipt, pool)
			}
			if finish == nil && (rec.Status == types.StatusPending || rec.Status == types.StatusStarted) {
				finish = verifiedFinishIn(h, st.EscrowID, inferenceID, rec, confirm, pool)
			}
		}
	}
	var selected []*types.DevshardTx
	if confirm != nil {
		selected = append(selected, confirm)
	}
	if finish != nil {
		selected = append(selected, finish)
	}
	return selected, nil
}

func VerifiedRecoveryTxsFor(ev EvidenceVerifier, st types.EscrowState, inferenceID uint64, rec *types.InferenceRecord, pool []*types.DevshardTx) []*types.DevshardTx {
	if rec == nil {
		return nil
	}
	var out []*types.DevshardTx
	var confirm *types.DevshardTx
	if rec.Status == types.StatusPending {
		if confirm = verifiedConfirm(ev, inferenceID, rec, nil, pool); confirm == nil {
			return nil
		}
		out = append(out, confirm)
	}
	if rec.Status == types.StatusPending || rec.Status == types.StatusStarted {
		if finish := verifiedFinish(ev, st.EscrowID, inferenceID, rec, confirm, pool); finish != nil {
			out = append(out, finish)
		}
	}
	return out
}

// See docs/host-timeout-verification.md, "Refused".
func VerifyRefusedTimeout(
	ctx context.Context,
	st types.EscrowState,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	localMempool []*types.DevshardTx,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
) (bool, error) {
	return verifyRefusedTimeout(ctx, st, inferenceID, rec, payload, localMempool, nil, executorClient, ingest, ev)
}

type refusedChallenge int

const (
	refusedUnreachable refusedChallenge = iota
	refusedReceipt
	refusedNoReceipt
)

func verifyRefusedTimeout(
	ctx context.Context,
	st types.EscrowState,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	localMempool []*types.DevshardTx,
	diffs []types.Diff,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
) (accept bool, err error) {
	if rec == nil {
		return false, fmt.Errorf("inference %d not found", inferenceID)
	}
	if rec.Status != types.StatusPending {
		forgetAnswer(ev, inferenceID, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
		return false, fmt.Errorf("inference %d: expected pending, got %d", inferenceID, rec.Status)
	}

	var release func(bool)
	ctx, release, err = beginAnswer(ctx, ev, inferenceID, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	if release != nil {
		defer func() { finishAnswer(release, accept, err) }()
	}
	if err != nil {
		return false, err
	}

	ready, err := awaitVerifierDue(ctx, ev, inferenceID, rec, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	if err != nil {
		return false, err
	}
	if !ready {
		return false, nil
	}

	if confirm := verifiedConfirmIn(ev, inferenceID, rec, nil, localMempool); confirm != nil {
		return false, nil
	}

	if payload == nil {
		return false, nil
	}

	if err := VerifyPayloadForSession(payload, rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens, st.StateRootAndProtocolVersion); err != nil {
		return false, nil
	}
	if payload.StartedAt != rec.StartedAt {
		return false, nil
	}

	if refusalProofClosed(ev, inferenceID) {
		return true, nil
	}
	if executorClient == nil {
		if release != nil {
			release(false)
			release = nil
		}
		return true, nil
	}
	outcome, callErr := challengeRefused(ctx, st.EscrowID, inferenceID, rec, payload, diffs, executorClient, ingest, ev)
	return finishRefusedChallenge(outcome, callErr)
}

func finishRefusedChallenge(outcome refusedChallenge, callErr error) (bool, error) {
	if callErr != nil {
		return true, nil
	}
	return outcome != refusedReceipt, nil
}

func challengeRefused(
	ctx context.Context,
	escrowID string,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	diffs []types.Diff,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
) (refusedChallenge, error) {
	callCtx, cancel := receiptContext(ctx, RefusalQueryTimeout)
	defer cancel()
	return judgeRefusedChallenge(escrowID, inferenceID, rec, ingest, ev, func() ([]byte, []*types.DevshardTx, error) {
		return executorClient.ChallengeReceipt(callCtx, inferenceID, payload, diffs)
	})
}

func judgeRefusedChallenge(
	escrowID string,
	inferenceID uint64,
	rec *types.InferenceRecord,
	ingest TxSink,
	ev EvidenceVerifier,
	call func() ([]byte, []*types.DevshardTx, error),
) (refusedChallenge, error) {
	receipt, mempool, err := call()
	if err != nil {
		return refusedUnreachable, err
	}
	if len(receipt) == 0 {
		return refusedNoReceipt, nil
	}
	confirmTx := verifiedConfirmIn(ev, inferenceID, rec, receipt, mempool)
	if confirmTx == nil {
		return refusedNoReceipt, nil
	}
	if ingest != nil {
		ingest.AddTx(confirmTx)
		if finishTx := verifiedFinish(ev, escrowID, inferenceID, rec, confirmTx, mempool); finishTx != nil {
			ingest.AddTx(finishTx)
		}
	}
	return refusedReceipt, nil
}

// See docs/host-timeout-verification.md, "Execution".
func VerifyExecutionTimeout(
	ctx context.Context,
	st types.EscrowState,
	inferenceID uint64,
	rec *types.InferenceRecord,
	localMempool []*types.DevshardTx,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
) (accept bool, err error) {
	if rec == nil {
		return false, fmt.Errorf("inference %d not found", inferenceID)
	}
	if rec.Status != types.StatusStarted {
		forgetAnswer(ev, inferenceID, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
		return false, fmt.Errorf("inference %d: expected started, got %d", inferenceID, rec.Status)
	}

	var release func(bool)
	ctx, release, err = beginAnswer(ctx, ev, inferenceID, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	if release != nil {
		defer func() { finishAnswer(release, accept, err) }()
	}
	if err != nil {
		return false, err
	}

	ready, err := awaitVerifierDue(ctx, ev, inferenceID, rec, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	if err != nil {
		return false, err
	}
	if !ready {
		return false, nil
	}

	finish := verifiedFinishIn(ev, st.EscrowID, inferenceID, rec, nil, localMempool)
	if finish != nil {
		return false, nil
	}

	if executorClient != nil {
		_, executorMempool, err := executorClient.ChallengeReceipt(ctx, inferenceID, nil, nil)
		if errors.Is(err, types.ErrDecodeLimit) || errors.Is(err, ErrPeerReleased) {
			return false, err
		}
		if err == nil {
			finishTx := verifiedFinishIn(ev, st.EscrowID, inferenceID, rec, nil, executorMempool)
			if finishTx != nil {
				if ingest != nil {
					ingest.AddTx(finishTx)
				}
				return false, nil
			}
		}
	}

	return true, nil
}

const (
	ErrorTimeoutRejectNoFinishTx   = "no_finish_tx"
	ErrorTimeoutRejectNoPayload    = "no_payload"
	ErrorTimeoutRejectSig          = "sig"
	ErrorTimeoutRejectHashMismatch = "hash_mismatch"
	ErrorTimeoutRejectNotErrorBody = "not_error_body"
)

// See docs/host-timeout-verification.md, "Error miss".
func VerifyErrorMiss(
	st types.EscrowState,
	inferenceID uint64,
	finishTx []byte,
	responsePayload []byte,
	localMempool []*types.DevshardTx,
	finishVerifier FinishProposerVerifier,
) (bool, []byte, string, error) {
	rec, ok := st.Inferences[inferenceID]
	if !ok || rec == nil {
		return false, nil, ErrorTimeoutRejectNoFinishTx, nil
	}
	if rec.Status != types.StatusStarted && rec.Status != types.StatusFinished {
		return false, nil, ErrorTimeoutRejectNoFinishTx, nil
	}

	msg := resolveFinishMessage(finishTx, localMempool, inferenceID)
	if msg == nil {
		return false, nil, ErrorTimeoutRejectNoFinishTx, nil
	}
	if msg.InferenceId != inferenceID {
		return false, nil, ErrorTimeoutRejectNoFinishTx, nil
	}
	if msg.EscrowId != st.EscrowID {
		return false, nil, ErrorTimeoutRejectNoFinishTx, nil
	}
	if msg.ExecutorSlot != rec.ExecutorSlot {
		return false, nil, ErrorTimeoutRejectNoFinishTx, nil
	}
	if rec.Status == types.StatusFinished && !bytes.Equal(msg.ResponseHash, rec.ResponseHash) {
		return false, nil, ErrorTimeoutRejectHashMismatch, nil
	}

	if finishVerifier == nil {
		return false, nil, ErrorTimeoutRejectSig, nil
	}
	if err := finishVerifier.VerifyFinishProposerSig(msg); err != nil {
		return false, nil, ErrorTimeoutRejectSig, nil
	}

	if len(responsePayload) == 0 {
		return false, nil, ErrorTimeoutRejectNoPayload, nil
	}
	sum := sha256.Sum256(responsePayload)
	if !bytes.Equal(sum[:], msg.ResponseHash) && !bytes.Equal(sum[:], msg.ServedHash) {
		return false, nil, ErrorTimeoutRejectHashMismatch, nil
	}

	if _, ok := completionapi.IsTerminalErrorResponse(responsePayload); !ok {
		return false, nil, ErrorTimeoutRejectNotErrorBody, nil
	}
	return true, append([]byte(nil), msg.ResponseHash...), "", nil
}

func resolveFinishMessage(finishTx []byte, localMempool []*types.DevshardTx, inferenceID uint64) *types.MsgFinishInference {
	if msg := finishFromMempool(localMempool, inferenceID); msg != nil {
		return msg
	}
	if len(finishTx) == 0 {
		return nil
	}
	return decodeFinishTx(finishTx)
}

func decodeFinishTx(finishTx []byte) *types.MsgFinishInference {
	if err := types.CheckDevshardTx(finishTx); err != nil {
		return nil
	}
	tx := &types.DevshardTx{}
	if err := types.UnmarshalHostTx(finishTx, tx); err != nil {
		return nil
	}
	return tx.GetFinishInference()
}

func finishFromMempool(mempool []*types.DevshardTx, inferenceID uint64) *types.MsgFinishInference {
	for _, tx := range mempool {
		if tx == nil {
			continue
		}
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == inferenceID {
			return fi
		}
	}
	return nil
}

package state

import (
	"errors"

	"devshard/signing"
	"devshard/types"
)

// PreviewOption affects only local proposal selection, never validation of signed diffs.
type PreviewOption func(*previewDeferrals)

// WithUnavailableWarmKeyLogs keeps a recovered but unbound signer pending while its log is unavailable.
func WithUnavailableWarmKeyLogs(slots map[uint32]error) PreviewOption {
	return func(d *previewDeferrals) { d.unavailable = slots }
}

type previewDeferrals struct {
	unavailable map[uint32]error
	txs         []*types.DevshardTx
	reason      error
	evidence    map[uint64]bool
}

func (d *previewDeferrals) dropOrDefer(nonce uint64, tx *types.DevshardTx, err error) bool {
	var mismatch *signing.SignerMismatch
	if len(d.unavailable) != 0 && errors.As(err, &mismatch) && d.unavailable[mismatch.SlotID] != nil {
		err = d.unavailable[mismatch.SlotID]
	} else if !errors.Is(err, types.ErrHeaderPending) {
		logDroppedTx(nonce, tx, err)
		return false
	}
	d.reason = err
	d.txs = append(d.txs, tx)
	if confirm, finish := tx.GetConfirmStart(), tx.GetFinishInference(); confirm != nil || finish != nil {
		if d.evidence == nil {
			d.evidence = make(map[uint64]bool)
		}
		if confirm != nil {
			d.evidence[confirm.InferenceId] = true
		} else {
			d.evidence[finish.InferenceId] = true
		}
	}
	return true
}

// Compose orders confirmations before results and both before timeout and error-miss votes.
func (d *previewDeferrals) holdDependent(tx *types.DevshardTx) bool {
	if len(d.evidence) == 0 {
		return false
	}
	finish, timeout, miss := tx.GetFinishInference(), tx.GetTimeoutInference(), tx.GetErrorMiss()
	if (finish != nil && d.evidence[finish.InferenceId]) ||
		(timeout != nil && d.evidence[timeout.InferenceId]) ||
		(miss != nil && d.evidence[miss.InferenceId]) {
		d.txs = append(d.txs, tx)
		return true
	}
	return false
}

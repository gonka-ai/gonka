package heightsync

import (
	"encoding/hex"
	"strings"

	"devshard/types"
)

// See devshard/docs/height-sync-implementation.md#stamp-presence-is-the-block-hash.
func StampPresent(observedBlockHash []byte) bool {
	return len(observedBlockHash) > 0
}

func SectionObserved(sec *HeightSyncSection) (height uint64, hash []byte, ok bool) {
	if sec == nil || sec.MainnetHeight <= 0 {
		return 0, nil, false
	}
	hash, err := hex.DecodeString(strings.TrimSpace(sec.MainnetBlockHashHex))
	if err != nil || !StampPresent(hash) {
		return 0, nil, false
	}
	return uint64(sec.MainnetHeight), hash, true
}

func FinishObserved(envelopeH uint64, envelopeHash []byte, tipH uint64, tipHash []byte) (uint64, []byte) {
	if envelopeH > 0 && StampPresent(envelopeHash) {
		return envelopeH, append([]byte(nil), envelopeHash...)
	}
	return tipH, tipHash
}

func RefStamp(tx *types.DevshardTx) (uint64, []byte, bool) {
	if tx == nil {
		return 0, nil, false
	}
	type stamped interface {
		GetObservedHeight() uint64
		GetObservedBlockHash() []byte
	}
	var msg stamped
	switch {
	case tx.GetStartInference() != nil:
		msg = tx.GetStartInference()
	case tx.GetConfirmStart() != nil:
		msg = tx.GetConfirmStart()
	case tx.GetFinishInference() != nil:
		msg = tx.GetFinishInference()
	case tx.GetHeartbeat() != nil:
		msg = tx.GetHeartbeat()
	case tx.GetHeightAck() != nil:
		msg = tx.GetHeightAck()
	default:
		return 0, nil, false
	}
	if !StampPresent(msg.GetObservedBlockHash()) {
		return 0, nil, false
	}
	return msg.GetObservedHeight(), msg.GetObservedBlockHash(), true
}

func ExecutorStamp(tx *types.DevshardTx) (inferenceID, height uint64, ok bool) {
	if tx == nil {
		return 0, 0, false
	}
	var id uint64
	var msg any
	switch {
	case tx.GetConfirmStart() != nil:
		id, msg = tx.GetConfirmStart().InferenceId, tx.GetConfirmStart()
	case tx.GetFinishInference() != nil:
		id, msg = tx.GetFinishInference().InferenceId, tx.GetFinishInference()
	default:
		return 0, 0, false
	}
	h, stamped := inferenceStamp(msg)
	if !stamped {
		return 0, 0, false
	}
	return id, h, true
}

// See devshard/docs/height-sync-implementation.md#a-stamp-is-judged-at-the-nonce-that-produced-it.
func RefProducingNonce(diffNonce uint64, tx *types.DevshardTx) (uint64, bool) {
	if tx == nil {
		return 0, false
	}
	if tx.GetStartInference() != nil || tx.GetHeartbeat() != nil {
		return diffNonce, true
	}
	if c := tx.GetConfirmStart(); c != nil {
		return c.InferenceId, true
	}
	if f := tx.GetFinishInference(); f != nil {
		return f.InferenceId, true
	}
	if a := tx.GetHeightAck(); a != nil {
		return a.RefNonce + 1, true
	}
	return 0, false
}

func TxStamp(tx *types.DevshardTx) (uint64, bool) {
	h, _, ok := RefStamp(tx)
	return h, ok
}

// See devshard/docs/height-sync-implementation.md#host-stamps-raise-the-floor-sequencer-stamps-never-do.
func SequencerComposed(tx *types.DevshardTx) bool {
	if tx == nil {
		return false
	}
	return tx.GetStartInference() != nil || tx.GetHeartbeat() != nil
}

func HostSignedStamp(tx *types.DevshardTx) (uint64, bool) {
	if tx == nil {
		return 0, false
	}
	if tx.GetHeightAck() == nil && tx.GetConfirmStart() == nil && tx.GetFinishInference() == nil {
		return 0, false
	}
	return TxStamp(tx)
}

func LogResidentHeight(txs []*types.DevshardTx, lastCompleted uint64) uint64 {
	var h uint64
	for _, tx := range txs {
		if s, ok := HostSignedStamp(tx); ok && s > h {
			h = s
		}
	}
	if h == 0 {
		return lastCompleted
	}
	return h
}

package transport

import (
	"encoding/json"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"

	"devshard/logging"
	"devshard/types"
)

var ErrMempoolCountLimit = txListLimit()

// maxSSEMempoolEntries bounds retained transactions across chunks. At
// types.MaxHostTxBytes per transaction, 4096 entries carry at most 8 MiB of
// protobuf payload, including when many small entries fit the SSE byte limit.
const maxSSEMempoolEntries = 4096

type sseMempoolRetention struct {
	escrowID    string
	inferenceID uint64
	replaceFrom int
}

func (m *sseMempoolRetention) isCurrentFinish(tx *types.DevshardTx) bool {
	finish := tx.GetFinishInference()
	return m.inferenceID != 0 && finish != nil && finish.InferenceId == m.inferenceID &&
		finish.EscrowId == m.escrowID && len(finish.ProposerSig) != 0
}

func (m *sseMempoolRetention) append(txs, chunk []*types.DevshardTx) []*types.DevshardTx {
	count := min(len(chunk), maxSSEMempoolEntries-len(txs))
	txs = append(txs, chunk[:count]...)

	// Older hosts can still send the full pool in arbitrary order. Keep
	// reading their chunks and retain the current Finish if it arrives late.
	for _, tx := range chunk[count:] {
		if !m.isCurrentFinish(tx) {
			continue
		}
		for m.replaceFrom >= 0 && m.isCurrentFinish(txs[m.replaceFrom]) {
			m.replaceFrom--
		}
		if m.replaceFrom < 0 {
			break
		}
		txs[m.replaceFrom] = tx
		m.replaceFrom--
	}
	return txs
}

func decodeHostMempool(data [][]byte) []*types.DevshardTx {
	if len(data) == 0 || len(data) > types.MaxTxListSize {
		return nil
	}
	var txs []*types.DevshardTx
	for _, raw := range data {
		if !validHostMempoolTxWire(raw) {
			continue
		}
		tx := new(types.DevshardTx)
		if types.UnmarshalHostTx(raw, tx) == nil {
			txs = append(txs, tx)
		}
	}
	return txs
}

func validHostMempoolTxWire(raw []byte) bool {
	if len(raw) > types.MaxHostTxBytes {
		return false
	}
	field, wireType, n := protowire.ConsumeTag(raw)
	if n < 0 || wireType != protowire.BytesType {
		return false
	}
	switch field {
	case 2, 3, 5, 6, 11:
		_, size := protowire.ConsumeBytes(raw[n:])
		return size == len(raw)-n
	default:
		return false
	}
}

func decodeOptionalHostMempoolJSON(data []byte, mempool json.RawMessage, response any) [][]byte {
	if len(mempool) == 0 {
		return nil
	}
	if err := checkJSONTxList(data, "mempool"); err != nil {
		if errors.Is(err, types.ErrDecodeLimit) {
			warnDroppedHostMempool("json", response)
		}
		return nil
	}
	var txs [][]byte
	if err := json.Unmarshal(mempool, &txs); err != nil {
		return nil
	}
	return txs
}

func warnDroppedHostMempool(encoding string, response any) {
	logging.Warn("dropped optional host mempool", "subsystem", "transport",
		"encoding", encoding, "response_type", fmt.Sprintf("%T", response), "limit", types.MaxTxListSize,
		"error", ErrMempoolCountLimit)
}

func (r *InferenceResponse) UnmarshalJSON(data []byte) error {
	type response InferenceResponse
	wire := struct {
		*response
		Mempool json.RawMessage `json:"mempool"`
	}{response: (*response)(r)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Mempool = decodeOptionalHostMempoolJSON(data, wire.Mempool, r)
	return nil
}

func (r *VerifyTimeoutResponse) UnmarshalJSON(data []byte) error {
	type response VerifyTimeoutResponse
	wire := struct {
		*response
		Mempool json.RawMessage `json:"mempool"`
	}{response: (*response)(r)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Mempool = decodeOptionalHostMempoolJSON(data, wire.Mempool, r)
	return nil
}

func (r *VerifyErrorMissResponse) UnmarshalJSON(data []byte) error {
	type response VerifyErrorMissResponse
	wire := struct {
		*response
		Mempool json.RawMessage `json:"mempool"`
	}{response: (*response)(r)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Mempool = decodeOptionalHostMempoolJSON(data, wire.Mempool, r)
	return nil
}

func (r *ChallengeReceiptResponse) UnmarshalJSON(data []byte) error {
	type response ChallengeReceiptResponse
	wire := struct {
		*response
		Mempool json.RawMessage `json:"mempool"`
	}{response: (*response)(r)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Mempool = decodeOptionalHostMempoolJSON(data, wire.Mempool, r)
	return nil
}

func stripHostMempoolField(data []byte, field protowire.Number) ([]byte, error) {
	var other []byte
	for len(data) > 0 {
		num, wireType, size := protowire.ConsumeField(data)
		if size < 0 {
			return nil, fmt.Errorf("decode RPC response: %w", protowire.ParseError(size))
		}
		if num != field || wireType != protowire.BytesType {
			other = append(other, data[:size]...)
		}
		data = data[size:]
	}
	return other, nil
}

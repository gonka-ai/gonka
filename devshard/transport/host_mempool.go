package transport

import (
	"encoding/json"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"devshard/logging"
	"devshard/types"
)

const maxHostMempoolTxs = 1 << 16

var ErrMempoolCountLimit = fmt.Errorf("mempool exceeds %d transactions", maxHostMempoolTxs)

func decodeHostMempool(data [][]byte) []*types.DevshardTx {
	if len(data) == 0 || len(data) > maxHostMempoolTxs {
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

func decodeHostMempoolJSON(data json.RawMessage) ([][]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if hostMempoolCountExceedsLimit(data) {
		return nil, ErrMempoolCountLimit
	}
	var mempool [][]byte
	err := json.Unmarshal(data, &mempool)
	if err != nil {
		return nil, err
	}
	return mempool, nil
}

func decodeOptionalHostMempoolJSON(data json.RawMessage, response any) [][]byte {
	mempool, err := decodeHostMempoolJSON(data)
	if errors.Is(err, ErrMempoolCountLimit) {
		warnDroppedHostMempool("json", response)
	}
	return mempool
}

func warnDroppedHostMempool(encoding string, response any) {
	logging.Warn("dropped optional host mempool", "subsystem", "transport",
		"encoding", encoding, "response_type", fmt.Sprintf("%T", response), "limit", maxHostMempoolTxs,
		"error", ErrMempoolCountLimit)
}

func hostMempoolCountExceedsLimit(data []byte) bool {
	depth, count := 0, 0
	inString, escaped, expectItem := false, false, false
	for _, c := range data {
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		}
		if depth == 0 && c != '[' {
			return false
		}
		if depth == 1 {
			switch {
			case c == ',':
				expectItem = true
			case expectItem && c != ']':
				count++
				if count > maxHostMempoolTxs {
					return true
				}
				expectItem = false
			}
		}
		switch c {
		case '"':
			inString = true
		case '[', '{':
			depth++
			if depth == 1 {
				expectItem = true
			}
		case ']', '}':
			depth--
		}
	}
	return false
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
	r.Mempool = decodeOptionalHostMempoolJSON(wire.Mempool, r)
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
	r.Mempool = decodeOptionalHostMempoolJSON(wire.Mempool, r)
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
	r.Mempool = decodeOptionalHostMempoolJSON(wire.Mempool, r)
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
	r.Mempool = decodeOptionalHostMempoolJSON(wire.Mempool, r)
	return nil
}

func decodeQueriedMempool(data [][]byte) ([]*types.DevshardTx, error) {
	fields := (&types.DevshardTx{}).ProtoReflect().Descriptor().Fields()
	messageBudget := 2 * maxHostMempoolTxs
	for i, raw := range data {
		if err := chargeMempoolMessages(raw, fields, &messageBudget); err != nil {
			return nil, fmt.Errorf("mempool transaction %d: %w", i, err)
		}
	}
	return DevshardTxsFromBytes(data)
}

func chargeMempoolMessages(raw []byte, fields protoreflect.FieldDescriptors, budget *int) error {
	for len(raw) != 0 {
		number, wireType, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return protowire.ParseError(n)
		}
		raw = raw[n:]
		field := fields.ByNumber(number)
		if wireType == protowire.BytesType && field != nil && field.Message() != nil {
			payload, size := protowire.ConsumeBytes(raw)
			if size < 0 {
				return protowire.ParseError(size)
			}
			if *budget == 0 {
				return fmt.Errorf("mempool exceeds protobuf message limit")
			}
			*budget -= 1
			if err := chargeMempoolMessages(payload, field.Message().Fields(), budget); err != nil {
				return err
			}
			raw = raw[size:]
			continue
		}
		size := protowire.ConsumeFieldValue(number, wireType, raw)
		if size < 0 {
			return protowire.ParseError(size)
		}
		raw = raw[size:]
	}
	return nil
}

func checkHostMempoolResponseWire(data []byte, field protowire.Number) error {
	count := 0
	for rest := data; len(rest) > 0; {
		num, wireType, size := protowire.ConsumeField(rest)
		if size < 0 {
			return fmt.Errorf("decode RPC response: %w", protowire.ParseError(size))
		}
		if num == field && wireType == protowire.BytesType {
			count++
			if count > maxHostMempoolTxs {
				return ErrMempoolCountLimit
			}
		}
		rest = rest[size:]
	}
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

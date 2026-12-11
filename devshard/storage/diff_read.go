package storage

import (
	"encoding/json"
	"fmt"

	"devshard/types"
)

// diffScanner is the row cursor shared by database/sql and pgx.
type diffScanner interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

func readDiffWires(rows diffScanner) ([]types.DiffWire, error) {
	var out []types.DiffWire
	for rows.Next() {
		var wire types.DiffWire
		if err := rows.Scan(&wire.Nonce, &wire.Txs, &wire.UserSig, &wire.PostStateRoot); err != nil {
			return nil, err
		}
		if err := types.CheckDiffContentFraming(wire.Txs); err != nil {
			return nil, fmt.Errorf("corrupt diff row at nonce %d: %w", wire.Nonce, err)
		}
		out = append(out, wire)
	}
	return out, rows.Err()
}

// readDiffRecords scans one stored diff per row. The query must not join
// signatures: that repeats txs_proto once per signature.
func readDiffRecords(rows diffScanner) ([]types.DiffRecord, error) {
	var recs []types.DiffRecord
	for rows.Next() {
		var nonce uint64
		var txsProto, userSig, postStateRoot, stateHash []byte
		var warmJSON, headerJSON *string
		var createdAt int64
		if err := rows.Scan(&nonce, &txsProto, &userSig, &postStateRoot, &stateHash, &warmJSON, &createdAt, &headerJSON); err != nil {
			return nil, err
		}
		rec, err := diffRecordFromStored(nonce, txsProto, userSig, postStateRoot, stateHash, warmJSON, createdAt, headerJSON)
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	return recs, rows.Err()
}

func diffRecordFromStored(nonce uint64, txsProto, userSig, postStateRoot, stateHash []byte, warmJSON *string, createdAt int64, headerJSON *string) (types.DiffRecord, error) {
	txs, err := unmarshalTxs(txsProto)
	if err != nil {
		return types.DiffRecord{}, fmt.Errorf("corrupt diff row at nonce %d: %w", nonce, err)
	}
	rec := types.DiffRecord{
		Diff: types.Diff{
			Nonce:         nonce,
			Txs:           txs,
			UserSig:       userSig,
			PostStateRoot: postStateRoot,
		},
		StateHash: stateHash,
		CreatedAt: createdAt,
	}
	rows, known, err := decodeHeaderTimes(headerJSON)
	if err != nil {
		return types.DiffRecord{}, err
	}
	rec.HeaderTimes = rows
	rec.HeaderTimesKnown = known
	if warmJSON != nil {
		wk := make(map[uint32]string)
		if err := json.Unmarshal([]byte(*warmJSON), &wk); err != nil {
			return types.DiffRecord{}, fmt.Errorf("unmarshal warm keys: %w", err)
		}
		rec.WarmKeyDelta = wk
	}
	return rec, nil
}

// decodeHeaderTimes reads legacy header_times_json from old journals.
// New persists leave the column NULL; apply ignores any decoded rows.
func decodeHeaderTimes(raw *string) ([]types.HeaderTimeRow, bool, error) {
	if raw == nil || *raw == "" {
		return nil, false, nil
	}
	var rows []types.HeaderTimeRow
	if err := json.Unmarshal([]byte(*raw), &rows); err != nil {
		return nil, false, fmt.Errorf("unmarshal header times: %w", err)
	}
	if rows == nil {
		rows = []types.HeaderTimeRow{}
	}
	return rows, true, nil
}

// attachDiffSignatureRows adds signature rows onto recs. rows must be ordered
// by nonce. A signature whose nonce has no diff is ignored, matching a join
// that starts from diffs.
func attachDiffSignatureRows(rows diffScanner, recs []types.DiffRecord) error {
	idx := 0
	for rows.Next() {
		var nonce uint64
		var slotID uint32
		var sig []byte
		if err := rows.Scan(&nonce, &slotID, &sig); err != nil {
			return err
		}
		for idx < len(recs) && recs[idx].Nonce < nonce {
			idx++
		}
		if idx >= len(recs) || recs[idx].Nonce != nonce {
			continue
		}
		if recs[idx].Signatures == nil {
			recs[idx].Signatures = make(map[uint32][]byte)
		}
		recs[idx].Signatures[slotID] = sig
	}
	return rows.Err()
}

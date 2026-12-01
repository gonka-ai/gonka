package types

import (
	"bytes"
	"fmt"

	"google.golang.org/protobuf/proto"
)

// DiffWire is one diff with its transactions still encoded. Txs is a
// DiffContent encoding: the stored txs_proto has no nonce field, the wire
// form has one. DecodeDiffWire ignores the nonce inside Txs and uses Nonce.
type DiffWire struct {
	Nonce         uint64
	Txs           []byte
	UserSig       []byte
	PostStateRoot []byte
}

// DecodeDiffWire unmarshals Txs and returns the diff identified by w.Nonce.
// proto.Unmarshal copies the transaction bytes. The returned signature and
// root are copies too, so the caller can drop w.
func DecodeDiffWire(w DiffWire) (Diff, error) {
	txs, err := DecodeDiffTransactions(w.Txs)
	if err != nil {
		return Diff{}, fmt.Errorf("decode diff nonce %d: %w", w.Nonce, err)
	}
	return Diff{
		Nonce:         w.Nonce,
		Txs:           txs,
		UserSig:       bytes.Clone(w.UserSig),
		PostStateRoot: bytes.Clone(w.PostStateRoot),
	}, nil
}

func DecodeDiffTransactions(data []byte) ([]*DevshardTx, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if err := CheckDiffContentFraming(data); err != nil {
		return nil, fmt.Errorf("preflight diff content: %w", err)
	}
	var content DiffContent
	if err := proto.Unmarshal(data, &content); err != nil {
		return nil, fmt.Errorf("unmarshal diff content: %w", err)
	}
	return content.Txs, nil
}

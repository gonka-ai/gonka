package types

import (
	"bytes"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// See README.md, "Peer message decode limits".
const MaxDecodedTxs = 1 << 16

const MaxDecodedTxEntries = 1 << 20

var ErrDecodeLimit = errors.New("decode limit")

type DecodeLimits struct {
	Txs     int
	Entries int
}

var PageDecodeLimits = DecodeLimits{Txs: MaxDecodedTxs, Entries: MaxDecodedTxEntries}

func (l DecodeLimits) Scaled(diffs, pageDiffs int) DecodeLimits {
	scale := func(n int) int { return (n*diffs + pageDiffs - 1) / pageDiffs }
	return DecodeLimits{Txs: scale(l.Txs), Entries: scale(l.Entries)}
}

type DiffWire struct {
	Nonce         uint64
	Txs           []byte
	UserSig       []byte
	PostStateRoot []byte
}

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

type TxCount struct {
	Txs     int
	Entries int
	Limits  DecodeLimits
}

func (c *TxCount) limits() DecodeLimits {
	if c.Limits == (DecodeLimits{}) {
		return PageDecodeLimits
	}
	return c.Limits
}

var txEntryFields = map[protowire.Number]protowire.Number{
	4:  3,
	14: 2,
	10: 6,
}

func (c *TxCount) AddDiffContent(b []byte) error {
	return eachField(b, func(num protowire.Number, v []byte) error {
		if num != 2 {
			return nil
		}
		return c.AddTx(v)
	})
}

func (c *TxCount) AddTx(b []byte) error {
	lim := c.limits()
	if c.Txs++; c.Txs > lim.Txs {
		return fmt.Errorf("%w: more than %d txs", ErrDecodeLimit, lim.Txs)
	}
	perList := map[protowire.Number]int{}
	return eachField(b, func(num protowire.Number, v []byte) error {
		inner, ok := txEntryFields[num]
		if !ok {
			return nil
		}
		return eachField(v, func(n protowire.Number, _ []byte) error {
			if n != inner {
				return nil
			}
			if perList[num]++; perList[num] > MaxGroupSize {
				return fmt.Errorf("%w: more than %d entries in one vote or sync_vector list", ErrDecodeLimit, MaxGroupSize)
			}
			if c.Entries++; c.Entries > lim.Entries {
				return fmt.Errorf("%w: more than %d vote or sync_vector entries in txs", ErrDecodeLimit, lim.Entries)
			}
			return nil
		})
	})
}

func eachField(b []byte, fn func(num protowire.Number, v []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("unmarshal diff content: %w", protowire.ParseError(n))
		}
		b = b[n:]
		var v []byte
		if typ == protowire.BytesType {
			v, n = protowire.ConsumeBytes(b)
		} else {
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 {
			return fmt.Errorf("unmarshal diff content: %w", protowire.ParseError(n))
		}
		b = b[n:]
		if err := fn(num, v); err != nil {
			return err
		}
	}
	return nil
}

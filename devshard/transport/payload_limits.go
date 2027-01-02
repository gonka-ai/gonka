package transport

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"slices"

	json "github.com/goccy/go-json"
	"google.golang.org/protobuf/encoding/protowire"

	"devshard/host"
	"devshard/transport/rpcpb"
	"devshard/types"
)

const MaxDecodedDiffs = host.ChallengePageMaxNonces

const CatchUpMaxDiffs = host.CatchUpChunkSize + 1

type DiffLimits struct {
	Diffs int
	types.DecodeLimits
}

// See devshard/docs/transport-streams.md, "Size caps".
var (
	PageLimits    = DiffLimits{Diffs: MaxDecodedDiffs, DecodeLimits: types.PageDecodeLimits}
	CatchUpLimits = DiffLimits{
		Diffs: CatchUpMaxDiffs,
		DecodeLimits: types.DecodeLimits{
			Txs:     types.MaxDecodedTxs,
			Entries: types.PageDecodeLimits.Scaled(CatchUpMaxDiffs, MaxDecodedDiffs).Entries,
		},
	}
)

func (l DiffLimits) tooManyDiffs() error {
	return fmt.Errorf("%w: more than %d diffs", types.ErrDecodeLimit, l.Diffs)
}

func countDiffsJSON(djs []DiffJSON, lim DiffLimits, txs ...[]byte) error {
	if len(djs) > lim.Diffs {
		return lim.tooManyDiffs()
	}
	count := types.TxCount{Limits: lim.DecodeLimits}
	for _, tx := range txs {
		if err := limitOnly(count.AddTx(tx)); err != nil {
			return err
		}
	}
	for i, dj := range djs {
		err := count.AddDiffContent(dj.Txs)
		if errors.Is(err, types.ErrDecodeLimit) {
			return fmt.Errorf("%w across diffs", err)
		}
		if err != nil {
			return fmt.Errorf("decode diff %d: %w", i, err)
		}
	}
	return nil
}

func CheckDiffsJSON(djs []DiffJSON, lim DiffLimits) error {
	if err := limitOnly(countDiffsJSON(djs, lim)); err != nil {
		return fmt.Errorf("diffs: %w", err)
	}
	return nil
}

type jsonItemsCount struct {
	max  int
	what string
}

func (c *jsonItemsCount) UnmarshalJSON(data []byte) error {
	if n := countTopLevelJSONItems(data); n > c.max {
		return fmt.Errorf("%w: more than %d %s", types.ErrDecodeLimit, c.max, c.what)
	}
	return nil
}

func probeJSONBody(body []byte, newProbe func() any) error {
	if err := limitOnly(json.Unmarshal(body, newProbe())); err != nil {
		return err
	}
	return limitOnly(stdjson.Unmarshal(body, newProbe()))
}

func CheckDiffsJSONBody(body []byte, lim DiffLimits) error {
	err := probeJSONBody(body, func() any {
		return &struct {
			Diffs jsonItemsCount `json:"diffs"`
		}{Diffs: jsonItemsCount{max: lim.Diffs, what: "diffs"}}
	})
	if err != nil {
		return fmt.Errorf("diffs: %w", err)
	}
	return nil
}

func CheckTxsJSONBody(body []byte) error {
	err := probeJSONBody(body, func() any {
		return &struct {
			Txs jsonItemsCount `json:"txs"`
		}{Txs: jsonItemsCount{max: types.MaxDecodedTxs, what: "txs"}}
	})
	if err != nil {
		return fmt.Errorf("txs: %w", err)
	}
	return nil
}

var diffTxsField = (&rpcpb.Diff{}).ProtoReflect().Descriptor().Fields().ByName("txs").Number()

// See devshard/docs/transport-streams.md, "Decoding within budget".
func CheckDiffsPayload(b []byte, lim DiffLimits, diffsField protowire.Number, txFields ...protowire.Number) error {
	diffs := 0
	count := types.TxCount{Limits: lim.DecodeLimits}
	err := walkFields(b, func(num protowire.Number, v []byte) error {
		if slices.Contains(txFields, num) {
			return limitOnly(count.AddTx(v))
		}
		if num != diffsField {
			return nil
		}
		if diffs++; diffs > lim.Diffs {
			return lim.tooManyDiffs()
		}
		return walkFields(v, func(num protowire.Number, v []byte) error {
			if num != diffTxsField {
				return nil
			}
			return limitOnly(count.AddDiffContent(v))
		})
	})
	if err = limitOnly(err); err != nil {
		return fmt.Errorf("diffs: %w", err)
	}
	return nil
}

func limitOnly(err error) error {
	if errors.Is(err, types.ErrDecodeLimit) {
		return err
	}
	return nil
}

func CheckTxsPayload(b []byte, txsField protowire.Number) error {
	var count types.TxCount
	return limitOnly(walkFields(b, func(num protowire.Number, v []byte) error {
		if num != txsField {
			return nil
		}
		return limitOnly(count.AddTx(v))
	}))
}

func walkFields(b []byte, fn func(protowire.Number, []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if typ == protowire.BytesType {
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			if err := fn(num, v); err != nil {
				return err
			}
			b = b[m:]
			continue
		}
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
	}
	return nil
}

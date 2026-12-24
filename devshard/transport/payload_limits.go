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

// MaxDecodedDiffs bounds the diffs in one peer request: a challenge page
// holds at most host.ChallengePageMaxNonces.
const MaxDecodedDiffs = host.ChallengePageMaxNonces

// CatchUpMaxDiffs bounds owner chat and the verify RPCs: one catch-up chunk
// plus the target diff.
const CatchUpMaxDiffs = host.CatchUpChunkSize + 1

// DiffLimits bound one request that carries diffs.
type DiffLimits struct {
	Diffs int
	types.DecodeLimits
}

var (
	// PageLimits fit a full challenge page (ChallengeReceipt).
	PageLimits = DiffLimits{Diffs: MaxDecodedDiffs, DecodeLimits: types.PageDecodeLimits}
	// CatchUpLimits scale the page entry budget down to CatchUpMaxDiffs. The
	// tx budget stays at page value until the owner caps txs per diff (#2348):
	// it packs every pending tx into one diff, so a busy escrow's honest chunk
	// can average far more than the ~8 txs per diff a scaled budget allows,
	// and its hosts would refuse it. Cost: MaxDecodedTxs empty DevshardTx
	// objects and their pointer slice are ~4.5 MiB on amd64, before body
	// buffers, slice growth and diff objects. Vote-heavy chunks stay held by
	// the scaled entry budget.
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

// countDiffsJSON checks decoded JSON diffs against lim before their txs are
// unmarshalled. Each of txs is one encoded DevshardTx that draws on the same
// budget, like the txFields of CheckDiffsPayload.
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

// CheckDiffsJSON is CheckDiffsPayload for diffs a JSON body already decoded:
// it reports only a limit error and leaves malformed txs to the decoder.
func CheckDiffsJSON(djs []DiffJSON, lim DiffLimits) error {
	if err := limitOnly(countDiffsJSON(djs, lim)); err != nil {
		return fmt.Errorf("diffs: %w", err)
	}
	return nil
}

// jsonItemsCount counts the items of a JSON array without decoding them. A
// body is probed through it before json.Unmarshal allocates one element per
// item: an empty diff record is 3 bytes on the wire, an empty tx 3.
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

// probeJSONBody decodes body into the probe newProbe returns, once with each
// JSON decoder in use. Both resolve escapes and repeated keys; goccy folds
// ASCII case only, encoding/json also folds U+017F to s and U+212A to K. A
// key either decoder maps onto the probed field is therefore counted, and a
// body only one of them parses is still probed by that one. Only a limit
// error is reported: a body that does not parse is left to the real decode.
func probeJSONBody(body []byte, newProbe func() any) error {
	if err := limitOnly(json.Unmarshal(body, newProbe())); err != nil {
		return err
	}
	return limitOnly(stdjson.Unmarshal(body, newProbe()))
}

// CheckDiffsJSONBody refuses a JSON request body whose top-level "diffs"
// array holds more than lim.Diffs records, before the body is decoded. A
// repeated key is counted at each occurrence: the decoder fills the earlier
// array even when a later one replaces it.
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

// CheckTxsJSONBody refuses a JSON request body whose top-level "txs" array
// holds more than types.MaxDecodedTxs items, before the body is decoded.
// DevshardTxsFromBytes counts txs and entries only after json.Unmarshal has
// built the [][]byte.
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

var (
	diffTxsField         = (&rpcpb.Diff{}).ProtoReflect().Descriptor().Fields().ByName("txs").Number()
	usageChallengeFields = (&rpcpb.VerifyUsageChallengeRequest{}).ProtoReflect().Descriptor().Fields()
)

// CheckUsageChallengePayload bounds both repeated fields before unmarshaling.
func CheckUsageChallengePayload(payload []byte) error {
	if err := CheckDiffsPayload(payload, CatchUpLimits, usageChallengeFields.ByName("diffs").Number()); err != nil {
		return err
	}
	failuresField := usageChallengeFields.ByName("rpc_failures").Number()
	failures := 0
	return limitOnly(walkFields(payload, func(num protowire.Number, _ []byte) error {
		if num == failuresField {
			failures++
			if failures > types.MaxGroupSize {
				return fmt.Errorf("%w: more than %d RPC failures", types.ErrDecodeLimit, types.MaxGroupSize)
			}
		}
		return nil
	}))
}

// CheckDiffsPayload counts the Diff messages in field diffsField of an encoded
// request, and the txs and tx entries inside them, against lim before
// proto.Unmarshal allocates them. Txs in txFields draw on the same budget.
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

// limitOnly drops parse errors: a malformed payload or diff is left to the
// decoder, which a bound host does not run on challenge diffs.
func limitOnly(err error) error {
	if errors.Is(err, types.ErrDecodeLimit) {
		return err
	}
	return nil
}

// CheckTxsPayload counts the txs in repeated field txsField and the entries
// inside them.
func CheckTxsPayload(b []byte, txsField protowire.Number) error {
	var count types.TxCount
	return limitOnly(walkFields(b, func(num protowire.Number, v []byte) error {
		if num != txsField {
			return nil
		}
		return limitOnly(count.AddTx(v))
	}))
}

// walkFields calls fn for every length-delimited field of b; other wire
// types are skipped.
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

package transport

import (
	"bytes"
	"crypto/rand"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"devshard/logging"
	"devshard/transport/rpcpb"
	"devshard/types"
)

func txListLimit() error {
	return fmt.Errorf("%w: more than %d transactions in a list", types.ErrDecodeLimit, types.MaxTxListSize)
}

func CheckGossipTxList(data []byte) error {
	return checkProtoTxList(data, 1)
}

func checkProtoTxList(data []byte, field protowire.Number) error {
	count := 0
	for len(data) != 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return protowire.ParseError(n)
		}
		data = data[n:]
		if num == field && typ == protowire.BytesType {
			count++
			if count > types.MaxTxListSize {
				return txListLimit()
			}
		}
		n = protowire.ConsumeFieldValue(num, typ, data)
		if n < 0 {
			return protowire.ParseError(n)
		}
		data = data[n:]
	}
	return nil
}

type txListCodec struct{ boundedCodec }

func (txListCodec) Unmarshal(data []byte, msg any) error {
	m, ok := msg.(proto.Message)
	if !ok {
		return fmt.Errorf("proto codec: unexpected %T", msg)
	}
	var field protowire.Number
	optionalMempool := true
	switch m.(type) {
	case *rpcpb.GetMempoolResponse:
		field = 1
		optionalMempool = false
	case *rpcpb.ChallengeReceiptResponse:
		field = 2
	case *rpcpb.VerifyTimeoutResponse, *rpcpb.VerifyErrorMissResponse:
		field = 4
	}
	if field != 0 {
		err := checkProtoTxList(data, field)
		if errors.Is(err, types.ErrDecodeLimit) {
			if !optionalMempool {
				return ErrMempoolCountLimit
			}
			data, err = stripHostMempoolField(data, field)
			if err == nil {
				warnDroppedHostMempool("rpc", m)
			}
		}
		if err != nil {
			return err
		}
	}
	return (boundedCodec{}).Unmarshal(data, m)
}

type mempoolJSONResponse struct {
	Txs       [][]byte `json:"txs"`
	NextAfter string   `json:"next_after,omitempty"`
}

const HeaderMempoolAfter = "Devshard-Mempool-After"

const HeaderMempoolChunks = "Devshard-Mempool-Chunks"

const (
	mempoolFirstPage             = "start"
	mempoolLastPage              = "end"
	maxMempoolSnapshots          = 8
	maxMempoolSnapshotsTotal     = 128
	maxMempoolSnapshotBytes      = 32 << 20
	mempoolSnapshotEntryOverhead = 64
	maxMempoolEscrowBytes        = 64 << 20
	maxMempoolPagerBytes         = 128 << 20
	mempoolSnapshotTTL           = 15 * time.Second
	mempoolFinalReplay           = time.Second
)

type mempoolListBudget struct {
	jsonBytes  int
	protoBytes int
}

var mempoolPageBudget = mempoolListBudget{
	jsonBytes:  MaxJSONResponseBytes - types.PeerWireFramingReserve,
	protoBytes: DefaultRPCLargeReadMaxBytes - types.PeerWireFramingReserve,
}

var sseTailBudget = mempoolListBudget{jsonBytes: DefaultMaxSSEEventBytes - types.PeerWireFramingReserve}

var ErrMempoolSnapshot = errors.New("mempool snapshot unavailable")

type MempoolPager struct {
	mu        sync.Mutex
	snapshots map[string]mempoolSnapshot
	now       func() time.Time
}

type mempoolSnapshot struct {
	escrow    string
	scope     string
	txs       []*types.DevshardTx
	size      int
	expires   time.Time
	completed bool
}

func (p *MempoolPager) Page(escrow, scope, after string, snapshot func() ([]*types.DevshardTx, error)) ([]*types.DevshardTx, string, error) {
	if after == "" || after == mempoolFirstPage {
		txs, err := snapshot()
		if err != nil || after == "" {
			return txs, "", err
		}
		txs = mempoolPageBudget.transmissible(txs)
		count := mempoolPageBudget.prefix(txs)
		if count == len(txs) {
			return txs, mempoolLastPage, nil
		}
		size := 0
		for _, tx := range txs {
			size += proto.Size(tx) + mempoolSnapshotEntryOverhead
			if size > maxMempoolSnapshotBytes {
				return nil, "", ErrMempoolSnapshot
			}
		}
		key := rand.Text()
		p.mu.Lock()
		now := p.time()
		if !p.hasCapacity(escrow, now, size) {
			p.mu.Unlock()
			return nil, "", ErrMempoolSnapshot
		}
		if p.snapshots == nil {
			p.snapshots = make(map[string]mempoolSnapshot)
		}
		saved := mempoolSnapshot{escrow: escrow, scope: scope, txs: slices.Clone(txs), size: size, expires: now.Add(mempoolSnapshotTTL)}
		p.snapshots[key] = saved
		p.mu.Unlock()
		p.expire(key, mempoolSnapshotTTL)
		return saved.txs[:count], key + "." + strconv.Itoa(count), nil
	}
	key, offset, ok := splitMempoolCursor(after)
	if !ok {
		return nil, "", ErrMempoolSnapshot
	}
	p.mu.Lock()
	saved, ok := p.snapshots[key]
	now := p.time()
	if !ok || !now.Before(saved.expires) || saved.escrow != escrow || saved.scope != scope || offset >= len(saved.txs) {
		p.mu.Unlock()
		return nil, "", ErrMempoolSnapshot
	}
	end := offset + mempoolPageBudget.prefix(saved.txs[offset:])
	if end == len(saved.txs) {
		if !saved.completed {
			saved.completed = true
			saved.expires = minTime(saved.expires, now.Add(mempoolFinalReplay))
			p.snapshots[key] = saved
			p.expire(key, mempoolFinalReplay)
		}
		p.mu.Unlock()
		return saved.txs[offset:end], mempoolLastPage, nil
	}
	p.mu.Unlock()
	return saved.txs[offset:end], key + "." + strconv.Itoa(end), nil
}

func (b mempoolListBudget) transmissible(txs []*types.DevshardTx) []*types.DevshardTx {
	var filtered []*types.DevshardTx
	omitted := 0
	for i, tx := range txs {
		if !b.fits(proto.Size(tx)) {
			if omitted == 0 {
				filtered = make([]*types.DevshardTx, 0, len(txs)-1)
				filtered = append(filtered, txs[:i]...)
			}
			omitted++
			continue
		}
		if omitted != 0 {
			filtered = append(filtered, tx)
		}
	}
	if omitted != 0 {
		logging.Warn("omitted transactions too large for a mempool list", "subsystem", "transport", "count", omitted)
		return filtered
	}
	return txs
}

func (b mempoolListBudget) fits(size int) bool {
	return types.TxListEntryWireBytes(size) <= b.jsonBytes &&
		(b.protoBytes == 0 || protowire.SizeTag(1)+protowire.SizeBytes(size) <= b.protoBytes)
}

func (b mempoolListBudget) prefix(txs []*types.DevshardTx) int {
	for i, tx := range txs[:min(len(txs), types.MaxTxListSize)] {
		size := proto.Size(tx)
		if !b.fits(size) {
			return i
		}
		b.jsonBytes -= types.TxListEntryWireBytes(size)
		if b.protoBytes > 0 {
			b.protoBytes -= protowire.SizeTag(1) + protowire.SizeBytes(size)
			if b.protoBytes == 0 {
				return i + 1
			}
		}
	}
	return min(len(txs), types.MaxTxListSize)
}

func (p *MempoolPager) time() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (p *MempoolPager) expire(key string, delay time.Duration) {
	if p.now != nil {
		return
	}
	time.AfterFunc(delay, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if saved, ok := p.snapshots[key]; ok && !p.time().Before(saved.expires) {
			delete(p.snapshots, key)
		}
	})
}

func (p *MempoolPager) hasCapacity(escrow string, now time.Time, size int) bool {
	active := 0
	bytesInUse := size
	escrowBytes := size
	var completed []string
	for key, saved := range p.snapshots {
		if !now.Before(saved.expires) {
			delete(p.snapshots, key)
			continue
		}
		if saved.escrow == escrow {
			escrowBytes += saved.size
			if !saved.completed {
				active++
			}
		}
		bytesInUse += saved.size
		if saved.completed {
			completed = append(completed, key)
		}
	}
	if active >= maxMempoolSnapshots {
		return false
	}
	fits := func() bool {
		return len(p.snapshots) < maxMempoolSnapshotsTotal && bytesInUse <= maxMempoolPagerBytes && escrowBytes <= maxMempoolEscrowBytes
	}
	if fits() {
		return true
	}
	slices.SortFunc(completed, func(a, b string) int {
		return p.snapshots[a].expires.Compare(p.snapshots[b].expires)
	})
	for _, key := range completed {
		saved := p.snapshots[key]
		if escrowBytes > maxMempoolEscrowBytes && saved.escrow != escrow && bytesInUse <= maxMempoolPagerBytes {
			continue
		}
		bytesInUse -= saved.size
		if saved.escrow == escrow {
			escrowBytes -= saved.size
		}
		delete(p.snapshots, key)
		if fits() {
			return true
		}
	}
	return false
}

func mempoolPageSignature(after string) []byte {
	return []byte("devshard-mempool-page:" + after)
}

func readMempoolPages(first string, fetch func(string) ([][]byte, string, error)) ([]*types.DevshardTx, error) {
	txs := make([]*types.DevshardTx, 0)
	size := 0
	restarted := false
	for after := first; ; {
		raw, next, err := fetch(after)
		if errors.Is(err, ErrMempoolSnapshot) && after != first && !restarted {
			after, restarted = first, true
			txs = make([]*types.DevshardTx, 0)
			size = 0
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get mempool: %w", err)
		}
		if err := checkNextMempoolCursor(after, next, len(raw)); err != nil {
			return nil, err
		}
		for _, tx := range raw {
			size += len(tx) + mempoolSnapshotEntryOverhead
			if size > maxMempoolSnapshotBytes {
				return nil, fmt.Errorf("%w: mempool snapshot exceeds %d bytes", types.ErrDecodeLimit, maxMempoolSnapshotBytes)
			}
		}
		page, err := DevshardTxsFromBytes(raw)
		if err != nil {
			return nil, err
		}
		txs = append(txs, page...)
		if next == "" || next == mempoolLastPage {
			return txs, nil
		}
		after = next
	}
}
func splitMempoolCursor(cursor string) (string, int, bool) {
	key, rawOffset, found := strings.Cut(cursor, ".")
	offset, err := strconv.Atoi(rawOffset)
	valid := found && len(key) == 26 && strings.Trim(key, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == "" &&
		err == nil && offset > 0
	return key, offset, valid
}

func checkNextMempoolCursor(after, next string, count int) error {
	if (next == "" && (after == mempoolFirstPage || after == "")) || next == mempoolLastPage {
		return nil
	}
	key, offset, ok := splitMempoolCursor(next)
	if ok && count > 0 && count <= types.MaxTxListSize {
		if after == mempoolFirstPage && offset == count {
			return nil
		}
		prevKey, prevOffset, hasPrev := splitMempoolCursor(after)
		if hasPrev && key == prevKey && offset-prevOffset == count {
			return nil
		}
	}
	return errors.New("invalid next mempool cursor")
}

func decodeTxListJSON(data []byte, target any) error {
	switch target.(type) {
	case *GossipTxsRequest, *mempoolJSONResponse:
		if err := checkJSONTxList(data, "txs"); err != nil {
			if _, mempool := target.(*mempoolJSONResponse); mempool && errors.Is(err, types.ErrDecodeLimit) {
				return ErrMempoolCountLimit
			}
			return err
		}
	}
	return json.Unmarshal(data, target)
}

// UnmarshalJSON enforces the transaction count before decoding any mempool
// entries, including when a caller unmarshals an SSE event directly.
func (m *DevshardMetaEvent) UnmarshalJSON(data []byte) error {
	if err := checkJSONTxList(data, "mempool"); err != nil {
		return err
	}
	type metaEvent DevshardMetaEvent
	return json.Unmarshal(data, (*metaEvent)(m))
}

func checkJSONTxList(data []byte, field string) error {
	if !stdjson.Valid(data) {
		return errors.New("invalid JSON")
	}
	data = trimJSONSpace(data)
	if data[0] != '{' {
		return nil
	}
	data = trimJSONSpace(data[1:])
	count := 0
	for data[0] != '}' {
		end := jsonStringEnd(data)
		var key string
		if err := stdjson.Unmarshal(data[:end], &key); err != nil {
			return err
		}
		data = trimJSONSpace(trimJSONSpace(data[end:])[1:])
		if strings.EqualFold(key, field) && data[0] == '[' {
			rest := trimJSONSpace(data[1:])
			for ; rest[0] != ']'; count++ {
				if count >= types.MaxTxListSize {
					return txListLimit()
				}
				rest = trimJSONSpace(rest[jsonValueEnd(rest):])
				if rest[0] == ',' {
					rest = trimJSONSpace(rest[1:])
				}
			}
			data = rest[1:]
		} else {
			data = data[jsonValueEnd(data):]
		}
		data = trimJSONSpace(data)
		if data[0] == ',' {
			data = trimJSONSpace(data[1:])
		}
	}
	return nil
}

func trimJSONSpace(data []byte) []byte {
	return bytes.TrimLeft(data, " \t\r\n")
}

func jsonStringEnd(data []byte) int {
	for i := 1; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(data)
}

func jsonValueEnd(data []byte) int {
	switch data[0] {
	case '"':
		return jsonStringEnd(data)
	case '{', '[':
		depth := 1
		for i := 1; i < len(data); i++ {
			switch data[i] {
			case '"':
				i += jsonStringEnd(data[i:]) - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
	default:
		if end := bytes.IndexAny(data, " \t\r\n,]}"); end >= 0 {
			return end
		}
	}
	return len(data)
}

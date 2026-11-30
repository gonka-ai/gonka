package transport

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/signing"
	"devshard/types"
)

// Chat-frame signature multiplexing is an experiment. Each stream keeps its
// own chunk-hash chain. A gateway connection with two or more live streams
// replaces the per-stream secp256k1 signature with one signature over the
// Merkle root of the streams that have unsigned bytes. A connection with one
// live stream keeps the schedule of signing every SignEvery-th chunk and the
// tail. Chunks are recorded when they leave. The signature names that prefix
// later.

const chatFrameBatchTick = time.Second

// ChatFrameBatchEntry is one stream on the multiplexed packet. The content
// hash is not here. The gateway recomputes it from the bytes it already has.
type ChatFrameBatchEntry struct {
	InferenceID uint64
	TokenCount  uint64
	End         bool
	Cursor      uint64
}

// ChatFrameBatchPacket is one signature for every stream in the batch.
type ChatFrameBatchPacket struct {
	Tick    uint64
	Sig     []byte
	Entries []ChatFrameBatchEntry
}

// AppendWire encodes the packet without content hashes.
func (p ChatFrameBatchPacket) AppendWire(dst []byte) []byte {
	dst = appendU64(dst, p.Tick)
	dst = appendU64(dst, uint64(len(p.Sig)))
	dst = append(dst, p.Sig...)
	dst = appendU64(dst, uint64(len(p.Entries)))
	for _, e := range p.Entries {
		dst = appendU64(dst, e.InferenceID)
		dst = appendU64(dst, e.TokenCount)
		if e.End {
			dst = append(dst, 1)
		} else {
			dst = append(dst, 0)
		}
		dst = appendU64(dst, e.Cursor)
	}
	return dst
}

// ChatFrameSingleSig is the per-stream signature a one-stream connection
// still produces.
type ChatFrameSingleSig struct {
	InferenceID uint64
	ContentHash []byte
	TokenCount  uint64
	Cursor      uint64
	Sig         []byte
}

// ChatFrameBatchOutcome is what a send, a tick, or a close produced.
// A chunk that does not trigger a signature returns the zero value.
type ChatFrameBatchOutcome struct {
	Packet *ChatFrameBatchPacket
	Single *ChatFrameSingleSig
}

// MerkleSibling is one step of a proof from a leaf to the batch root.
// Right means the sibling is to the right of the node being proven.
type MerkleSibling struct {
	Hash  []byte
	Right bool
}

// ChatFrameBatchProof opens one stream of a multiplexed signature.
// The other streams' bytes and ids are not in it.
type ChatFrameBatchProof struct {
	EscrowID string
	Tick     uint64
	Leaf     types.ChatFrameBatchLeaf
	Path     []MerkleSibling
	Sig      []byte
}

// Verify rebuilds the root from the leaf and the path and checks the one
// signature against pubkey.
func (p ChatFrameBatchProof) Verify(pubkey []byte) bool {
	root := foldMerkle(p.Leaf, p.Path)
	if len(root) == 0 {
		return false
	}
	preimage, err := chatFrameBatchPreimage(p.EscrowID, p.Tick, root)
	if err != nil {
		return false
	}
	return signing.VerifyCompact(pubkey, preimage, p.Sig)
}

// ChatFrameBatch signs the streams one executor sends to one gateway.
type ChatFrameBatch struct {
	signer   signing.Signer
	escrowID string
	every    int
	streams  map[uint64]*hashStream
	tick     uint64
	armed    time.Time
	armedSet bool
	proofs   map[batchProofKey]ChatFrameBatchProof
}

type batchProofKey struct {
	inferenceID uint64
	tick        uint64
}

type hashStream struct {
	id        uint64
	chain     *ChatFrameSigner
	tokenAt   []uint64
	live      bool
	closed    bool
	lastStamp int64
}

// NewChatFrameBatch starts one gateway connection's batch.
func NewChatFrameBatch(signer signing.Signer, escrowID string, schedule *host.ChatFrameSchedule) *ChatFrameBatch {
	return &ChatFrameBatch{
		signer:   signer,
		escrowID: escrowID,
		every:    chatFrameSignEvery(schedule),
		streams:  map[uint64]*hashStream{},
		proofs:   map[batchProofKey]ChatFrameBatchProof{},
	}
}

// Open adds a live stream. The hash chain is seeded with the escrow, the
// inference, and the prompt hash.
func (b *ChatFrameBatch) Open(inferenceID uint64, promptHash []byte) error {
	if _, ok := b.streams[inferenceID]; ok {
		return fmt.Errorf("stream %d is already open", inferenceID)
	}
	b.streams[inferenceID] = &hashStream{
		id:    inferenceID,
		chain: NewChatFrameSigner(b.signer, b.escrowID, inferenceID, promptHash),
		live:  true,
	}
	return nil
}

// Sent records a chunk that has already left. tokenCount is the content
// tokens in the prefix that includes this chunk.
func (b *ChatFrameBatch) Sent(inferenceID uint64, chunk []byte, tokenCount uint64, timestampUnixMs int64, now time.Time) (ChatFrameBatchOutcome, error) {
	st, err := b.live(inferenceID)
	if err != nil {
		return ChatFrameBatchOutcome{}, err
	}
	st.chain.add(chunk)
	st.chain.endChunk(timestampUnixMs)
	st.tokenAt = append(st.tokenAt, tokenCount)
	st.lastStamp = timestampUnixMs
	b.noteWaiting(now)
	if b.liveCount() < 2 {
		if len(st.tokenAt) >= b.every {
			return b.signOne(st)
		}
		return ChatFrameBatchOutcome{}, nil
	}
	if len(st.tokenAt) >= b.every {
		return b.signWaiting()
	}
	return ChatFrameBatchOutcome{}, nil
}

// Tick signs when a second has passed and at least two streams are waiting.
// One waiting stream gains nothing from a shared signature and stays on the
// per-stream schedule.
func (b *ChatFrameBatch) Tick(now time.Time) (ChatFrameBatchOutcome, error) {
	if b.liveCount() < 2 || b.waiting() < 2 || !b.armedSet || now.Sub(b.armed) < chatFrameBatchTick {
		return ChatFrameBatchOutcome{}, nil
	}
	return b.signWaiting()
}

// Close marks the tail. A single live stream signs that tail with today's
// preimage. Two or more live streams put the tail in the batch.
func (b *ChatFrameBatch) Close(inferenceID uint64, now time.Time) (ChatFrameBatchOutcome, error) {
	st, err := b.live(inferenceID)
	if err != nil {
		return ChatFrameBatchOutcome{}, err
	}
	alone := b.liveCount() == 1
	st.closed = true
	st.live = false
	b.noteWaiting(now)
	if len(st.tokenAt) == 0 {
		return ChatFrameBatchOutcome{}, nil
	}
	if alone {
		return b.signOne(st)
	}
	return b.signWaiting()
}

// Proof returns the Merkle opening for one stream in a batch already signed.
func (b *ChatFrameBatch) Proof(inferenceID, tick uint64) (ChatFrameBatchProof, bool) {
	p, ok := b.proofs[batchProofKey{inferenceID: inferenceID, tick: tick}]
	return p, ok
}

func (b *ChatFrameBatch) live(inferenceID uint64) (*hashStream, error) {
	st := b.streams[inferenceID]
	if st == nil || !st.live {
		return nil, fmt.Errorf("stream %d is not live", inferenceID)
	}
	return st, nil
}

func (b *ChatFrameBatch) liveCount() int {
	n := 0
	for _, st := range b.streams {
		if st.live {
			n++
		}
	}
	return n
}

func (b *ChatFrameBatch) waiting() int {
	n := 0
	for _, st := range b.streams {
		if len(st.tokenAt) > 0 {
			n++
		}
	}
	return n
}

func (b *ChatFrameBatch) noteWaiting(now time.Time) {
	if b.armedSet || b.liveCount() < 2 || b.waiting() < 2 {
		return
	}
	b.armed = now
	b.armedSet = true
}

func (b *ChatFrameBatch) signOne(st *hashStream) (ChatFrameBatchOutcome, error) {
	tokens := st.tokenAt[len(st.tokenAt)-1]
	sig, cursor, err := st.chain.sign(tokens, st.lastStamp)
	if err != nil {
		return ChatFrameBatchOutcome{}, err
	}
	st.tokenAt = nil
	return ChatFrameBatchOutcome{Single: &ChatFrameSingleSig{
		InferenceID: st.id,
		ContentHash: append([]byte(nil), st.chain.prev...),
		TokenCount:  tokens,
		Cursor:      cursor,
		Sig:         sig,
	}}, nil
}

func (b *ChatFrameBatch) signWaiting() (ChatFrameBatchOutcome, error) {
	ids := b.sortedIDs()
	leaves := make([]*types.ChatFrameBatchLeaf, 0, len(ids))
	entries := make([]ChatFrameBatchEntry, 0, len(ids))
	for _, id := range ids {
		st := b.streams[id]
		if len(st.tokenAt) == 0 {
			continue
		}
		leaf, entry, err := st.commitLeaf()
		if err != nil {
			return ChatFrameBatchOutcome{}, err
		}
		leaves = append(leaves, &leaf)
		entries = append(entries, entry)
	}
	if len(leaves) == 0 {
		return ChatFrameBatchOutcome{}, nil
	}
	root, paths, err := merkleTree(leaves)
	if err != nil {
		return ChatFrameBatchOutcome{}, err
	}
	b.tick++
	preimage, err := chatFrameBatchPreimage(b.escrowID, b.tick, root)
	if err != nil {
		return ChatFrameBatchOutcome{}, err
	}
	full, err := b.signer.Sign(preimage)
	if err != nil {
		return ChatFrameBatchOutcome{}, err
	}
	sig, err := signing.CompactSignature(full)
	if err != nil {
		return ChatFrameBatchOutcome{}, err
	}
	for i, leaf := range leaves {
		b.proofs[batchProofKey{inferenceID: leaf.InferenceId, tick: b.tick}] = ChatFrameBatchProof{
			EscrowID: b.escrowID,
			Tick:     b.tick,
			Leaf:     *leaf,
			Path:     paths[i],
			Sig:      append([]byte(nil), sig...),
		}
	}
	b.armedSet = false
	pkt := &ChatFrameBatchPacket{Tick: b.tick, Sig: sig, Entries: entries}
	return ChatFrameBatchOutcome{Packet: pkt}, nil
}

func (b *ChatFrameBatch) sortedIDs() []uint64 {
	ids := make([]uint64, 0, len(b.streams))
	for id := range b.streams {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (st *hashStream) commitLeaf() (types.ChatFrameBatchLeaf, ChatFrameBatchEntry, error) {
	n := len(st.tokenAt)
	if n == 0 || n != len(st.chain.group) || n != len(st.chain.chunkEnds) {
		return types.ChatFrameBatchLeaf{}, ChatFrameBatchEntry{}, fmt.Errorf("stream %d has no unsigned prefix", st.id)
	}
	cursor := st.chain.streamBytes
	if st.chain.chunkEnds[n-1] != cursor {
		return types.ChatFrameBatchLeaf{}, ChatFrameBatchEntry{}, fmt.Errorf("stream %d cursor is not a chunk boundary", st.id)
	}
	hash := st.chain.commitPrefix(n, cursor)
	tokens := st.tokenAt[n-1]
	st.tokenAt = st.tokenAt[n:]
	leaf := types.ChatFrameBatchLeaf{
		InferenceId: st.id,
		ContentHash: hash,
		TokenCount:  tokens,
		End:         st.closed,
	}
	return leaf, ChatFrameBatchEntry{
		InferenceID: st.id,
		TokenCount:  tokens,
		End:         st.closed,
		Cursor:      cursor,
	}, nil
}

func chatFrameBatchPreimage(escrowID string, tick uint64, root []byte) ([]byte, error) {
	return types.CanonicalSignedBytes(&types.ChatFrameBatchSignature{
		EscrowId: escrowID,
		Tick:     tick,
		Root:     root,
	})
}

// ChatFrameBatchChecker files a batch against the streams it is reading and
// recovers the signature once.
type ChatFrameBatchChecker struct {
	escrowID   string
	executor   string
	streams    map[uint64]*hashStream
	pending    *pendingBatch
	lastTick   uint64
	Accepted   int
	Rejected   int
	Recoveries int
	Failed     map[uint64]bool
	Err        string
}

type pendingBatch struct {
	pkt ChatFrameBatchPacket
}

// NewChatFrameBatchChecker checks batches from executor, which is the
// address every stream in the batch must recover to.
func NewChatFrameBatchChecker(escrowID, executor string) *ChatFrameBatchChecker {
	return &ChatFrameBatchChecker{
		escrowID: escrowID,
		executor: executor,
		streams:  map[uint64]*hashStream{},
		Failed:   map[uint64]bool{},
	}
}

// Open starts the same hash chain the executor seeded.
func (c *ChatFrameBatchChecker) Open(inferenceID uint64, promptHash []byte) error {
	if _, ok := c.streams[inferenceID]; ok {
		return fmt.Errorf("stream %d is already open", inferenceID)
	}
	c.streams[inferenceID] = &hashStream{
		id:    inferenceID,
		chain: NewChatFrameSigner(nil, c.escrowID, inferenceID, promptHash),
		live:  true,
	}
	return nil
}

// Wrote records bytes the gateway has already read.
func (c *ChatFrameBatchChecker) Wrote(inferenceID uint64, chunk []byte, tokenCount uint64, timestampUnixMs int64) error {
	if c.Failed[inferenceID] {
		return fmt.Errorf("stream %d failed closed", inferenceID)
	}
	st := c.streams[inferenceID]
	if st == nil || !st.live {
		return fmt.Errorf("stream %d is not live", inferenceID)
	}
	st.chain.add(chunk)
	st.chain.endChunk(timestampUnixMs)
	st.tokenAt = append(st.tokenAt, tokenCount)
	st.lastStamp = timestampUnixMs
	return c.settle()
}

// Closed records the tail of a stream the gateway has finished reading.
func (c *ChatFrameBatchChecker) Closed(inferenceID uint64) error {
	st := c.streams[inferenceID]
	if st == nil {
		return fmt.Errorf("stream %d is not open", inferenceID)
	}
	st.closed = true
	st.live = false
	return c.settle()
}

// File holds the batch until every named stream has reached its cursor, then
// recovers the signature once. A new batch abandons one that is still waiting.
// A stream that missed its cursor fails closed. The others are not failed.
func (c *ChatFrameBatchChecker) File(pkt ChatFrameBatchPacket) error {
	if c.pending != nil {
		c.abandon()
	}
	if pkt.Tick <= c.lastTick {
		return fmt.Errorf("batch tick %d does not follow %d", pkt.Tick, c.lastTick)
	}
	c.pending = &pendingBatch{pkt: pkt}
	return c.settle()
}

func (c *ChatFrameBatchChecker) abandon() {
	for _, e := range c.pending.pkt.Entries {
		if _, n, ok := c.leafAt(e); !ok || n == 0 {
			c.Failed[e.InferenceID] = true
		}
	}
	c.Rejected++
	c.pending = nil
	c.Err = "batch abandoned"
}

func (c *ChatFrameBatchChecker) settle() error {
	if c.pending == nil {
		return nil
	}
	pkt := c.pending.pkt
	leaves := make([]*types.ChatFrameBatchLeaf, 0, len(pkt.Entries))
	named := make(map[uint64]struct{}, len(pkt.Entries))
	type ready struct {
		st *hashStream
		n  int
		at uint64
	}
	got := make([]ready, 0, len(pkt.Entries))
	for _, e := range pkt.Entries {
		if c.Failed[e.InferenceID] {
			c.fail("stream %d failed closed", e.InferenceID)
			return fmt.Errorf("%s", c.Err)
		}
		st := c.streams[e.InferenceID]
		if st == nil {
			return nil
		}
		hash, n, ok := st.chain.contentAt(e.Cursor)
		if !ok {
			return nil
		}
		tokens := st.tokenAt[n-1]
		end := st.closed && e.Cursor == st.chain.streamBytes
		leaves = append(leaves, &types.ChatFrameBatchLeaf{
			InferenceId: e.InferenceID,
			ContentHash: hash,
			TokenCount:  tokens,
			End:         end,
		})
		named[e.InferenceID] = struct{}{}
		got = append(got, ready{st: st, n: n, at: e.Cursor})
	}
	slices.SortFunc(leaves, func(a, b *types.ChatFrameBatchLeaf) int {
		if a.InferenceId < b.InferenceId {
			return -1
		}
		if a.InferenceId > b.InferenceId {
			return 1
		}
		return 0
	})
	for id, st := range c.streams {
		if _, ok := named[id]; ok {
			continue
		}
		if len(st.tokenAt) > 0 {
			c.fail("stream %d sent chunks and is missing from the batch", id)
			return fmt.Errorf("%s", c.Err)
		}
	}
	root, _, err := merkleTree(leaves)
	if err != nil {
		c.fail("%s", err.Error())
		return err
	}
	preimage, err := chatFrameBatchPreimage(c.escrowID, pkt.Tick, root)
	if err != nil {
		c.fail("%s", err.Error())
		return err
	}
	c.Recoveries++
	if !c.recovered(preimage, pkt.Sig) {
		c.fail("batch signature does not recover to the executor")
		return fmt.Errorf("%s", c.Err)
	}
	for _, g := range got {
		g.st.chain.commitPrefix(g.n, g.at)
		g.st.tokenAt = g.st.tokenAt[g.n:]
	}
	c.lastTick = pkt.Tick
	c.Accepted++
	c.pending = nil
	c.Err = ""
	return nil
}

func (c *ChatFrameBatchChecker) leafAt(e ChatFrameBatchEntry) ([]byte, int, bool) {
	st := c.streams[e.InferenceID]
	if st == nil {
		return nil, 0, false
	}
	return st.chain.contentAt(e.Cursor)
}

func (c *ChatFrameBatchChecker) recovered(preimage, sig []byte) bool {
	for _, key := range signing.RecoverCompactPubKeys(preimage, sig) {
		addr, err := signing.AddressFromPubKey(key)
		if err == nil && addr == c.executor {
			return true
		}
	}
	return false
}

func (c *ChatFrameBatchChecker) fail(format string, args ...any) {
	c.Err = fmt.Sprintf(format, args...)
	c.Rejected++
	c.pending = nil
}

func merkleTree(leaves []*types.ChatFrameBatchLeaf) ([]byte, [][]MerkleSibling, error) {
	if len(leaves) == 0 {
		return nil, nil, fmt.Errorf("sign chat frame batch: no stream")
	}
	level := make([][]byte, len(leaves))
	for i, leaf := range leaves {
		sum, err := leafDigest(leaf)
		if err != nil {
			return nil, nil, err
		}
		level[i] = sum
	}
	proofs := make([][]MerkleSibling, len(leaves))
	index := make([]int, len(leaves))
	for i := range index {
		index[i] = i
	}
	for len(level) > 1 {
		next := make([][]byte, 0, (len(level)+1)/2)
		nextAt := make([]int, len(leaves))
		for i := range nextAt {
			nextAt[i] = -1
		}
		for i := 0; i < len(level); i += 2 {
			right := level[i]
			if i+1 < len(level) {
				right = level[i+1]
			}
			next = append(next, nodeDigest(level[i], right))
			pair := len(next) - 1
			for leaf := range index {
				switch index[leaf] {
				case i:
					proofs[leaf] = append(proofs[leaf], MerkleSibling{Hash: append([]byte(nil), right...), Right: true})
					nextAt[leaf] = pair
				case i + 1:
					proofs[leaf] = append(proofs[leaf], MerkleSibling{Hash: append([]byte(nil), level[i]...), Right: false})
					nextAt[leaf] = pair
				}
			}
		}
		for leaf := range nextAt {
			if nextAt[leaf] < 0 {
				return nil, nil, fmt.Errorf("sign chat frame batch: merkle leaf %d was dropped", leaf)
			}
		}
		level = next
		index = nextAt
	}
	return level[0], proofs, nil
}

func foldMerkle(leaf types.ChatFrameBatchLeaf, path []MerkleSibling) []byte {
	h, err := leafDigest(&leaf)
	if err != nil {
		return nil
	}
	for _, step := range path {
		if step.Right {
			h = nodeDigest(h, step.Hash)
		} else {
			h = nodeDigest(step.Hash, h)
		}
	}
	return h
}

func leafDigest(leaf *types.ChatFrameBatchLeaf) ([]byte, error) {
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(leaf)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte{0x00}, body...))
	return sum[:], nil
}

func nodeDigest(left, right []byte) []byte {
	buf := make([]byte, 1+len(left)+len(right))
	buf[0] = 0x01
	copy(buf[1:], left)
	copy(buf[1+len(left):], right)
	sum := sha256.Sum256(buf)
	return sum[:]
}

func appendU64(dst []byte, n uint64) []byte {
	var buf [8]byte
	for i := 7; i >= 0; i-- {
		buf[i] = byte(n)
		n >>= 8
	}
	return append(dst, buf[:]...)
}

// packetCarriesHash reports whether the wire form contains a content hash.
func packetCarriesHash(pkt ChatFrameBatchPacket, hashes [][]byte) bool {
	wire := pkt.AppendWire(nil)
	for _, hash := range hashes {
		if len(hash) > 0 && bytes.Contains(wire, hash) {
			return true
		}
	}
	return false
}

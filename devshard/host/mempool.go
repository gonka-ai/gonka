package host

import (
	"bytes"
	"sync"

	"google.golang.org/protobuf/proto"

	"devshard/types"
)

// MempoolEntry tracks a host-proposed tx awaiting inclusion.
type MempoolEntry struct {
	Tx         *types.DevshardTx
	ProposedAt uint64 // nonce when proposed
}

// Mempool stores host-proposed txs that haven't been included in a diff yet.
// Keyed by txHash for O(1) lookup and O(m) removal.
type Mempool struct {
	mu      sync.Mutex
	entries map[uint64]MempoolEntry
}

func NewMempool() *Mempool {
	return &Mempool{entries: make(map[uint64]MempoolEntry)}
}

func (m *Mempool) Add(entry MempoolEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hash := types.TxHash(entry.Tx)
	if previous := m.entries[hash]; entry.ProposedAt == 0 && previous.ProposedAt != 0 {
		return
	}
	m.entries[hash] = entry
}

func (m *Mempool) recoveryTxs(inferenceID uint64, receipt []byte) (matches []*types.DevshardTx, confirm, finish *types.DevshardTx) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var confirmLocal bool
	for _, entry := range m.entries {
		tx := entry.Tx
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == inferenceID {
			matches = append(matches, tx)
			local := entry.ProposedAt != 0
			if (len(receipt) != 0 && bytes.Equal(receipt, cs.ExecutorSig) || len(receipt) == 0 && local) &&
				(confirm == nil || !confirmLocal && local) {
				confirm = tx
				confirmLocal = local
			}
		}
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == inferenceID {
			matches = append(matches, tx)
			if entry.ProposedAt != 0 {
				finish = tx
			}
		}
	}
	return matches, confirm, finish
}

// RemoveIncluded removes entries whose tx matches any tx in the diff (by hash).
func (m *Mempool) RemoveIncluded(txs []*types.DevshardTx) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, tx := range txs {
		delete(m.entries, types.TxHash(tx))
	}
}

// HasStaleEntry returns true if any entry was proposed more than grace nonces ago.
// This is a pure data query with no signing decision.
func (m *Mempool) HasStaleEntry(currentNonce, grace uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if e.ProposedAt+grace < currentNonce {
			return true
		}
	}
	return false
}

// StaleFinishes returns locally-proposed MsgFinishInference txs (ProposedAt > 0)
// that have been sitting in the mempool for more than `grace` nonces past
// their proposal point (e.ProposedAt + grace < currentNonce).
//
// RemoveIncluded clears any entry whose tx hash is in an applied diff, so an
// entry still present after applyAndPersist at nonce N was, by definition,
// not included in any diff up to and including N. The `grace` adds a buffer
// on top of that: callers typically set it to two full slot rotations
// (2 * len(group)) so the user has at least two chances to pick up the
// Finish via natural round-robin contact with the executor host before we
// resort to peer-to-peer recovery gossip.
//
// Used by the host to recover from "user as sole sequencer" stalls: if the
// user diff failed to absorb our Finish (e.g. because the OpenAI client at
// devshardctl disconnected before reading devshard_meta, or the proxy
// crashed mid-drain), we re-broadcast it via tx gossip so peers can learn
// about it and -- crucially -- include it in their own mempool returns to
// the user, giving the user another path to sequence it into a signed diff.
//
// Peer-imported entries (ProposedAt == 0, set by AddTx via gossip.OnTxsReceived)
// are intentionally excluded so we don't amplify other hosts' broadcasts.
//
// Iteration order is unspecified; consumers (gossip broadcast dedups by tx
// hash, user re-sorts pending txs) are order-insensitive.
func (m *Mempool) StaleFinishes(currentNonce, grace uint64) []*types.DevshardTx {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) == 0 {
		return nil
	}
	var out []*types.DevshardTx
	for _, e := range m.entries {
		if e.ProposedAt == 0 {
			continue
		}
		if e.Tx.GetFinishInference() == nil {
			continue
		}
		if e.ProposedAt+grace < currentNonce {
			out = append(out, e.Tx)
		}
	}
	return out
}

// HasFinish reports whether a MsgFinishInference for inferenceID is waiting
// in the mempool.
func (m *Mempool) HasFinish(inferenceID uint64) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if e.Tx == nil {
			continue
		}
		if fi := e.Tx.GetFinishInference(); fi != nil && fi.InferenceId == inferenceID {
			return true
		}
	}
	return false
}

// QueuedConfirmStart returns the MsgConfirmStart this host proposed for
// inferenceID, or nil. Peer-imported entries (ProposedAt == 0) are skipped:
// AddTx does not verify signatures, so a gossiped copy must not stand in for
// this host's own receipt. With several of this host's receipts queued, the
// earliest ProposedAt wins, then the smaller executor signature. ProposedAt
// is the local nonce when this host queued the message. v6 picked the
// earliest confirmed_at. That field is inside the signed receipt, so a later
// proposal with an earlier wall clock would replace the first signature this
// host produced.
func (m *Mempool) QueuedConfirmStart(inferenceID uint64) *types.MsgConfirmStart {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out *types.MsgConfirmStart
	var outAt uint64
	for _, e := range m.entries {
		if e.ProposedAt == 0 || e.Tx == nil {
			continue
		}
		cs := e.Tx.GetConfirmStart()
		if cs == nil || cs.InferenceId != inferenceID {
			continue
		}
		if out == nil || e.ProposedAt < outAt || e.ProposedAt == outAt && bytes.Compare(cs.ExecutorSig, out.ExecutorSig) < 0 {
			out, outAt = cs, e.ProposedAt
		}
	}
	return out
}

func (m *Mempool) Txs() []*types.DevshardTx {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) == 0 {
		return nil
	}
	txs := make([]*types.DevshardTx, 0, len(m.entries))
	for _, e := range m.entries {
		txs = append(txs, e.Tx)
	}
	return txs
}

func (m *Mempool) inferenceTxs(inferenceID uint64, limit int, allowed map[*types.DevshardTx]bool) []*types.DevshardTx {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit = min(limit, len(m.entries))
	if limit <= 0 {
		return nil
	}

	var finish *types.DevshardTx
	if inferenceID != 0 {
		for _, entry := range m.entries {
			msg := entry.Tx.GetFinishInference()
			if (allowed == nil || allowed[entry.Tx]) && entry.ProposedAt != 0 && msg != nil && msg.InferenceId == inferenceID &&
				proto.Size(entry.Tx) <= types.MaxHostTxBytes {
				finish = entry.Tx
				break
			}
		}
	}

	txs := make([]*types.DevshardTx, 0, limit)
	if finish != nil {
		txs = append(txs, finish)
	}
	for _, entry := range m.entries {
		if len(txs) == limit {
			break
		}
		if (allowed == nil || allowed[entry.Tx]) && entry.Tx != finish && proto.Size(entry.Tx) <= types.MaxHostTxBytes {
			txs = append(txs, entry.Tx)
		}
	}
	return txs
}

func (m *Mempool) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

// AddTx wraps Add with a zero ProposedAt. Satisfies gossip.MempoolSink.
func (m *Mempool) AddTx(tx *types.DevshardTx) {
	m.Add(MempoolEntry{Tx: tx, ProposedAt: 0})
}

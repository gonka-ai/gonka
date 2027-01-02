package host

import (
	"bytes"
	"sync"

	"google.golang.org/protobuf/proto"

	"devshard/types"
)

type MempoolEntry struct {
	Tx         *types.DevshardTx
	ProposedAt uint64
}

// See docs/host.md, "Mempool and recovery gossip".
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

func (m *Mempool) RemoveIncluded(txs []*types.DevshardTx) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, tx := range txs {
		delete(m.entries, types.TxHash(tx))
	}
}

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

// See docs/host.md, "Executor receipt".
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

func (m *Mempool) inferenceTxs(inferenceID uint64, limit int) []*types.DevshardTx {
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
			if entry.ProposedAt != 0 && msg != nil && msg.InferenceId == inferenceID &&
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
		if entry.Tx != finish && proto.Size(entry.Tx) <= types.MaxHostTxBytes {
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

func (m *Mempool) AddTx(tx *types.DevshardTx) {
	m.Add(MempoolEntry{Tx: tx, ProposedAt: 0})
}

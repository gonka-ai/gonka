package txledger

import (
	"encoding/hex"
	"sort"
	"strings"
	"sync"

	"github.com/cometbft/cometbft/crypto/tmhash"

	"devshard/testenv/mockchain/txexec"
)

type StoredTx struct {
	Code   uint32
	Hash   string
	Events []txexec.Event
	Raw    []byte
	Seq    uint64
}

type Ledger struct {
	mu  sync.RWMutex
	txs map[string]*StoredTx
	seq uint64
}

func New() *Ledger {
	return &Ledger{txs: make(map[string]*StoredTx)}
}

func (l *Ledger) Put(txBytes []byte, events []txexec.Event) string {
	hash := Hash(txBytes)
	l.mu.Lock()
	l.seq++
	l.txs[hash] = &StoredTx{Code: 0, Hash: hash, Events: events, Raw: append([]byte(nil), txBytes...), Seq: l.seq}
	l.mu.Unlock()
	return hash
}

func (l *Ledger) Get(hash string) (*StoredTx, bool) {
	hash = strings.ToUpper(strings.TrimSpace(hash))
	l.mu.RLock()
	tx, ok := l.txs[hash]
	l.mu.RUnlock()
	return tx, ok
}

func (l *Ledger) List() []StoredTx {
	l.mu.RLock()
	out := make([]StoredTx, 0, len(l.txs))
	for _, tx := range l.txs {
		out = append(out, *tx)
	}
	l.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

func Hash(txBytes []byte) string {
	sum := tmhash.Sum(txBytes)
	return strings.ToUpper(hex.EncodeToString(sum))
}

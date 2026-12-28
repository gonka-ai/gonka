package peerload

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"time"
)

// DiscountRow is the discount of one {participant, model} as /metrics reports it.
type DiscountRow struct {
	Participant string
	Model       string
	Foreign     float64
	Discount    float64
}

type hostKey struct {
	participant string
	model       string
}

type tokenCounts struct {
	input  float64
	output float64
}

type peerSnapshot struct {
	rows       map[hostKey]HostLoad
	freshAtMS  int64
	receivedAt time.Time
}

// View holds the latest snapshot of each peer instance and computes the discount of each host.
type View struct {
	maxAge  time.Duration
	windows func(participant, model string) (inputTokens, outputTokens int64)
	now     func() time.Time

	mu    sync.RWMutex
	peers map[PeerID]peerSnapshot
}

// NewView reads each host's priced token windows through windows, per participant and model.
func NewView(maxAge time.Duration, windows func(participant, model string) (inputTokens, outputTokens int64), now func() time.Time) *View {
	return &View{maxAge: maxAge, windows: windows, now: now, peers: map[PeerID]peerSnapshot{}}
}

// Store replaces one peer's snapshot; freshAtMS is the moment it ages out from.
func (v *View) Store(from PeerID, rows []HostLoad, freshAtMS int64) {
	indexed := make(map[hostKey]HostLoad, len(rows))
	for _, row := range rows {
		indexed[hostKey{participant: row.Participant, model: row.Model}] = row
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.peers[from] = peerSnapshot{rows: indexed, freshAtMS: freshAtMS, receivedAt: v.now()}
}

func (v *View) forget(id PeerID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.peers, id)
}

// LastSeenSeconds returns how long ago each peer's latest accepted snapshot arrived, stale ones included.
func (v *View) LastSeenSeconds() map[PeerID]float64 {
	v.mu.RLock()
	defer v.mu.RUnlock()
	seen := make(map[PeerID]float64, len(v.peers))
	for id, snapshot := range v.peers {
		seen[id] = v.now().Sub(snapshot.receivedAt).Seconds()
	}
	return seen
}

// Discount is the discount of one host, the neutral one when no fresh peer loads it or the receiver does not know its token windows.
func (v *View) Discount(participant, model string) float64 {
	key := hostKey{participant: participant, model: model}
	windows, known := v.windowsOf(key)
	if !known {
		return discountNeutral
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	return discountFor(v.foreignLocked(key, windows))
}

// Rows reports each pair a fresh peer names and the receiver knows the token windows of, so a peer cannot grow the label set past the receiver's own hosts.
func (v *View) Rows() []DiscountRow {
	v.mu.RLock()
	defer v.mu.RUnlock()
	seen := make(map[hostKey]struct{})
	for _, snapshot := range v.peers {
		if !v.freshLocked(snapshot) {
			continue
		}
		for key := range snapshot.rows {
			seen[key] = struct{}{}
		}
	}
	rows := make([]DiscountRow, 0, len(seen))
	for key := range seen {
		windows, known := v.windowsOf(key)
		if !known {
			continue
		}
		foreign := v.foreignLocked(key, windows)
		rows = append(rows, DiscountRow{Participant: key.participant, Model: key.model, Foreign: foreign, Discount: discountFor(foreign)})
	}
	slices.SortFunc(rows, func(a, b DiscountRow) int {
		return cmp.Or(strings.Compare(a.Participant, b.Participant), strings.Compare(a.Model, b.Model))
	})
	return rows
}

func (v *View) windowsOf(key hostKey) (tokenCounts, bool) {
	input, output := v.windows(key.participant, key.model)
	return tokenCounts{input: float64(input), output: float64(output)}, input > windowUnknown && output > windowUnknown
}

func (v *View) foreignLocked(key hostKey, windows tokenCounts) float64 {
	byAddress := make(map[string]tokenCounts)
	for id, snapshot := range v.peers {
		if v.freshLocked(snapshot) {
			load := byAddress[id.Address]
			load.input += float64(snapshot.rows[key].InflightInputTokens)
			load.output += float64(snapshot.rows[key].InflightOutputTokens)
			byAddress[id.Address] = load
		}
	}
	var foreign float64
	for _, load := range byAddress {
		foreign += min(max(load.input/windows.input, load.output/windows.output), maxAddressShare)
	}
	return foreign
}

func (v *View) freshLocked(snapshot peerSnapshot) bool {
	return v.now().Sub(time.UnixMilli(snapshot.freshAtMS)) <= v.maxAge
}

func discountFor(foreign float64) float64 {
	return max(discountFloor, min(discountNeutral, discountNeutral-foreign))
}

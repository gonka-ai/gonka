package heightsync

import (
	"encoding/json"
	"strconv"
	"time"
)

type SlotIdentity struct {
	Slot           uint32 `json:"slot"`
	ParticipantKey string `json:"participant_key"`
}

type OriginTip struct {
	Slot       uint32        `json:"slot"`
	Originator string        `json:"originator"`
	Height     uint64        `json:"height"`
	Age        time.Duration `json:"age"`
	Verified   bool          `json:"verified"`
	Fresh      bool          `json:"fresh"`
	AgeKnown   bool          `json:"age_known"`
}

func (t OriginTip) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Slot       uint32 `json:"slot"`
		Originator string `json:"originator"`
		Height     uint64 `json:"height"`
		Age        int64  `json:"age"`
		Verified   bool   `json:"verified"`
		Fresh      bool   `json:"fresh"`
		AgeKnown   bool   `json:"age_known"`
	}{
		Slot: t.Slot, Originator: t.Originator, Height: t.Height,
		Age: t.Age.Milliseconds(), Verified: t.Verified, Fresh: t.Fresh,
		AgeKnown: t.AgeKnown,
	})
}

type SlotContact struct {
	Slot         uint32        `json:"slot"`
	SinceContact time.Duration `json:"since_contact"`
	LastAt       time.Time     `json:"last_at"`
}

func (c SlotContact) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Slot         uint32    `json:"slot"`
		SinceContact int64     `json:"since_contact"`
		LastAt       time.Time `json:"last_at"`
	}{
		Slot: c.Slot, SinceContact: c.SinceContact.Milliseconds(), LastAt: c.LastAt,
	})
}

type PeerSeenRow struct {
	Observer uint32 `json:"observer"`
	Bits     []byte `json:"bits"`
	Count    int    `json:"count"`
}

type SlotSyncState struct {
	Slot  uint32 `json:"slot"`
	State string `json:"state"`
}

type SealedAnchorCounts struct {
	Height    uint64         `json:"height"`
	ByKind    map[string]int `json:"by_kind"`
	Turnovers int            `json:"turnovers"`
}

type SealedHeightDetail struct {
	Height    uint64         `json:"height"`
	ByKind    map[string]int `json:"by_kind"`
	Turnovers int            `json:"turnovers"`
	Empty     bool           `json:"empty"`
}

type ExchangeOverlap struct {
	Total       uint64 `json:"total"`
	WithSection uint64 `json:"with_section"`
	WithStamp   uint64 `json:"with_stamp"`
	Agreed      uint64 `json:"agreed"`
}

// See devshard/docs/height-sync-implementation.md#metrics-logs-and-the-operator-view.
type OperatorView struct {
	DevshardID           string               `json:"devshard_id"`
	Now                  time.Time            `json:"now"`
	Freshness            time.Duration        `json:"freshness"`
	IdleTimeout          time.Duration        `json:"idle_timeout"`
	AckDeadlineBlocks    uint64               `json:"ack_deadline_blocks"`
	GatewayTip           uint64               `json:"gateway_tip"`
	Slots                []SlotIdentity       `json:"slots"`
	Tips                 []OriginTip          `json:"tips"`
	Contacts             []SlotContact        `json:"contacts"`
	CadenceEvents        []CadenceEvent       `json:"cadence_events"`
	CadenceCounts        map[string]uint64    `json:"cadence_counts"`
	AbandonedTurns       uint64               `json:"abandoned_turns"`
	SecondsSinceTurnover float64              `json:"seconds_since_turnover"`
	PeerSeen             []PeerSeenRow        `json:"peer_seen"`
	SyncStates           []SlotSyncState      `json:"sync_states"`
	AnchorsLastSealed    *SealedAnchorCounts  `json:"anchors_last_sealed"`
	AnchorsPerBlock      HistogramSnapshot    `json:"anchors_per_block"`
	TurnoversPerBlock    HistogramSnapshot    `json:"turnovers_per_block"`
	BlocksWithoutAnchor  uint64               `json:"blocks_without_anchor"`
	AnchorsLate          uint64               `json:"anchors_late"`
	AnchorsFuture        uint64               `json:"anchors_future"`
	Overlap              ExchangeOverlap      `json:"overlap"`
	DebugHeights         []SealedHeightDetail `json:"sealed_heights"`
}

func (v OperatorView) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		DevshardID           string               `json:"devshard_id"`
		Now                  time.Time            `json:"now"`
		Freshness            int64                `json:"freshness"`
		IdleTimeout          int64                `json:"idle_timeout"`
		AckDeadlineBlocks    uint64               `json:"ack_deadline_blocks"`
		GatewayTip           uint64               `json:"gateway_tip"`
		Slots                []SlotIdentity       `json:"slots"`
		Tips                 []OriginTip          `json:"tips"`
		Contacts             []SlotContact        `json:"contacts"`
		CadenceEvents        []CadenceEvent       `json:"cadence_events"`
		CadenceCounts        map[string]uint64    `json:"cadence_counts"`
		AbandonedTurns       uint64               `json:"abandoned_turns"`
		SecondsSinceTurnover float64              `json:"seconds_since_turnover"`
		PeerSeen             []PeerSeenRow        `json:"peer_seen"`
		SyncStates           []SlotSyncState      `json:"sync_states"`
		AnchorsLastSealed    *SealedAnchorCounts  `json:"anchors_last_sealed"`
		AnchorsPerBlock      HistogramSnapshot    `json:"anchors_per_block"`
		TurnoversPerBlock    HistogramSnapshot    `json:"turnovers_per_block"`
		BlocksWithoutAnchor  uint64               `json:"blocks_without_anchor"`
		AnchorsLate          uint64               `json:"anchors_late"`
		AnchorsFuture        uint64               `json:"anchors_future"`
		Overlap              ExchangeOverlap      `json:"overlap"`
		DebugHeights         []SealedHeightDetail `json:"sealed_heights"`
	}{
		DevshardID: v.DevshardID, Now: v.Now,
		Freshness: v.Freshness.Milliseconds(), IdleTimeout: v.IdleTimeout.Milliseconds(),
		AckDeadlineBlocks: v.AckDeadlineBlocks, GatewayTip: v.GatewayTip,
		Slots: v.Slots, Tips: v.Tips, Contacts: v.Contacts,
		CadenceEvents: v.CadenceEvents, CadenceCounts: v.CadenceCounts,
		AbandonedTurns: v.AbandonedTurns, SecondsSinceTurnover: v.SecondsSinceTurnover,
		PeerSeen: v.PeerSeen, SyncStates: v.SyncStates,
		AnchorsLastSealed: v.AnchorsLastSealed, AnchorsPerBlock: v.AnchorsPerBlock,
		TurnoversPerBlock: v.TurnoversPerBlock, BlocksWithoutAnchor: v.BlocksWithoutAnchor,
		AnchorsLate: v.AnchorsLate, AnchorsFuture: v.AnchorsFuture,
		Overlap: v.Overlap, DebugHeights: v.DebugHeights,
	})
}

type HistogramSnapshot struct {
	Count   uint64
	Sum     float64
	Buckets map[float64]uint64
}

func (h HistogramSnapshot) MarshalJSON() ([]byte, error) {
	type wire struct {
		Count   uint64            `json:"count"`
		Sum     float64           `json:"sum"`
		Buckets map[string]uint64 `json:"buckets,omitempty"`
	}
	w := wire{Count: h.Count, Sum: h.Sum}
	if len(h.Buckets) > 0 {
		w.Buckets = make(map[string]uint64, len(h.Buckets))
		for bound, n := range h.Buckets {
			w.Buckets[strconv.FormatFloat(bound, 'g', -1, 64)] = n
		}
	}
	return json.Marshal(w)
}

func PeerSeenBit(bits []byte, slot uint32) bool {
	i := int(slot / 8)
	if i >= len(bits) {
		return false
	}
	return bits[i]&(1<<(slot%8)) != 0
}

func PeerSeenPopcount(bits []byte, slotsNum uint32) int {
	n := 0
	for s := uint32(0); s < slotsNum; s++ {
		if PeerSeenBit(bits, s) {
			n++
		}
	}
	return n
}

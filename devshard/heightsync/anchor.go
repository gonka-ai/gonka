package heightsync

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"common/chainoracle/blocks"
)

const (
	AnchorProofType = "height-anchor-v1"
	defaultAnchorK  = uint64(10)
	defaultSlotsNum = uint64(1)
)

var (
	ErrNoOracle        = errors.New("heightsync: no block oracle configured")
	ErrNilOracleHeader = errors.New("heightsync: block oracle returned nil header")
	ErrInvalidConfig   = errors.New("heightsync: invalid scheduler config (K < SlotsNum)")
)

// See devshard/docs/height-sync-implementation.md#originator-fields-survive-carry-forward.
type HeightSyncSection struct {
	ChainID               string `json:"chain_id,omitempty"`
	ProofType             string `json:"proof_type,omitempty"`
	MainnetHeight         int64  `json:"mainnet_height,omitempty"`
	MainnetBlockHashHex   string `json:"mainnet_block_hash_hex,omitempty"`
	TimestampUnixMs       int64  `json:"timestamp_unix_ms,omitempty"`
	Direction             string `json:"direction,omitempty"`
	OriginatorSenderID    string `json:"originator_sender_id,omitempty"`
	OriginatorTimestampMs int64  `json:"originator_timestamp_unix_ms,omitempty"`
	SenderSignature       []byte `json:"sender_signature,omitempty"`
	TipStaleAfterMs       int64  `json:"tip_stale_after_ms,omitempty"`
}

type DecideHints struct {
	Nonce              uint64
	SessionStart       bool
	ForceAnchor        bool
	Escrow             *EscrowHeightSyncHints
	OriginatorSenderID string
	Recipient          string
	Propagator         LazyPropagator
	Direction          string
}

type LazyPropagator interface {
	ShouldPropagateTo(recipient string, h uint64) bool
}

// See devshard/docs/height-sync-implementation.md#sync-turn-windows.
type AnchorScheduler struct {
	mu       sync.Mutex
	k        uint64
	slotsNum uint64
	source   OracleSource
	now      func() time.Time
}

func NewAnchorScheduler(k, slots uint64, src OracleSource) (*AnchorScheduler, error) {
	if k == 0 {
		k = defaultAnchorK
	}
	if slots == 0 {
		slots = defaultSlotsNum
	}
	if k < slots {
		return nil, fmt.Errorf("%w: K=%d slots=%d", ErrInvalidConfig, k, slots)
	}
	return &AnchorScheduler{
		k:        k,
		slotsNum: slots,
		source:   src,
		now:      time.Now,
	}, nil
}

func NewAnchorSchedulerFromOracle(k, slots uint64, oracle blocks.BlockOracle) (*AnchorScheduler, error) {
	return NewAnchorScheduler(k, slots, NewLocalOracleSource(oracle))
}

func (s *AnchorScheduler) K() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.k
}

func (s *AnchorScheduler) SlotsNum() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slotsNum
}

func (s *AnchorScheduler) SourceKind() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	src := s.source
	s.mu.Unlock()
	return snapshotOracleForDecide(src, time.Now()).SourceKind
}

func MustNewAnchorScheduler(k, slots uint64, src OracleSource) *AnchorScheduler {
	s, err := NewAnchorScheduler(k, slots, src)
	if err != nil {
		panic(err)
	}
	return s
}

func MustNewAnchorSchedulerFromOracle(k, slots uint64, oracle blocks.BlockOracle) *AnchorScheduler {
	return MustNewAnchorScheduler(k, slots, NewLocalOracleSource(oracle))
}

// See devshard/docs/height-sync-implementation.md#omission-oracle-miss-and-error.
func (s *AnchorScheduler) Decide(ctx context.Context, h DecideHints) (*HeightSyncSection, error, bool) {
	s.mu.Lock()
	k, slots := s.k, s.slotsNum
	src := s.source
	nowFn := s.now
	s.mu.Unlock()
	if nowFn == nil {
		nowFn = time.Now
	}

	if h.Escrow != nil {
		if h.Escrow.TurnK != 0 {
			k = h.Escrow.TurnK
		}
		if h.Escrow.TurnSlots != 0 {
			slots = h.Escrow.TurnSlots
		}
	}
	syncTurn := NonceInSyncTurn(h.Nonce, k, slots, h.Escrow)
	cadenceEmit := shouldEmitAnchor(k, slots, h)
	lazyEmit := false
	if !cadenceEmit {
		lazyEmit = shouldLazyEmit(ctx, src, h)
	}
	if !cadenceEmit && !lazyEmit {
		logDecide(h, k, slots, cadenceEmit, lazyEmit, false, syncTurn, false, DecideEventOmitNotDue, OracleDecideSnapshot{}, nil)
		return nil, nil, false
	}

	forceOracle := h.ForceAnchor || inEscrowForcedWindow(h)
	now := nowFn()
	snap := snapshotOracleForDecide(src, now)

	if src == nil {
		if forceOracle {
			logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, true, DecideEventOmitNoSource, snap, ErrNoOracle)
			return nil, ErrNoOracle, true
		}
		logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, false, DecideEventOmitNoSource, snap, nil)
		return nil, nil, false
	}

	if src.Stale() {
		if sec, dErr, ok := tryStaleCachedTip(ctx, src, h, now, snap); ok {
			logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, false, DecideEventAnchorStale, snap, dErr)
			return sec, dErr, false
		}
		if forceOracle {
			logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, true, DecideEventOmitStale, snap, ErrNoOracle)
			return nil, ErrNoOracle, true
		}
		logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, true, DecideEventOmitStale, snap, nil)
		return nil, nil, true
	}

	sec, err := src.LatestSection(ctx)
	if err != nil {
		if forceOracle {
			wrapped := fmt.Errorf("latest section: %w", err)
			logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, true, DecideEventOmitLatestErr, snap, wrapped)
			return nil, wrapped, true
		}
		logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, true, DecideEventOmitLatestErr, snap, err)
		return nil, nil, true
	}
	if sec == nil {
		if forceOracle {
			logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, true, DecideEventOmitNilSection, snap, ErrNilOracleHeader)
			return nil, ErrNilOracleHeader, true
		}
		logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, true, DecideEventOmitNilSection, snap, nil)
		return nil, nil, true
	}

	nowMs := now.UnixMilli()
	out := *sec
	out.TimestampUnixMs = nowMs
	if id := h.OriginatorSenderID; id != "" {
		out.OriginatorSenderID = id
		out.OriginatorTimestampMs = nowMs
	}
	logDecide(h, k, slots, cadenceEmit, lazyEmit, forceOracle, syncTurn, false, DecideEventAnchor, snap, nil)
	return &out, nil, false
}

func inEscrowForcedWindow(h DecideHints) bool {
	if h.Escrow == nil || h.Escrow.ForcedEnd == 0 {
		return false
	}
	return h.Nonce >= h.Escrow.ForcedStart && h.Nonce <= h.Escrow.ForcedEnd
}

func (s *AnchorScheduler) shouldEmit(h DecideHints) bool {
	s.mu.Lock()
	k, slots := s.k, s.slotsNum
	s.mu.Unlock()
	if h.Escrow != nil {
		if h.Escrow.TurnK != 0 {
			k = h.Escrow.TurnK
		}
		if h.Escrow.TurnSlots != 0 {
			slots = h.Escrow.TurnSlots
		}
	}
	return shouldEmitAnchor(k, slots, h)
}

func shouldEmitAnchor(k, slots uint64, h DecideHints) bool {
	if inEscrowForcedWindow(h) || h.ForceAnchor || h.SessionStart {
		return true
	}
	if h.Nonce == 0 {
		return false
	}
	if h.Nonce <= slots {
		return true
	}
	if h.Nonce >= k && h.Nonce%k < slots {
		if h.Escrow != nil && h.Escrow.CadenceSwallowUntil != 0 {
			if h.Nonce > h.Escrow.SwallowFe && h.Nonce <= h.Escrow.CadenceSwallowUntil {
				return false
			}
		}
		return true
	}
	return false
}

func shouldLazyEmit(ctx context.Context, src OracleSource, h DecideHints) bool {
	if h.Recipient == "" || h.Propagator == nil {
		return false
	}
	if src == nil || src.Stale() {
		return false
	}
	sec, err := src.LatestSection(ctx)
	if err != nil || sec == nil || sec.MainnetHeight <= 0 {
		return false
	}
	return h.Propagator.ShouldPropagateTo(h.Recipient, uint64(sec.MainnetHeight))
}

func tryStaleCachedTip(ctx context.Context, src OracleSource, h DecideHints, now time.Time, snap OracleDecideSnapshot) (*HeightSyncSection, error, bool) {
	if src == nil || snap.NeverReceived {
		return nil, nil, false
	}
	sec, err := src.LatestSection(ctx)
	if err != nil || !IsAnchorSection(sec) {
		return nil, err, false
	}
	out := *sec
	out.TimestampUnixMs = now.UnixMilli()
	if snap.LastRecvAgeMs > 0 {
		out.TipStaleAfterMs = snap.LastRecvAgeMs
	}
	if id := h.OriginatorSenderID; id != "" {
		out.OriginatorSenderID = id
		out.OriginatorTimestampMs = out.TimestampUnixMs
	}
	return &out, nil, true
}

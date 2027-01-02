package observer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"common/chainoracle/blocks"
	"devshard/signing"
)

type MockValidator struct {
	Signer  *signing.Secp256k1Signer
	Address []byte
	Power   int64
}

type MockConfig struct {
	ChainID            string
	Validators         []MockValidator
	BlockInterval      time.Duration
	BlockIntervalDelta time.Duration
	Seed               int64
	Start              time.Time
	InitialHeight      int64
}

// See devshard/docs/chainoracle.md#mock-chain.
type Mock struct {
	cfg          MockConfig
	totalPower   int64
	maxDropPower int64

	mu      sync.RWMutex
	latest  *blocks.Header
	history map[int64]*blocks.Header
	subs    map[int]*subscription
	nextSub int
	closed  bool
}

const subBufSize = 16

type subscription struct {
	ch     chan *blocks.Header
	from   int64
	cancel context.CancelFunc
	live   bool
}

func NewMock(cfg MockConfig) (*Mock, error) {
	if cfg.ChainID == "" {
		return nil, errors.New("mock observer: empty chain id")
	}
	if len(cfg.Validators) == 0 {
		return nil, errors.New("mock observer: at least one validator is required")
	}
	var total int64
	seen := make(map[string]struct{}, len(cfg.Validators))
	validators := make([]MockValidator, len(cfg.Validators))
	for i, v := range cfg.Validators {
		if v.Signer == nil {
			return nil, fmt.Errorf("mock observer: validator[%d] has nil signer", i)
		}
		if len(v.Address) != 20 {
			return nil, fmt.Errorf("mock observer: validator[%d] address must be 20 bytes, got %d",
				i, len(v.Address))
		}
		if v.Power <= 0 {
			return nil, fmt.Errorf("mock observer: validator[%d] power must be > 0", i)
		}
		key := string(v.Address)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("mock observer: validator[%d] duplicate address %x", i, v.Address)
		}
		seen[key] = struct{}{}
		validators[i] = MockValidator{
			Signer:  v.Signer,
			Address: append([]byte(nil), v.Address...),
			Power:   v.Power,
		}
		total += v.Power
	}
	cfg.Validators = validators

	if cfg.BlockInterval <= 0 {
		cfg.BlockInterval = time.Second
	}
	if cfg.BlockIntervalDelta < 0 {
		cfg.BlockIntervalDelta = 0
	}
	if cfg.InitialHeight <= 0 {
		cfg.InitialHeight = 1
	}
	if cfg.Start.IsZero() {
		cfg.Start = time.Unix(0, 0).UTC()
	} else {
		cfg.Start = cfg.Start.UTC()
	}

	maxDropPower := (total - 1) / 4
	if maxDropPower < 0 {
		maxDropPower = 0
	}

	return &Mock{
		cfg:          cfg,
		totalPower:   total,
		maxDropPower: maxDropPower,
		history:      make(map[int64]*blocks.Header),
		subs:         make(map[int]*subscription),
	}, nil
}

func (m *Mock) Run(ctx context.Context) error {
	if _, err := m.AdvanceOne(); err != nil {
		return err
	}
	nextHeight := m.cfg.InitialHeight + 1
	for {
		wait := m.intervalForHeight(nextHeight)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			m.close()
			return ctx.Err()
		case <-timer.C:
			if _, err := m.AdvanceOne(); err != nil {
				return err
			}
			nextHeight++
		}
	}
}

func (m *Mock) AdvanceOne() (*blocks.Header, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.advanceLocked()
}

func (m *Mock) advanceLocked() (*blocks.Header, error) {
	var height int64
	var t time.Time
	if m.latest == nil {
		height = m.cfg.InitialHeight
		t = m.cfg.Start
	} else {
		height = m.latest.Height + 1
		t = m.latest.Time.Add(m.intervalForHeight(height))
	}

	h := &blocks.Header{
		Height:             height,
		Time:               t,
		ChainID:            m.cfg.ChainID,
		BlockHash:          m.deriveHash("block", height),
		AppHash:            m.deriveHash("app", height),
		ValidatorsHash:     m.deriveHash("validators", height),
		NextValidatorsHash: m.deriveHash("next_validators", height+1),
	}
	sigs, err := m.signCommit(h, height, t)
	if err != nil {
		return nil, err
	}
	h.Commit = blocks.Commit{
		Height:     height,
		Round:      0,
		BlockID:    h.BlockHash,
		Signatures: sigs,
	}

	m.latest = h
	m.history[height] = h
	m.fanoutLocked(h)
	return h, nil
}

func (m *Mock) intervalForHeight(height int64) time.Duration {
	base := m.cfg.BlockInterval
	delta := m.cfg.BlockIntervalDelta
	if delta <= 0 {
		return base
	}

	deltaNs := delta.Nanoseconds()
	if deltaNs <= 0 {
		return base
	}

	var seedBuf [16]byte
	binary.BigEndian.PutUint64(seedBuf[:8], uint64(m.cfg.Seed)^0x9e3779b97f4a7c15)
	binary.BigEndian.PutUint64(seedBuf[8:], uint64(height))
	state := sha256.Sum256(append([]byte("mock-interval-jitter:"), seedBuf[:]...))

	span := uint64(2*deltaNs + 1)
	j := int64(binary.BigEndian.Uint64(state[:8])%span) - deltaNs
	d := base + time.Duration(j)
	if d <= 0 {
		return time.Millisecond
	}
	return d
}

func (m *Mock) signCommit(h *blocks.Header, height int64, t time.Time) ([]blocks.CommitSig, error) {
	canonical := blocks.CanonicalHeaderBytes(h)
	dropped := m.pickDropSet(height)

	sigs := make([]blocks.CommitSig, 0, len(m.cfg.Validators))
	for i, v := range m.cfg.Validators {
		if _, skip := dropped[i]; skip {
			continue
		}
		sig, err := v.Signer.Sign(canonical)
		if err != nil {
			return nil, fmt.Errorf("mock observer: sign with validator[%d]: %w", i, err)
		}
		sigs = append(sigs, blocks.CommitSig{
			ValidatorAddress: append([]byte(nil), v.Address...),
			Timestamp:        t,
			Signature:        sig,
		})
	}
	if len(sigs) == 0 {
		return nil, errors.New("mock observer: no validators left to sign")
	}
	return sigs, nil
}

func (m *Mock) pickDropSet(height int64) map[int]struct{} {
	if m.maxDropPower == 0 || len(m.cfg.Validators) <= 1 {
		return nil
	}

	var seedBuf [16]byte
	binary.BigEndian.PutUint64(seedBuf[:8], uint64(m.cfg.Seed))
	binary.BigEndian.PutUint64(seedBuf[8:], uint64(height))
	state := sha256.Sum256(append([]byte("mock-drop:"), seedBuf[:]...))

	budget := int64(state[0]) % (m.maxDropPower + 1)
	if budget == 0 {
		return nil
	}

	n := len(m.cfg.Validators)
	perm := make([]int, n)
	for i := range perm {
		perm[i] = i
	}
	rng := state
	for i := n - 1; i > 0; i-- {
		k := int(binary.BigEndian.Uint32(rng[:4])) % (i + 1)
		if k < 0 {
			k += i + 1
		}
		perm[i], perm[k] = perm[k], perm[i]
		rng = sha256.Sum256(rng[:])
	}

	dropped := make(map[int]struct{})
	consumed := int64(0)
	for _, idx := range perm {
		p := m.cfg.Validators[idx].Power
		if consumed+p > budget {
			continue
		}
		dropped[idx] = struct{}{}
		consumed += p
		if consumed == budget {
			break
		}
	}
	return dropped
}

func (m *Mock) Validators() []MockValidator {
	out := make([]MockValidator, len(m.cfg.Validators))
	for i, v := range m.cfg.Validators {
		out[i] = MockValidator{
			Signer:  v.Signer,
			Address: append([]byte(nil), v.Address...),
			Power:   v.Power,
		}
	}
	return out
}

func (m *Mock) TotalPower() int64 { return m.totalPower }

func (m *Mock) deriveHash(tag string, height int64) []byte {
	var hb [8]byte
	binary.BigEndian.PutUint64(hb[:], uint64(height))
	buf := make([]byte, 0, len(tag)+32+8)
	buf = append(buf, tag...)
	buf = append(buf, ':')
	buf = append(buf, strconv.FormatInt(m.cfg.Seed, 10)...)
	buf = append(buf, ':')
	buf = append(buf, hb[:]...)
	sum := sha256.Sum256(buf)
	return sum[:]
}

func (m *Mock) Latest(_ context.Context) (*blocks.Header, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.latest == nil {
		return nil, fmt.Errorf("%w: no headers produced yet", blocks.ErrHeaderNotFound)
	}
	return cloneHeader(m.latest), nil
}

func (m *Mock) At(_ context.Context, height int64) (*blocks.Header, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	h, ok := m.history[height]
	if !ok {
		return nil, fmt.Errorf("%w: no header at height %d", blocks.ErrHeaderNotFound, height)
	}
	return cloneHeader(h), nil
}

func (m *Mock) Prove(_ context.Context, path string, height int64) (*blocks.Proof, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	h, ok := m.history[height]
	if !ok {
		return nil, fmt.Errorf("%w: no header at height %d for proof", blocks.ErrHeaderNotFound, height)
	}
	var hb [8]byte
	binary.BigEndian.PutUint64(hb[:], uint64(height))
	op := sha256.Sum256(append([]byte(path+":"), hb[:]...))
	return &blocks.Proof{
		Path:  path,
		Value: append([]byte(nil), h.AppHash...),
		Ops:   [][]byte{append([]byte(nil), op[:]...)},
	}, nil
}

func (m *Mock) Subscribe(ctx context.Context, fromHeight int64) (<-chan *blocks.Header, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("mock observer: closed")
	}
	subCtx, cancel := context.WithCancel(ctx)
	sub := &subscription{
		ch:     make(chan *blocks.Header, subBufSize),
		from:   fromHeight,
		cancel: cancel,
	}
	id := m.nextSub
	m.nextSub++
	m.subs[id] = sub

	replay := m.snapshotFromLocked(fromHeight)
	m.mu.Unlock()

	go func() {
		defer m.finishSub(id, sub)

		lastSent := fromHeight - 1
		for _, h := range replay {
			if !trySendHeader(subCtx, sub.ch, h) {
				return
			}
			lastSent = h.Height
		}
		if !m.catchUpAndGoLive(subCtx, id, lastSent) {
			return
		}
		<-subCtx.Done()
	}()
	return sub.ch, nil
}

func (m *Mock) snapshotFromLocked(fromHeight int64) []*blocks.Header {
	replay := make([]*blocks.Header, 0)
	if m.latest == nil {
		return replay
	}
	lo := fromHeight
	if lo < m.cfg.InitialHeight {
		lo = m.cfg.InitialHeight
	}
	for h := lo; h <= m.latest.Height; h++ {
		if v, ok := m.history[h]; ok {
			replay = append(replay, cloneHeader(v))
		}
	}
	return replay
}

// See devshard/docs/chainoracle.md#mock-chain.
func (m *Mock) catchUpAndGoLive(ctx context.Context, id int, lastSent int64) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		default:
		}

		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return false
		}
		sub, ok := m.subs[id]
		if !ok {
			m.mu.Unlock()
			return false
		}
		gap := m.headersAfterLocked(lastSent, sub.from)
		if len(gap) == 0 {
			sub.live = true
			m.mu.Unlock()
			return true
		}
		ch := sub.ch
		m.mu.Unlock()

		for _, h := range gap {
			if !trySendHeader(ctx, ch, h) {
				return false
			}
			lastSent = h.Height
		}
	}
}

func (m *Mock) headersAfterLocked(after, from int64) []*blocks.Header {
	if m.latest == nil {
		return nil
	}
	lo := after + 1
	if lo < from {
		lo = from
	}
	if lo < m.cfg.InitialHeight {
		lo = m.cfg.InitialHeight
	}
	out := make([]*blocks.Header, 0)
	for h := lo; h <= m.latest.Height; h++ {
		if v, ok := m.history[h]; ok {
			out = append(out, cloneHeader(v))
		}
	}
	return out
}

func trySendHeader(ctx context.Context, ch chan *blocks.Header, h *blocks.Header) bool {
	select {
	case <-ctx.Done():
		return false
	case ch <- h:
		return true
	default:
		return false
	}
}

// See devshard/docs/chainoracle.md#mock-chain.
func (m *Mock) finishSub(id int, sub *subscription) {
	m.mu.Lock()
	delete(m.subs, id)
	m.mu.Unlock()
	sub.cancel()
	close(sub.ch)
}

func (m *Mock) fanoutLocked(h *blocks.Header) {
	for id, sub := range m.subs {
		if !sub.live || h.Height < sub.from {
			continue
		}
		cp := cloneHeader(h)
		select {
		case sub.ch <- cp:
		default:
			delete(m.subs, id)
			sub.cancel()
		}
	}
}

func (m *Mock) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	for id, sub := range m.subs {
		delete(m.subs, id)
		sub.cancel()
	}
}

func cloneHeader(h *blocks.Header) *blocks.Header {
	if h == nil {
		return nil
	}
	cp := *h
	cp.BlockHash = append([]byte(nil), h.BlockHash...)
	cp.AppHash = append([]byte(nil), h.AppHash...)
	cp.ValidatorsHash = append([]byte(nil), h.ValidatorsHash...)
	cp.NextValidatorsHash = append([]byte(nil), h.NextValidatorsHash...)
	cp.Commit = blocks.Commit{
		Height:     h.Commit.Height,
		Round:      h.Commit.Round,
		BlockID:    append([]byte(nil), h.Commit.BlockID...),
		Signatures: make([]blocks.CommitSig, len(h.Commit.Signatures)),
	}
	for i, s := range h.Commit.Signatures {
		cp.Commit.Signatures[i] = blocks.CommitSig{
			ValidatorAddress: append([]byte(nil), s.ValidatorAddress...),
			Timestamp:        s.Timestamp,
			Signature:        append([]byte(nil), s.Signature...),
		}
	}
	return &cp
}

var _ blocks.BlockOracle = (*Mock)(nil)

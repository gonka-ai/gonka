package main

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"devshard/bridge"
	devshardbridge "devshard/cmd/devshardd/bridge"
	devshardstorage "devshard/storage"
)

const (
	// See devshard/docs/devshardd.md#reset-sweep.
	rehydrateEscrowCheckTimeout = 5 * time.Second
	rehydrateSweepBudget        = 30 * time.Second
	rehydrateMinInterval        = time.Minute
)

// See devshard/docs/devshardd.md#host-event-warm-up.
type escrowWarmSink struct {
	bridge    bridge.MainnetBridge
	store     devshardstorage.Storage
	log       *slog.Logger
	onSettled func(escrowID string) error
	localAddr string
	warmKeys  *bridge.WarmKeyLogCopy

	mu            sync.Mutex
	lastRehydrate time.Time
}

func newEscrowWarmSink(b bridge.MainnetBridge, store devshardstorage.Storage, log *slog.Logger, onSettled func(string) error, localAddr string) *escrowWarmSink {
	if log == nil {
		log = slog.Default()
	}
	return &escrowWarmSink{bridge: b, store: store, log: log, onSettled: onSettled, localAddr: localAddr}
}

func (s *escrowWarmSink) withWarmKeys(cp *bridge.WarmKeyLogCopy) *escrowWarmSink {
	s.warmKeys = cp
	return s
}

func (s *escrowWarmSink) OnWarmKeyEvent(entry bridge.WarmKeyEntry) error {
	if s.warmKeys == nil {
		return nil
	}
	s.warmKeys.Apply(entry)
	return nil
}

func (s *escrowWarmSink) WarmEscrow(escrowID string) error {
	info, err := s.bridge.GetEscrow(escrowID)
	if err != nil {
		return fmt.Errorf("warm escrow %s: %w", escrowID, err)
	}
	return s.WarmFromInfo(info)
}

func (s *escrowWarmSink) WarmFromInfo(info *bridge.EscrowInfo) error {
	if info == nil {
		return fmt.Errorf("warm escrow: nil info")
	}
	if info.Settled {
		s.log.Debug("hostevents: skipping warm of settled escrow", "escrow_id", info.EscrowID)
		return s.OnEscrowSettled(info.EscrowID)
	}
	row := devshardbridge.EscrowCacheFromInfo(info)
	if slotContains(info.Slots, s.localAddr) {
		row.SlotURLs = s.slotURLs(info.Slots)
	}
	if err := s.store.PutEscrowCache(row); err != nil {
		return fmt.Errorf("cache escrow %s: %w", info.EscrowID, err)
	}
	s.log.Debug("hostevents: warmed escrow into cache", "escrow_id", info.EscrowID, "epoch_id", info.EpochID, "slot_urls", len(row.SlotURLs))
	return nil
}

func (s *escrowWarmSink) slotURLs(slots []string) map[string]string {
	if s.bridge == nil || len(slots) == 0 {
		return nil
	}
	out := make(map[string]string, len(slots))
	for _, addr := range slots {
		info, err := s.bridge.GetHostInfo(addr)
		if err != nil {
			s.log.Debug("hostevents: GetHostInfo during warm", "address", addr, "error", err)
			continue
		}
		if info == nil {
			continue
		}
		url := strings.TrimSpace(info.URL)
		if url == "" {
			continue
		}
		out[addr] = url
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func slotContains(slots []string, addr string) bool {
	if addr == "" {
		return false
	}
	for _, slot := range slots {
		if slot == addr {
			return true
		}
	}
	return false
}

func (s *escrowWarmSink) OnEscrowSettled(escrowID string) error {
	if err := s.store.DeleteEscrowCache(escrowID); err != nil {
		return fmt.Errorf("drop escrow cache %s: %w", escrowID, err)
	}
	s.log.Debug("hostevents: dropped settled escrow from cache", "escrow_id", escrowID)
	if s.onSettled == nil {
		return nil
	}
	if err := s.onSettled(escrowID); err != nil {
		return fmt.Errorf("finalize settled escrow %s: %w", escrowID, err)
	}
	return nil
}

// See devshard/docs/devshardd.md#reset-sweep.
func (s *escrowWarmSink) RehydrateOpenEscrows() {
	if s.warmKeys != nil {
		s.warmKeys.Reset()
	}
	if s.store == nil {
		return
	}
	if skip, since := s.throttleRehydrate(); skip {
		s.log.Debug("hostevents: skipping rehydrate sweep, ran recently", "since", since)
		return
	}

	active, err := s.store.ListActiveSessions()
	if err != nil {
		s.log.Warn("hostevents: rehydrate could not list active sessions", "error", err)
		s.clearRehydrateThrottle()
		return
	}

	deadline := time.Now().Add(rehydrateSweepBudget)
	var checked, finalized int
	complete := true
	for _, sess := range active {
		if time.Now().After(deadline) {
			s.log.Warn("hostevents: rehydrate budget exhausted, remaining escrows deferred",
				"checked", checked, "total", len(active))
			complete = false
			break
		}
		checked++
		settled, err := bridge.SettledWithin(s.bridge, sess.EscrowID, rehydrateEscrowCheckTimeout)
		if err != nil {
			s.log.Warn("hostevents: rehydrate settled-check failed, leaving session active",
				"escrow_id", sess.EscrowID, "error", err)
			complete = false
			continue
		}
		if !settled {
			continue
		}
		if err := s.OnEscrowSettled(sess.EscrowID); err != nil {
			s.log.Error("hostevents: rehydrate failed to finalize settled escrow",
				"escrow_id", sess.EscrowID, "error", err)
			complete = false
			continue
		}
		finalized++
		s.log.Info("hostevents: rehydrate finalized escrow settled during the event gap",
			"escrow_id", sess.EscrowID)
	}

	if !complete {
		s.clearRehydrateThrottle()
	}
	s.log.Info("hostevents: rehydrate sweep complete",
		"active", len(active), "checked", checked, "finalized", finalized, "complete", complete)
}

func (s *escrowWarmSink) throttleRehydrate() (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if !s.lastRehydrate.IsZero() {
		if since := now.Sub(s.lastRehydrate); since < rehydrateMinInterval {
			return true, since
		}
	}
	s.lastRehydrate = now
	return false, 0
}

func (s *escrowWarmSink) clearRehydrateThrottle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRehydrate = time.Time{}
}

package heightsync

import (
	"fmt"
	"sync/atomic"
	"time"

	commrc "common/runtimeconfig"
)

const (
	DefaultHeartbeatInterval    = 24 * time.Second
	DefaultTurnTimeoutMultiple  = 2
	DefaultTurnTimeout          = DefaultTurnTimeoutMultiple * DefaultHeartbeatInterval
	DefaultIdleMultiple         = 4
	DefaultHeartbeatIdleTimeout = DefaultIdleMultiple * DefaultHeartbeatInterval

	MinAckDeadlineBlocks uint64 = 1

	DefaultSyncDeltaBlocks uint64 = 2

	HostRaiseRejectBlocks uint64 = 10

	DefaultBlockTime = time.Second

	DefaultRepairStagger = time.Second

	StampTimeRaiseDelta = 45 * time.Second
	StampFutureSkew     = 30 * time.Second
)

// See devshard/docs/height-sync-implementation.md#heartbeat-configuration.
type HeartbeatConfig struct {
	Interval    time.Duration
	TurnTimeout time.Duration
	IdleTimeout time.Duration
	BlockTime   time.Duration

	AckDeadlineBlocks uint64
	DeltaBlocks       uint64
}

func (c HeartbeatConfig) TurnoverBudget() time.Duration {
	c = c.withDefaults()
	return c.Interval + c.TurnTimeout
}

func (c HeartbeatConfig) AckWindow() time.Duration {
	c = c.withDefaults()
	return time.Duration(c.AckDeadlineBlocks) * c.BlockTime
}

func AckDeadlineBlocksFor(budget, blockTime time.Duration) uint64 {
	if blockTime <= 0 {
		blockTime = DefaultBlockTime
	}
	if budget <= 0 {
		return MinAckDeadlineBlocks
	}
	blocks := uint64((budget+blockTime-1)/blockTime) + 1
	if blocks < MinAckDeadlineBlocks {
		return MinAckDeadlineBlocks
	}
	return blocks
}

type RepairConfig struct {
	Stagger            time.Duration
	MaxProbesPerWindow int
}

func FleetCompat() string {
	cfg := DefaultHeartbeatConfig()
	return fmt.Sprintf("d_ack=%d,f=%dms,lease=instance_id", cfg.AckDeadlineBlocks, DefaultOriginatorFreshness.Milliseconds())
}

func DefaultHeartbeatConfig() HeartbeatConfig {
	return HeartbeatConfig{}.withDefaults()
}

func DefaultRepairConfig() RepairConfig {
	return RepairConfig{Stagger: DefaultRepairStagger}
}

func (c HeartbeatConfig) withDefaults() HeartbeatConfig {
	intervalSet := c.Interval > 0
	if c.Interval <= 0 {
		c.Interval = DefaultHeartbeatInterval
	}
	if c.TurnTimeout <= 0 {
		if intervalSet {
			c.TurnTimeout = DefaultTurnTimeoutMultiple * c.Interval
		} else {
			c.TurnTimeout = DefaultTurnTimeout
		}
	}
	if c.IdleTimeout <= 0 {
		if intervalSet {
			c.IdleTimeout = DefaultIdleMultiple * c.Interval
		} else {
			c.IdleTimeout = DefaultHeartbeatIdleTimeout
		}
	}
	if c.BlockTime <= 0 {
		c.BlockTime = DefaultBlockTime
	}
	if c.AckDeadlineBlocks == 0 {
		c.AckDeadlineBlocks = AckDeadlineBlocksFor(c.Interval+c.TurnTimeout, c.BlockTime)
	}
	if c.DeltaBlocks == 0 {
		c.DeltaBlocks = DefaultSyncDeltaBlocks
	}
	return c
}

func (c RepairConfig) withDefaults() RepairConfig {
	if c.Stagger <= 0 {
		c.Stagger = DefaultRepairStagger
	}
	return c
}

func (c HeartbeatConfig) Validate(freshness time.Duration) error {
	c = c.withDefaults()
	budget := c.TurnoverBudget()
	if window := c.AckWindow(); window < budget {
		return fmt.Errorf("heightsync: ack window D_ack*BlockTime=%d*%s=%s must be ≥ Interval+TurnTimeout=%s",
			c.AckDeadlineBlocks, c.BlockTime, window, budget)
	}
	if c.IdleTimeout <= budget {
		return fmt.Errorf("heightsync: T_idle=%s must be > Interval+TurnTimeout=%s",
			c.IdleTimeout, budget)
	}
	if freshness <= 0 {
		freshness = DefaultOriginatorFreshness
	}
	if 2*c.Interval > freshness {
		return fmt.Errorf("heightsync: 2*Interval=%s must be ≤ F=%s", 2*c.Interval, freshness)
	}
	return nil
}

type OverlayResult struct {
	Config  HeartbeatConfig
	Clamped bool
	Reason  string
}

var (
	overlayClampCount  atomic.Uint64
	overlayClampReason atomic.Value
)

func OverlayClampCount() uint64 { return overlayClampCount.Load() }

func LastOverlayClampReason() string {
	v, _ := overlayClampReason.Load().(string)
	return v
}

func HeartbeatConfigFromSnapshot(snap commrc.Snapshot) HeartbeatConfig {
	return OverlayHeartbeatConfig(snap).Config
}

func OverlayHeartbeatConfig(snap commrc.Snapshot) OverlayResult {
	compiled := DefaultHeartbeatConfig()
	cfg := HeartbeatConfig{
		AckDeadlineBlocks: compiled.AckDeadlineBlocks,
		DeltaBlocks:       compiled.DeltaBlocks,
		BlockTime:         compiled.BlockTime,
	}
	if ms := snap.HeightSync.IntervalMs; ms > 0 {
		cfg.Interval = time.Duration(ms) * time.Millisecond
	}
	if ms := snap.HeightSync.TurnTimeoutMs; ms > 0 {
		cfg.TurnTimeout = time.Duration(ms) * time.Millisecond
	}
	if ms := snap.HeightSync.IdleTimeoutMs; ms > 0 {
		cfg.IdleTimeout = time.Duration(ms) * time.Millisecond
	}
	cfg = cfg.withDefaults()
	if err := cfg.Validate(DefaultOriginatorFreshness); err != nil {
		overlayClampCount.Add(1)
		overlayClampReason.Store(err.Error())
		noteOverlayClamped()
		return OverlayResult{Config: compiled, Clamped: true, Reason: err.Error()}
	}
	return OverlayResult{Config: cfg}
}

func RepairConfigFromSnapshot(snap commrc.Snapshot) RepairConfig {
	cfg := DefaultRepairConfig()
	if snap.HeightSync.ProbeStaggerMs > 0 {
		cfg.Stagger = time.Duration(snap.HeightSync.ProbeStaggerMs) * time.Millisecond
	}
	if snap.HeightSync.MaxProbesPerWindow > 0 {
		cfg.MaxProbesPerWindow = int(snap.HeightSync.MaxProbesPerWindow)
	}
	return cfg
}

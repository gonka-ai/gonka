package scheduler

import (
	"fmt"
	"math"
	"sync/atomic"
	"testing"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
)

type hostWeights struct {
	byEscrow map[string]map[string]float64
}

func (h hostWeights) EscrowWeight(escrowID, _ string) float64 {
	var sum float64
	for _, weight := range h.byEscrow[escrowID] {
		sum += weight
	}
	return sum
}

func (h hostWeights) DiscountedEscrowWeight(escrowID, _ string, discount func(participant string) float64) float64 {
	var sum float64
	for host, weight := range h.byEscrow[escrowID] {
		sum += weight * discount(host)
	}
	return sum
}

type sharingRig struct {
	scheduler *Scheduler
	holder    *config.Holder
	lookups   *atomic.Int64
}

func newSharingRig(t *testing.T, sharing bool, discounts map[string]float64, candidates ...candidate) sharingRig {
	t.Helper()
	scheduler, _, _ := newScheduler(candidates...)
	hosts := hostWeights{byEscrow: map[string]map[string]float64{}}
	for _, entry := range candidates {
		hosts.byEscrow[entry.id] = map[string]float64{"host-" + entry.id: entry.weight}
	}
	scheduler.capacity = hosts
	configuration := config.Defaults()
	configuration.Peer.LoadSharingEnabled = sharing
	holder := config.NewHolder(&configuration)
	scheduler.settings = holder
	lookups := new(atomic.Int64)
	scheduler.peerDiscount = func(participant, _ string) float64 {
		lookups.Add(1)
		if discount, known := discounts[participant]; known {
			return discount
		}
		return 1
	}
	return sharingRig{scheduler: scheduler, holder: holder, lookups: lookups}
}

func (r sharingRig) setSharing(sharing bool) {
	next := *r.holder.Load()
	next.Peer.LoadSharingEnabled = sharing
	r.holder.Swap(&next)
}

func (r sharingRig) pick(t *testing.T) string {
	t.Helper()
	picked, err := pickWith(r.scheduler, RequestProfile{Model: modelA}, chain.PhaseSnapshot{})
	if err != nil {
		t.Fatalf("pickEscrow: %v", err)
	}
	return picked.ID
}

// Test flow:
//  1. Build two escrows that tie on burns, the first the lighter by load ratio, with peers loading the first one's host down to a 0.25 discount.
//  2. Pick with the switch off and assert the first escrow wins and the discount was never read.
//  3. Pick with the switch on and assert the second escrow wins, since the first one's score is discounted to 3/(10*0.25) against 4/10.
func TestSharedLoadReordersEscrowsOnlyWhileSwitchedOn(t *testing.T) {
	t.Parallel()
	candidates := []candidate{{id: "escrow-1", activeUsers: 3, weight: 10}, {id: "escrow-2", activeUsers: 4, weight: 10}}
	discounts := map[string]float64{"host-escrow-1": 0.25}

	off := newSharingRig(t, false, discounts, candidates...)
	if got := off.pick(t); got != "escrow-1" {
		t.Fatalf("picked %q with the switch off, want escrow-1, the lighter one", got)
	}
	if reads := off.lookups.Load(); reads != 0 {
		t.Fatalf("the discount was read %d times with the switch off, want none", reads)
	}

	on := newSharingRig(t, true, discounts, candidates...)
	if got := on.pick(t); got != "escrow-2" {
		t.Fatalf("picked %q with the switch on, want escrow-2, the one peers leave alone", got)
	}
}

// Test flow:
//  1. Build a scheduler with no peer discount at all and one with the switch off and a discount that would reorder every pair.
//  2. For every combination of two escrows' active users and weights on a grid, pick on both.
//  3. Assert the two schedulers pick the same escrow each time and the switched-off one never read the discount.
func TestSwitchedOffRoutingMatchesTheBaseBehaviour(t *testing.T) {
	t.Parallel()
	discounts := map[string]float64{"host-escrow-1": 0.25, "host-escrow-2": 0.5}
	for usersOne := range 6 {
		for usersTwo := range 6 {
			for _, weightTwo := range []float64{4, 10, 25} {
				candidates := []candidate{{id: "escrow-1", activeUsers: usersOne, weight: 10}, {id: "escrow-2", activeUsers: usersTwo, weight: weightTwo}}
				base := newSharingRig(t, false, discounts, candidates...)
				base.scheduler.peerDiscount = nil
				off := newSharingRig(t, false, discounts, candidates...)
				if got, want := off.pick(t), base.pick(t); got != want {
					t.Fatalf("users %d/%d weight %v: switched off picked %q, base picked %q", usersOne, usersTwo, weightTwo, got, want)
				}
				if reads := off.lookups.Load(); reads != 0 {
					t.Fatalf("users %d/%d weight %v: the discount was read %d times with the switch off", usersOne, usersTwo, weightTwo, reads)
				}
			}
		}
	}
}

// Test flow:
//  1. Build two escrows and a discount that makes the second the better pick when sharing is on.
//  2. Pick with the switch off, then flip it on through the config holder, pick again, flip it off and pick a third time.
//  3. Assert the choices are escrow-1, escrow-2, escrow-1 with no rebuild of the scheduler, each following the switch at the next pick.
func TestFlippingTheSwitchChangesTheNextPickAndRevertsIt(t *testing.T) {
	t.Parallel()
	rig := newSharingRig(t, false, map[string]float64{"host-escrow-1": 0.25},
		candidate{id: "escrow-1", activeUsers: 3, weight: 10}, candidate{id: "escrow-2", activeUsers: 4, weight: 10})

	got := make([]string, 0, 3)
	got = append(got, rig.pick(t))
	rig.setSharing(true)
	got = append(got, rig.pick(t))
	rig.setSharing(false)
	got = append(got, rig.pick(t))

	if want := []string{"escrow-1", "escrow-2", "escrow-1"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("picks across off, on, off = %v, want %v", got, want)
	}
}

// Test flow:
//  1. Build one escrow whose only host the peers have discounted, with the switch on.
//  2. Pick for the floor discount, then for NaN, zero, negative, above-one and infinite discounts.
//  3. Assert every pick still returns the escrow, so a discount never leaves a request without one that base would serve.
func TestADiscountNeverRefusesTheOnlyEscrow(t *testing.T) {
	t.Parallel()
	for _, discount := range []float64{0.25, math.NaN(), 0, -1, 7, math.Inf(1)} {
		rig := newSharingRig(t, true, map[string]float64{"host-escrow-1": discount}, candidate{id: "escrow-1", activeUsers: 5, weight: 10})
		if got := rig.pick(t); got != "escrow-1" {
			t.Fatalf("discount %v: picked %q, want the only escrow", discount, got)
		}
	}
}

// Test flow:
//  1. Build two escrows where the first is the base choice, and a peer value above one, infinite or NaN for the second's host, with the switch on.
//  2. Pick for each value.
//  3. Assert the first escrow is still picked, so a value that is no discount never pulls traffic towards a host.
func TestAValueAboveOneNeverBoostsAHost(t *testing.T) {
	t.Parallel()
	for _, value := range []float64{7, math.Inf(1), math.NaN()} {
		rig := newSharingRig(t, true, map[string]float64{"host-escrow-2": value},
			candidate{id: "escrow-1", activeUsers: 3, weight: 10}, candidate{id: "escrow-2", activeUsers: 4, weight: 10})
		if got := rig.pick(t); got != "escrow-1" {
			t.Fatalf("value %v: picked %q, want escrow-1, the base choice", value, got)
		}
	}
}

// Test flow:
//  1. Build three escrows served by one shared host and a switch that is on.
//  2. Pick once.
//  3. Assert the host's discount was read once, not once per escrow.
func TestOneHostIsReadOncePerPick(t *testing.T) {
	t.Parallel()
	rig := newSharingRig(t, true, map[string]float64{"shared": 0.5},
		candidate{id: "escrow-1", activeUsers: 1, weight: 10}, candidate{id: "escrow-2", activeUsers: 2, weight: 10}, candidate{id: "escrow-3", activeUsers: 3, weight: 10})
	rig.scheduler.capacity = hostWeights{byEscrow: map[string]map[string]float64{
		"escrow-1": {"shared": 10}, "escrow-2": {"shared": 10}, "escrow-3": {"shared": 10},
	}}

	rig.pick(t)

	if reads := rig.lookups.Load(); reads != 1 {
		t.Fatalf("the shared host's discount was read %d times in one pick, want 1", reads)
	}
}

// Test flow:
//  1. Build two escrows and a discount that would reorder them, with the switch on.
//  2. Pin a request to the heavier escrow and pick.
//  3. Assert the pinned escrow is returned and the discount was never read.
func TestAPinnedRequestNeverReadsTheDiscount(t *testing.T) {
	t.Parallel()
	rig := newSharingRig(t, true, map[string]float64{"host-escrow-2": 0.25},
		candidate{id: "escrow-1", activeUsers: 1, weight: 10}, candidate{id: "escrow-2", activeUsers: 9, weight: 10})

	picked, err := pickWith(rig.scheduler, RequestProfile{Model: modelA, Escrow: "escrow-2"}, chain.PhaseSnapshot{})
	if err != nil {
		t.Fatalf("pickEscrow: %v", err)
	}
	if picked.ID != "escrow-2" {
		t.Fatalf("picked %q, want the pinned escrow-2", picked.ID)
	}
	if reads := rig.lookups.Load(); reads != 0 {
		t.Fatalf("the discount was read %d times for a pinned request, want none", reads)
	}
}

// Test flow:
//  1. Build a scheduler with sharing on but no peer channel, so no discount func.
//  2. Pick.
//  3. Assert the base choice is returned without a panic.
func TestSharingWithoutAChannelRoutesAsBase(t *testing.T) {
	t.Parallel()
	rig := newSharingRig(t, true, nil, candidate{id: "escrow-1", activeUsers: 3, weight: 10}, candidate{id: "escrow-2", activeUsers: 4, weight: 10})
	rig.scheduler.peerDiscount = nil

	if got := rig.pick(t); got != "escrow-1" {
		t.Fatalf("picked %q, want escrow-1, the base choice", got)
	}
}

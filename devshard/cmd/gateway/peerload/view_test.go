package peerload

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func fixedConcurrency(concurrency int64) func(string, string) int64 {
	return func(string, string) int64 { return concurrency }
}

func hostRow(inflight uint32) []HostLoad {
	return []HostLoad{{Participant: testHost, Model: testModel, InflightRequests: inflight}}
}

// Test flow:
//  1. Store load from no peer, a little, half, and past the floor.
//  2. Assert the discount is 1, 1 - foreign/conc, and never under the floor.
func TestDiscountFollowsForeignLoadDownToTheFloor(t *testing.T) {
	cases := []struct {
		inflight uint32
		want     float64
	}{{0, 1}, {2, 0.8}, {5, 0.5}, {8, 0.25}, {10, 0.25}}
	for _, testCase := range cases {
		clock := newFakeClock()
		view := NewView(loadMaxAge, fixedConcurrency(10), clock.now)
		view.Store(PeerID{Address: secondAddress, Instance: "other"}, hostRow(testCase.inflight), clock.now().UnixMilli())
		if got := view.discount(testHost, testModel); math.Abs(got-testCase.want) > 1e-9 {
			t.Errorf("Discount(inflight %d) = %v, want %v", testCase.inflight, got, testCase.want)
		}
	}
}

// Test flow:
//  1. Store load split over two replicas of one address, and the same sum from one instance.
//  2. Store load past conc from one address next to another address.
//  3. Assert splitting changes nothing, and each address is clamped to conc on its own.
func TestReplicasSumBeforeTheAddressIsClamped(t *testing.T) {
	clock := newFakeClock()
	fresh := clock.now().UnixMilli()
	split := NewView(loadMaxAge, fixedConcurrency(10), clock.now)
	split.Store(PeerID{Address: secondAddress, Instance: "one"}, hostRow(2), fresh)
	split.Store(PeerID{Address: secondAddress, Instance: "two"}, hostRow(2), fresh)
	whole := NewView(loadMaxAge, fixedConcurrency(10), clock.now)
	whole.Store(PeerID{Address: secondAddress, Instance: "one"}, hostRow(4), fresh)
	if split.discount(testHost, testModel) != whole.discount(testHost, testModel) {
		t.Fatalf("split %v, whole %v", split.discount(testHost, testModel), whole.discount(testHost, testModel))
	}

	clamped := NewView(loadMaxAge, fixedConcurrency(100), clock.now)
	clamped.Store(PeerID{Address: secondAddress, Instance: "one"}, hostRow(500), fresh)
	clamped.Store(PeerID{Address: secondAddress, Instance: "two"}, hostRow(500), fresh)
	rows := clamped.Rows()
	if len(rows) != 1 || rows[0].Foreign != 100 {
		t.Fatalf("Rows() = %+v, want foreign clamped to 100", rows)
	}
}

// Test flow:
//  1. Store a snapshot, advance to the last fresh moment, then past it.
//  2. Assert it counts, then does not, and the discount returns to 1.
func TestStaleSnapshotsAgeOut(t *testing.T) {
	clock := newFakeClock()
	view := NewView(loadMaxAge, fixedConcurrency(10), clock.now)
	id := PeerID{Address: secondAddress, Instance: "other"}
	view.Store(id, hostRow(5), clock.now().UnixMilli())

	clock.advance(loadMaxAge)
	if got := view.freshPeers(); !slices.Equal(got, []PeerID{id}) {
		t.Fatalf("FreshPeers() = %v at the limit", got)
	}

	clock.advance(time.Millisecond)
	if got := view.freshPeers(); len(got) != 0 {
		t.Fatalf("FreshPeers() = %v past the limit", got)
	}
	if got := view.discount(testHost, testModel); got != discountNeutral {
		t.Fatalf("Discount() = %v, want 1", got)
	}
	if got := view.Rows(); len(got) != 0 {
		t.Fatalf("Rows() = %+v past the limit", got)
	}
}

// Test flow:
//  1. Store a row for a pair whose concurrency the receiver does not know.
//  2. Assert the discount is 1 and no metric row is reported for it.
func TestUnknownConcurrencyIsNeutralAndAddsNoSeries(t *testing.T) {
	clock := newFakeClock()
	view := NewView(loadMaxAge, fixedConcurrency(concurrencyUnknown), clock.now)
	view.Store(PeerID{Address: secondAddress, Instance: "other"}, hostRow(50), clock.now().UnixMilli())

	if got := view.discount(testHost, testModel); got != discountNeutral {
		t.Fatalf("Discount() = %v, want 1", got)
	}
	if got := view.Rows(); len(got) != 0 {
		t.Fatalf("Rows() = %+v, want none", got)
	}
}

// Test flow:
//  1. Store a second snapshot for one peer.
//  2. Forget the peer.
//  3. Assert the view keeps one snapshot per peer and none after the forget.
func TestViewKeepsOneSnapshotPerPeer(t *testing.T) {
	clock := newFakeClock()
	view := NewView(loadMaxAge, fixedConcurrency(10), clock.now)
	id := PeerID{Address: secondAddress, Instance: "other"}
	view.Store(id, hostRow(5), clock.now().UnixMilli())
	view.Store(id, hostRow(2), clock.now().UnixMilli())

	if got := view.discount(testHost, testModel); math.Abs(got-0.8) > 1e-9 {
		t.Fatalf("Discount() = %v, want the latest snapshot's 0.8", got)
	}
	view.forget(id)
	if got := len(view.LastSeenSeconds()); got != 0 {
		t.Fatalf("view holds %d peers after Forget", got)
	}
}

func (v *View) freshPeers() []PeerID {
	v.mu.RLock()
	defer v.mu.RUnlock()
	fresh := make([]PeerID, 0, len(v.peers))
	for id, snapshot := range v.peers {
		if v.freshLocked(snapshot) {
			fresh = append(fresh, id)
		}
	}
	slices.SortFunc(fresh, func(a, b PeerID) int { return strings.Compare(a.String(), b.String()) })
	return fresh
}

func (v *View) discount(participant, model string) float64 {
	for _, row := range v.Rows() {
		if row.Participant == participant && row.Model == model {
			return row.Discount
		}
	}
	return discountNeutral
}

// Test flow:
//  1. Store one fresh peer's load on one host, and ask the discount of that host, of a host nobody loads, and of a host whose concurrency the receiver does not know.
//  2. Assert the loaded host's discount equals its metric row, and the other two are neutral.
//  3. Move the clock past the data's age and assert the loaded host is neutral again.
func TestDiscountOfOneHostMatchesItsMetricRowAndIsNeutralElsewhere(t *testing.T) {
	clock := newFakeClock()
	known := func(participant, _ string) int64 {
		if participant == "gonka1unknown" {
			return concurrencyUnknown
		}
		return 10
	}
	view := NewView(loadMaxAge, known, clock.now)
	view.Store(PeerID{Address: secondAddress, Instance: "other"}, []HostLoad{
		{Participant: testHost, Model: testModel, InflightRequests: 4},
		{Participant: "gonka1unknown", Model: testModel, InflightRequests: 9},
	}, clock.now().UnixMilli())

	if got, row := view.Discount(testHost, testModel), view.discount(testHost, testModel); got != row || math.Abs(got-0.6) > 1e-9 {
		t.Fatalf("Discount(loaded host) = %v, its metric row says %v, want 0.6 from both", got, row)
	}
	for _, host := range []string{"gonka1quiet", "gonka1unknown"} {
		if got := view.Discount(host, testModel); got != discountNeutral {
			t.Fatalf("Discount(%s) = %v, want 1", host, got)
		}
	}
	clock.advance(loadMaxAge + time.Millisecond)
	if got := view.Discount(testHost, testModel); got != discountNeutral {
		t.Fatalf("Discount(loaded host) past the data's age = %v, want 1", got)
	}
}

// Test flow:
//  1. Build a view with no peer at all.
//  2. Ask for the discount of any host.
//  3. Assert it is neutral, so a gateway with no peers routes as it does without the channel.
func TestDiscountWithNoPeersIsNeutral(t *testing.T) {
	view := NewView(loadMaxAge, fixedConcurrency(10), newFakeClock().now)

	if got := view.Discount(testHost, testModel); got != discountNeutral {
		t.Fatalf("Discount() with no peers = %v, want 1", got)
	}
}

// Test flow:
//  1. Let a sender carrying one request in flight on a host build its load payload with the default rounding, and decode it the way a receiver does.
//  2. Store the decoded rows in a view whose concurrency for the host is 2, 3 or 5, and do the same for a sender that rounds to a multiple of 1.
//  3. Assert the rounded report counts one foreign request as 2, so the discount is 0.25, 1/3 and 0.6 against 0.5, 2/3 and 0.8 unrounded.
func TestRoundingCountsOneForeignRequestAsTwoAtLowConcurrency(t *testing.T) {
	cases := []struct {
		concurrency int64
		rounded     float64
		unrounded   float64
	}{{2, 0.25, 0.5}, {3, 1.0 / 3, 2.0 / 3}, {5, 0.6, 0.8}}
	sample := LoadSample{Participant: testHost, Model: testModel, InflightRequests: 1}
	discountAfter := func(rounding Rounding, concurrency int64) float64 {
		payload, err := newLoadTopic(func() []LoadSample { return []LoadSample{sample} }, rounding, nil).Build(time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := decodeLoadPayload(payload)
		if err != nil {
			t.Fatal(err)
		}
		clock := newFakeClock()
		view := NewView(loadMaxAge, fixedConcurrency(concurrency), clock.now)
		view.Store(PeerID{Address: secondAddress, Instance: "other"}, rows, clock.now().UnixMilli())
		return view.discount(testHost, testModel)
	}
	for _, testCase := range cases {
		if got := discountAfter(DefaultRounding(), testCase.concurrency); math.Abs(got-testCase.rounded) > 1e-9 {
			t.Errorf("discount at concurrency %d with the default rounding = %v, want %v", testCase.concurrency, got, testCase.rounded)
		}
		if got := discountAfter(Rounding{Requests: 1, Tokens: 1}, testCase.concurrency); math.Abs(got-testCase.unrounded) > 1e-9 {
			t.Errorf("discount at concurrency %d with no rounding = %v, want %v", testCase.concurrency, got, testCase.unrounded)
		}
	}
}

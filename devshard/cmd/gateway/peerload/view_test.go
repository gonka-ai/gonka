package peerload

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func fixedWindows(input, output int64) func(string, string) (int64, int64) {
	return func(string, string) (int64, int64) { return input, output }
}

func hostRow(input, output uint32) []HostLoad {
	return []HostLoad{{Participant: testHost, Model: testModel, InflightInputTokens: input, InflightOutputTokens: output}}
}

// Test flow:
//  1. Store one peer's load on a host of a 1000-token input window and a 100-token output window: none, input-bound, output-bound and past the floor.
//  2. Assert the discount is 1 less the fuller window's share, and never under the floor.
func TestDiscountFollowsTheFullerWindowDownToTheFloor(t *testing.T) {
	cases := []struct {
		name          string
		input, output uint32
		want          float64
	}{{"idle", 0, 0, 1}, {"input only", 200, 0, 0.8}, {"output only", 0, 20, 0.8}, {"input-bound", 500, 20, 0.5}, {"output-bound", 200, 50, 0.5}, {"input past the floor", 900, 0, 0.25}, {"output past its window", 0, 1000, 0.25}}
	for _, testCase := range cases {
		clock := newFakeClock()
		view := NewView(loadMaxAge, fixedWindows(1000, 100), clock.now)
		view.Store(PeerID{Address: secondAddress, Instance: "other"}, hostRow(testCase.input, testCase.output), clock.now().UnixMilli())
		if got := view.Discount(testHost, testModel); math.Abs(got-testCase.want) > 1e-9 {
			t.Errorf("%s: Discount() = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

// Test flow:
//  1. Store load split over two replicas of one address, and the same sum from one instance, once with the input side fuller and once with the output side fuller.
//  2. Store from one address two replicas whose token sum passes what 32 bits hold, next to a second address at a fifth of the input window.
//  3. Assert splitting changes nothing, and the first address counts as one whole share and the second as its own fifth.
func TestReplicasSumBeforeTheAddressIsClamped(t *testing.T) {
	clock := newFakeClock()
	fresh := clock.now().UnixMilli()
	split := NewView(loadMaxAge, fixedWindows(1000, 100), clock.now)
	split.Store(PeerID{Address: secondAddress, Instance: "one"}, hostRow(200, 10), fresh)
	split.Store(PeerID{Address: secondAddress, Instance: "two"}, hostRow(200, 10), fresh)
	whole := NewView(loadMaxAge, fixedWindows(1000, 100), clock.now)
	whole.Store(PeerID{Address: secondAddress, Instance: "one"}, hostRow(400, 20), fresh)
	if got, want := split.Discount(testHost, testModel), whole.Discount(testHost, testModel); got != want || math.Abs(got-0.6) > 1e-9 {
		t.Fatalf("split %v, whole %v, want 0.6 from both", got, want)
	}

	outputSplit := NewView(loadMaxAge, fixedWindows(1000, 100), clock.now)
	outputSplit.Store(PeerID{Address: secondAddress, Instance: "one"}, hostRow(10, 20), fresh)
	outputSplit.Store(PeerID{Address: secondAddress, Instance: "two"}, hostRow(10, 20), fresh)
	if got := outputSplit.Discount(testHost, testModel); math.Abs(got-0.6) > 1e-9 {
		t.Fatalf("split with output the fuller side = %v, want 0.6", got)
	}

	clamped := NewView(loadMaxAge, fixedWindows(1000, 100), clock.now)
	clamped.Store(PeerID{Address: secondAddress, Instance: "one"}, hostRow(1<<31, 0), fresh)
	clamped.Store(PeerID{Address: secondAddress, Instance: "two"}, hostRow(1<<31, 0), fresh)
	clamped.Store(PeerID{Address: thirdAddress, Instance: "one"}, hostRow(200, 0), fresh)
	rows := clamped.Rows()
	if len(rows) != 1 || math.Abs(rows[0].Foreign-1.2) > 1e-9 {
		t.Fatalf("Rows() = %+v, want a foreign share of 1.2", rows)
	}
}

// Test flow:
//  1. Store a snapshot, advance to the last fresh moment, then past it.
//  2. Assert it counts, then does not, and the discount returns to 1.
func TestStaleSnapshotsAgeOut(t *testing.T) {
	clock := newFakeClock()
	view := NewView(loadMaxAge, fixedWindows(1000, 100), clock.now)
	id := PeerID{Address: secondAddress, Instance: "other"}
	view.Store(id, hostRow(500, 0), clock.now().UnixMilli())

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
//  1. Store a row for a pair whose token windows the receiver does not know, with neither window or only one of them.
//  2. Assert the discount is 1 and no metric row is reported for it.
func TestUnknownWindowsAreNeutralAndAddNoSeries(t *testing.T) {
	for _, windows := range [][2]int64{{windowUnknown, windowUnknown}, {1000, windowUnknown}, {windowUnknown, 100}} {
		clock := newFakeClock()
		view := NewView(loadMaxAge, fixedWindows(windows[0], windows[1]), clock.now)
		view.Store(PeerID{Address: secondAddress, Instance: "other"}, hostRow(500, 50), clock.now().UnixMilli())

		if got := view.Discount(testHost, testModel); got != discountNeutral {
			t.Fatalf("windows %v: Discount() = %v, want 1", windows, got)
		}
		if got := view.Rows(); len(got) != 0 {
			t.Fatalf("windows %v: Rows() = %+v, want none", windows, got)
		}
	}
}

// Test flow:
//  1. Store a second snapshot for one peer.
//  2. Forget the peer.
//  3. Assert the view keeps one snapshot per peer and none after the forget.
func TestViewKeepsOneSnapshotPerPeer(t *testing.T) {
	clock := newFakeClock()
	view := NewView(loadMaxAge, fixedWindows(1000, 100), clock.now)
	id := PeerID{Address: secondAddress, Instance: "other"}
	view.Store(id, hostRow(500, 0), clock.now().UnixMilli())
	view.Store(id, hostRow(200, 0), clock.now().UnixMilli())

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
//  1. Store one fresh peer's load on one host, and ask the discount of that host, of a host nobody loads, and of a host whose token windows the receiver does not know.
//  2. Assert the loaded host's discount equals its metric row, and the other two are neutral.
//  3. Move the clock past the data's age and assert the loaded host is neutral again.
func TestDiscountOfOneHostMatchesItsMetricRowAndIsNeutralElsewhere(t *testing.T) {
	clock := newFakeClock()
	known := func(participant, _ string) (int64, int64) {
		if participant == "gonka1unknown" {
			return windowUnknown, windowUnknown
		}
		return 1000, 100
	}
	view := NewView(loadMaxAge, known, clock.now)
	view.Store(PeerID{Address: secondAddress, Instance: "other"}, []HostLoad{
		{Participant: testHost, Model: testModel, InflightInputTokens: 400},
		{Participant: "gonka1unknown", Model: testModel, InflightInputTokens: 900},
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
	view := NewView(loadMaxAge, fixedWindows(1000, 100), newFakeClock().now)

	if got := view.Discount(testHost, testModel); got != discountNeutral {
		t.Fatalf("Discount() with no peers = %v, want 1", got)
	}
}

// Test flow:
//  1. Let a sender carrying one short request in flight on a host build its load payload with the default rounding, and decode it the way a receiver does.
//  2. Store the decoded rows in a view whose output window for the host is 4096 or 8192 tokens, and do the same for a sender that rounds to a multiple of 1.
//  3. Assert the rounded report counts the request as 2048 output tokens, so the discount is 0.5 and 0.75 where the unrounded one is near 1.
func TestRoundingCountsAShortRequestAsOneTokenStep(t *testing.T) {
	cases := []struct {
		outputWindow int64
		rounded      float64
	}{{4096, 0.5}, {8192, 0.75}}
	sample := LoadSample{Participant: testHost, Model: testModel, InflightRequests: 1, InflightInputTokens: 100, InflightOutputTokens: 10}
	discountAfter := func(rounding Rounding, outputWindow int64) float64 {
		payload, err := newLoadTopic(func() []LoadSample { return []LoadSample{sample} }, rounding, nil).Build(time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := decodeLoadPayload(payload)
		if err != nil {
			t.Fatal(err)
		}
		clock := newFakeClock()
		view := NewView(loadMaxAge, fixedWindows(1_000_000, outputWindow), clock.now)
		view.Store(PeerID{Address: secondAddress, Instance: "other"}, rows, clock.now().UnixMilli())
		return view.Discount(testHost, testModel)
	}
	for _, testCase := range cases {
		if got := discountAfter(DefaultRounding(), testCase.outputWindow); math.Abs(got-testCase.rounded) > 1e-9 {
			t.Errorf("discount at an output window of %d with the default rounding = %v, want %v", testCase.outputWindow, got, testCase.rounded)
		}
		unrounded := 1 - float64(sample.InflightOutputTokens)/float64(testCase.outputWindow)
		if got := discountAfter(Rounding{Requests: 1, Tokens: 1}, testCase.outputWindow); math.Abs(got-unrounded) > 1e-9 {
			t.Errorf("discount at an output window of %d with no rounding = %v, want %v", testCase.outputWindow, got, unrounded)
		}
	}
}

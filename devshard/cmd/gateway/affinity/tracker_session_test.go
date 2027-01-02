package affinity

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newShareTracker(shareCap int) (*Tracker, *fakeClock, *Limits) {
	limits := &Limits{TTL: time.Minute, MaxEntries: 1000, ShareCap: shareCap}
	tracker, clock := newTestTracker(limits, equalWeights("host-0", "host-1", "host-2", "host-3"))
	return tracker, clock, limits
}

func pinsHeld(tracker *Tracker, participant string) int {
	fitted := 0
	for index := range shareFloor + 1 {
		key := Key(fmt.Sprintf("probe-%s-%d", participant, index))
		tracker.Record(key, participant, NoSession, 0)
		if _, status := tracker.Lookup(key, 0); status == StatusHit {
			fitted++
		}
	}
	return shareFloor - fitted
}

func requireHit(t *testing.T, tracker *Tracker, key Key, participant string) {
	t.Helper()
	found, status := tracker.Lookup(key, 0)
	require.Equal(t, StatusHit, status, "lookup of %s", key)
	require.Equal(t, participant, found, "lookup of %s", key)
}

func requireStatus(t *testing.T, tracker *Tracker, key Key, want Status) {
	t.Helper()
	_, status := tracker.Lookup(key, 0)
	require.Equal(t, want, status, "lookup of %s", key)
}

func requireNoShareIsStillHeld(t *testing.T, tracker *Tracker) {
	t.Helper()
	recordMany(tracker, "other", shareFloor, "host-1")
	recordMany(tracker, "fill", shareFloor, "host-0")
	for index := range shareFloor {
		requireHit(t, tracker, Key(fmt.Sprintf("fill-%d", index)), "host-0")
	}
	tracker.Record("over", "host-0", NoSession, 0)
	requireStatus(t, tracker, "over", StatusShareCapped)
	tracker.Record("tip", "host-2", NoSession, 0)
	tracker.Record("over", "host-0", NoSession, 0)
	requireHit(t, tracker, "over", "host-0")
}

// Test flow:
//  1. Record a winner under an issued session key and assert Session hands the key back.
//  2. Advance the clock past the TTL and assert Session answers NoSession.
//  3. Assert a Lookup after it still counts the entry `StatusExpired`, then `StatusNew`.
func TestSessionLeavesAnExpiredEntryForLookupToCount(t *testing.T) {
	limits := &Limits{TTL: time.Minute, MaxEntries: 10}
	tracker, clock := newTestTracker(limits, nil)

	tracker.Record("key", "host-a", "issued", 0)
	require.Equal(t, "issued", tracker.Session("key"))

	clock.advance(time.Minute + time.Nanosecond)
	require.Equal(t, NoSession, tracker.Session("key"))

	_, status := tracker.Lookup("key", 0)
	require.Equal(t, StatusExpired, status)
	_, status = tracker.Lookup("key", 0)
	require.Equal(t, StatusNew, status)
}

// Test flow:
//  1. Record a key for host-a under "K1" with 8000 tokens, under a minimum of 4096.
//  2. Record a short turn for host-b under "K2" and assert the pin and its session key stay, since host-a holds the longer prefix.
//  3. Record the same key again for host-a under "K2" and assert Session hands back "K2".
func TestTheSessionFollowsTheRecordThatKeepsTheKey(t *testing.T) {
	tracker, _ := newTestTracker(&Limits{TTL: time.Minute, MaxEntries: 10, MinCachedTokens: 4096}, nil)
	tracker.Record("key", "host-a", "K1", 8000)

	tracker.Record("key", "host-b", "K2", 3000)
	participant, _ := tracker.Lookup("key", 8000)
	require.Equal(t, "host-a", participant)
	require.Equal(t, "K1", tracker.Session("key"))

	tracker.Record("key", "host-a", "K2", 3000)
	require.Equal(t, "K2", tracker.Session("key"))
}

// Test flow:
//  1. Under a cap that leaves each participant its floor of eight pins, record a conversation for host-0 under its derived key and alias the session digest to it.
//  2. Echo the digest alone every 40 seconds with no session key, once inside the first TTL and five times to well past it.
//  3. Assert host-0 has room for exactly seven more pins, so the conversation counts once, neither zero times nor twice.
//  4. Assert both names still answer host-0.
func TestAnEchoedAliasKeepsTheConversationCountedOnce(t *testing.T) {
	cases := []struct {
		name   string
		echoes int
	}{
		{"inside the first TTL", 1},
		{"well past the first TTL", 5},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			tracker, clock, _ := newShareTracker(1)
			tracker.Record("derived", "host-0", "K", 4000)
			tracker.Alias("derived", "digest")

			for range testCase.echoes {
				clock.advance(40 * time.Second)
				tracker.Record("digest", "host-0", NoSession, 5000)
			}

			require.Equal(t, 1, pinsHeld(tracker, "host-0"), "pins the conversation holds")
			requireHit(t, tracker, "digest", "host-0")
			requireHit(t, tracker, "derived", "host-0")
		})
	}
}

// Test flow:
//  1. Record a conversation for host-0 under session key "K" and alias it, under a pin age of ten minutes.
//  2. Record its next turn through one of the two names: on the same host, on another, past the pin age, or under a new session key.
//  3. Assert both names answer the winner and hand back the expected session key, which a turn with no session key never erases.
//  4. Assert the winner holds exactly one pin and the other host none.
func TestTheNextTurnThroughEitherNameActsOnTheOnePin(t *testing.T) {
	cases := []struct {
		name        string
		wait        time.Duration
		through     Key
		winner      string
		loser       string
		session     string
		wantSession string
	}{
		{"an echo on the same host", 0, "digest", "host-0", "host-1", NoSession, "K"},
		{"an echo that moves host", 0, "digest", "host-1", "host-0", NoSession, "K"},
		{"a repeat that moves host", 0, "derived", "host-1", "host-0", NoSession, "K"},
		{"an echo past the pin age", 11 * time.Minute, "digest", "host-0", "host-1", NoSession, "K"},
		{"a repeat past the pin age", 11 * time.Minute, "derived", "host-0", "host-1", NoSession, "K"},
		{"a new session key through the alias", 0, "digest", "host-0", "host-1", "K2", "K2"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			tracker, clock, limits := newShareTracker(1)
			limits.TTL, limits.MaxPinAge = time.Hour, 10*time.Minute
			tracker.Record("derived", "host-0", "K", 0)
			tracker.Alias("derived", "digest")
			clock.advance(testCase.wait)

			tracker.Record(testCase.through, testCase.winner, testCase.session, 0)

			for _, name := range []Key{"derived", "digest"} {
				requireHit(t, tracker, name, testCase.winner)
				require.Equal(t, testCase.wantSession, tracker.Session(name), "session of %s", name)
			}
			require.Equal(t, 2, tracker.Len())
			require.Equal(t, 1, pinsHeld(tracker, testCase.winner))
			require.Equal(t, 0, pinsHeld(tracker, testCase.loser))
		})
	}
}

// Test flow:
//  1. Fill host-0's eight pins, record a ninth conversation so it is share capped, alias it and echo the alias.
//  2. Ask by one name and assert `StatusShareCapped`, then by the other and assert `StatusNew`, the one capped pin being gone with both.
//  3. Assert only the eight entries remain and host-0 still holds exactly eight pins.
func TestAShareCappedPinStaysCappedThroughItsAlias(t *testing.T) {
	cases := []struct {
		name   string
		first  Key
		second Key
	}{
		{"asked by the alias", "digest", "derived"},
		{"asked by the key", "derived", "digest"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			tracker, _, _ := newShareTracker(1)
			recordMany(tracker, "k", shareFloor, "host-0")
			tracker.Record("derived", "host-0", "K", 0)
			tracker.Alias("derived", "digest")
			tracker.Record("digest", "host-0", NoSession, 0)

			requireStatus(t, tracker, testCase.first, StatusShareCapped)
			requireStatus(t, tracker, testCase.second, StatusNew)

			require.Equal(t, shareFloor, tracker.Len())
			require.Equal(t, shareFloor, pinsHeld(tracker, "host-0"))
		})
	}
}

// Test flow:
//  1. Record a conversation for host-0 and alias it.
//  2. Remove it by the TTL, the pin age or the entry cap, noticed by a lookup through either name or by a later record.
//  3. Assert neither name is left and only the entries expected remain.
//  4. Assert the share was freed exactly once: host-0 gets exactly its eight pins, and the ninth fits only when the other hosts hold nine.
func TestARemovedPinLeavesNeitherNameAndFreesItsShareOnce(t *testing.T) {
	cases := []struct {
		name    string
		remove  func(t *testing.T, tracker *Tracker, clock *fakeClock, limits *Limits)
		wantLen int
	}{
		{"expired and asked by the key", func(t *testing.T, tracker *Tracker, clock *fakeClock, _ *Limits) {
			clock.advance(2 * time.Minute)
			requireStatus(t, tracker, "derived", StatusExpired)
		}, 0},
		{"expired and asked by the alias", func(t *testing.T, tracker *Tracker, clock *fakeClock, _ *Limits) {
			clock.advance(2 * time.Minute)
			requireStatus(t, tracker, "digest", StatusExpired)
		}, 0},
		{"aged out and asked by the alias", func(t *testing.T, tracker *Tracker, clock *fakeClock, limits *Limits) {
			limits.MaxPinAge = time.Second
			clock.advance(2 * time.Second)
			requireStatus(t, tracker, "digest", StatusPinAged)
		}, 0},
		{"expired and shed by a record", func(_ *testing.T, tracker *Tracker, clock *fakeClock, _ *Limits) {
			clock.advance(2 * time.Minute)
			tracker.Record("other-0", "host-1", NoSession, 0)
		}, 1},
		{"evicted past the entry cap", func(_ *testing.T, tracker *Tracker, _ *fakeClock, limits *Limits) {
			limits.MaxEntries = 2
			tracker.Record("other-0", "host-1", NoSession, 0)
			limits.MaxEntries = 1000
		}, 1},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			tracker, clock, limits := newShareTracker(200)
			tracker.Record("derived", "host-0", "K", 0)
			tracker.Alias("derived", "digest")

			testCase.remove(t, tracker, clock, limits)

			requireStatus(t, tracker, "derived", StatusNew)
			requireStatus(t, tracker, "digest", StatusNew)
			require.Equal(t, testCase.wantLen, tracker.Len())
			requireNoShareIsStillHeld(t, tracker)
		})
	}
}

// Test flow:
//  1. Give the alias a pin of its own on another host or on the same one, or make it already a name of the conversation, as a repeated turn does.
//  2. Record the conversation for host-0 and alias it.
//  3. Assert both names answer host-0 with its session key and take two entries.
//  4. Assert host-0 holds exactly one pin and host-1 none.
func TestAliasingLeavesOneCountedPin(t *testing.T) {
	cases := []struct {
		name   string
		before func(tracker *Tracker)
	}{
		{"the alias was pinned to another host", func(tracker *Tracker) {
			tracker.Record("digest", "host-1", "old", 0)
		}},
		{"the alias was pinned to the same host", func(tracker *Tracker) {
			tracker.Record("digest", "host-0", "old", 0)
		}},
		{"the alias is already a name of the pin", func(tracker *Tracker) {
			tracker.Record("derived", "host-0", "K", 0)
			tracker.Alias("derived", "digest")
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			tracker, _, _ := newShareTracker(1)
			testCase.before(tracker)
			tracker.Record("derived", "host-0", "K", 0)

			tracker.Alias("derived", "digest")

			for _, name := range []Key{"derived", "digest"} {
				requireHit(t, tracker, name, "host-0")
				require.Equal(t, "K", tracker.Session(name), "session of %s", name)
			}
			require.Equal(t, 2, tracker.Len())
			require.Equal(t, 1, pinsHeld(tracker, "host-0"))
			require.Equal(t, 0, pinsHeld(tracker, "host-1"))
		})
	}
}

// Test flow:
//  1. Record a conversation under one key.
//  2. Alias a key the tracker does not hold to that conversation's key and to an unused one.
//  3. Assert the held conversation keeps its host, session key and one pin, and the unused name was not created.
func TestAliasingAnUnheldKeyDoesNothing(t *testing.T) {
	tracker, _, _ := newShareTracker(1)
	tracker.Record("held", "host-0", "K", 0)

	tracker.Alias("absent", "held")
	tracker.Alias("absent", "unused")

	requireHit(t, tracker, "held", "host-0")
	require.Equal(t, "K", tracker.Session("held"))
	requireStatus(t, tracker, "unused", StatusNew)
	requireStatus(t, tracker, "absent", StatusNew)
	require.Equal(t, 1, tracker.Len())
	require.Equal(t, 1, pinsHeld(tracker, "host-0"))
}

// Test flow:
//  1. Under a cap of two entries, record an older conversation and a newer one, and alias the newer.
//  2. Assert the older one was evicted, since the alias takes an entry of its own.
//  3. Raise the cap to three, record another conversation, echo the alias, and record one more.
//  4. Assert the conversation recorded before the echo was evicted and both names of the echoed one stayed.
func TestAnAliasTakesAnEntryAndItsEchoKeepsBothNamesRecent(t *testing.T) {
	limits := &Limits{TTL: time.Minute, MaxEntries: 2}
	tracker, _ := newTestTracker(limits, nil)
	tracker.Record("older", "host-a", NoSession, 0)
	tracker.Record("derived", "host-a", "K", 0)

	tracker.Alias("derived", "digest")

	require.Equal(t, 2, tracker.Len())
	requireStatus(t, tracker, "older", StatusNew)

	limits.MaxEntries = 3
	tracker.Record("idle", "host-a", NoSession, 0)
	tracker.Record("digest", "host-a", NoSession, 0)
	tracker.Record("newest", "host-a", NoSession, 0)

	require.Equal(t, 3, tracker.Len())
	requireStatus(t, tracker, "idle", StatusNew)
	requireHit(t, tracker, "derived", "host-a")
	requireHit(t, tracker, "digest", "host-a")
}

// Test flow:
//  1. Under a cap of 200 percent and four equal participants, record four conversations for host-0 and alias each.
//  2. Assert every alias is a hit, then record a fifth key and assert it is a hit too, since the aliases took no share and eight pins would not have fit the floor.
//  3. Advance past the TTL, shed everything with a record for host-1, and assert host-0 can again hold eight keys.
func TestAnAliasTakesNoShareOfThePins(t *testing.T) {
	limits := &Limits{TTL: time.Minute, MaxEntries: 1000, ShareCap: 200}
	tracker, clock := newTestTracker(limits, equalWeights("host-0", "host-1", "host-2", "host-3"))
	for index := range 4 {
		tracker.Record(Key(fmt.Sprintf("key-%d", index)), "host-0", "K", 0)
		tracker.Alias(Key(fmt.Sprintf("key-%d", index)), Key(fmt.Sprintf("alias-%d", index)))
	}

	for index := range 4 {
		_, status := tracker.Lookup(Key(fmt.Sprintf("alias-%d", index)), 0)
		require.Equal(t, StatusHit, status)
	}
	tracker.Record("fifth", "host-0", "K", 0)
	_, status := tracker.Lookup("fifth", 0)
	require.Equal(t, StatusHit, status)

	clock.advance(2 * time.Minute)
	tracker.Record("later", "host-1", NoSession, 0)
	recordMany(tracker, "again", 8, "host-0")
	for index := range 8 {
		_, status = tracker.Lookup(Key(fmt.Sprintf("again-%d", index)), 0)
		require.Equal(t, StatusHit, status)
	}
}

// Test flow:
//  1. Under a cap of one entry, record a conversation and alias it, and assert both names stay pinned.
//  2. Record another conversation and assert the old pin left with both its names, leaving one entry.
//  3. Advance past the TTL, alias the sole pin so the tracker sheds, and assert nothing is left.
func TestTheEntryBoundSparesTheNewestPinButTheTTLDoesNot(t *testing.T) {
	tracker, clock := newTestTracker(&Limits{TTL: time.Minute, MaxEntries: 1}, nil)
	tracker.Record("derived", "host-a", "K", 0)

	tracker.Alias("derived", "digest")

	requireHit(t, tracker, "derived", "host-a")
	requireHit(t, tracker, "digest", "host-a")

	tracker.Record("other", "host-a", NoSession, 0)

	require.Equal(t, 1, tracker.Len())
	requireStatus(t, tracker, "derived", StatusNew)
	requireStatus(t, tracker, "digest", StatusNew)
	requireHit(t, tracker, "other", "host-a")

	clock.advance(time.Minute + time.Nanosecond)
	tracker.Alias("other", "other-digest")

	require.Equal(t, 0, tracker.Len())
}

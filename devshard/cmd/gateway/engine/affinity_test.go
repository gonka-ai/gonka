package engine

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/affinity"
	"devshard/cmd/gateway/scheduler"
)

type recordedWinner struct {
	key          affinity.Key
	participant  string
	session      string
	promptTokens uint64
}

type aliasedKey struct {
	key           affinity.Key
	alias         affinity.Key
	recordsBefore int
}

type spyMemory struct {
	participant string
	status      affinity.Status
	recorded    []recordedWinner
	aliased     []aliasedKey
	lookedUp    []uint64
}

func (s *spyMemory) Lookup(_ affinity.Key, promptTokens uint64) (string, affinity.Status) {
	s.lookedUp = append(s.lookedUp, promptTokens)
	return s.participant, s.status
}

func (s *spyMemory) Record(key affinity.Key, participant, session string, promptTokens uint64) {
	s.recorded = append(s.recorded, recordedWinner{key: key, participant: participant, session: session, promptTokens: promptTokens})
}

func (s *spyMemory) Alias(key, alias affinity.Key) {
	s.aliased = append(s.aliased, aliasedKey{key: key, alias: alias, recordsBefore: len(s.recorded)})
}

func affinityCoordinator(memory hostMemory, key affinity.Key) *raceCoordinator {
	return &raceCoordinator{deps: raceDeps{Affinity: memory}, request: raceRequest{Request: Request{AffinityKey: key}}}
}

// Test flow:
//  1. Build coordinators over a memory that answers a hit, an expired entry, an aged-out pin, a share-capped win, a hit below the minimum cached prefix and an unknown key.
//  2. Ask each for the first attempt's affinity intent.
//  3. Assert a hit names its host with no miss, every other answer names no host and says why.
//  4. Assert a request with no key, and a coordinator with no memory at all, ask for nothing and report no miss.
func TestTheFirstAttemptAsksForTheHostTheKeyLastWon(t *testing.T) {
	cases := []struct {
		name       string
		memory     *spyMemory
		key        affinity.Key
		wantTarget string
		wantMiss   affinity.Exception
	}{
		{"a hit", &spyMemory{participant: "host-a", status: affinity.StatusHit}, "key", "host-a", affinity.ExceptionNone},
		{"an expired entry", &spyMemory{status: affinity.StatusExpired}, "key", scheduler.NoTarget, affinity.ExceptionExpired},
		{"an aged-out pin", &spyMemory{status: affinity.StatusPinAged}, "key", scheduler.NoTarget, affinity.ExceptionPinAged},
		{"a share-capped win", &spyMemory{status: affinity.StatusShareCapped}, "key", scheduler.NoTarget, affinity.ExceptionShareCapped},
		{"an unknown key", &spyMemory{status: affinity.StatusNew}, "key", scheduler.NoTarget, affinity.ExceptionNewKey},
		{"a hit whose prefix is below the minimum", &spyMemory{status: affinity.StatusBelowMinCached}, "key", scheduler.NoTarget, affinity.ExceptionBelowMinCached},
		{"a request with no key", &spyMemory{participant: "host-a", status: affinity.StatusHit}, affinity.NoKey, scheduler.NoTarget, affinity.ExceptionNone},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			target, miss := affinityCoordinator(testCase.memory, testCase.key).affinityIntent()

			require.Equal(t, testCase.wantTarget, target)
			require.Equal(t, testCase.wantMiss, miss)
		})
	}

	target, miss := affinityCoordinator(nil, "key").affinityIntent()
	require.Equal(t, scheduler.NoTarget, target)
	require.Equal(t, affinity.ExceptionNone, miss)
}

// Test flow:
//  1. Build a coordinator over a spy memory and crown a winner.
//  2. Assert the key was recorded against the winner's participant, and nothing was aliased for a request with no session digest.
//  3. Crown a winner for a request with no key and assert nothing was recorded.
func TestTheCrownedHostBecomesTheKeysLastWinner(t *testing.T) {
	memory := &spyMemory{}
	coordinator := affinityCoordinator(memory, "key")
	coordinator.request.InputTokens = 5_000

	coordinator.crownWinner(&liveAttempt{participant: "host-b"}, crownFirstClaim)

	require.Equal(t, []recordedWinner{{key: "key", participant: "host-b", promptTokens: 5_000}}, memory.recorded)
	require.Empty(t, memory.aliased)

	unkeyed := &spyMemory{}
	affinityCoordinator(unkeyed, affinity.NoKey).crownWinner(&liveAttempt{participant: "host-b"}, crownFirstClaim)
	require.Empty(t, unkeyed.recorded)
}

// Test flow:
//  1. Build a coordinator whose request carries the admission count.
//  2. Ask for the affinity intent and crown a winner.
//  3. Assert the lookup and the record both got that one count.
func TestTheAdmissionCountReachesTheMemory(t *testing.T) {
	memory := &spyMemory{participant: "host-a", status: affinity.StatusHit}
	coordinator := affinityCoordinator(memory, "key")
	coordinator.request.InputTokens = 6_144

	coordinator.affinityIntent()
	coordinator.crownWinner(&liveAttempt{participant: "host-a"}, crownFirstClaim)

	require.Equal(t, []uint64{6_144}, memory.lookedUp)
	require.Equal(t, []recordedWinner{{key: "key", participant: "host-a", promptTokens: 6_144}}, memory.recorded)
}

// Test flow:
//  1. Crown host-a for a request the gateway issued session key K, looked up by its derived key and reconnecting under K's digest, over a real tracker.
//  2. Assert a request that echoes K, keyed by K's digest alone, asks for host-a with no miss.
//  3. Assert a repeat that never echoed, keyed by the derived key, asks for host-a too and the tracker hands back K for it.
//  4. Assert a session digest nobody won is a new key that names no host, and that its winner is recorded under it.
func TestAWinUnderAnIssuedSessionBringsItsEchoAndItsRepeatBackToTheHost(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	tracker := affinity.NewTracker(func() affinity.Limits { return affinity.Limits{TTL: time.Minute, MaxEntries: 16} }, nil, func() time.Time { return now })
	derived, session := affinity.Key("derived"), affinity.Key("session")
	first := &raceCoordinator{deps: raceDeps{Affinity: tracker}, request: raceRequest{Request: Request{AffinityKey: derived, SessionDigest: session, IssuedSession: "K"}}}

	first.crownWinner(&liveAttempt{participant: "host-a"}, crownFirstClaim)

	target, miss := affinityCoordinator(tracker, session).affinityIntent()
	require.Equal(t, "host-a", target)
	require.Equal(t, affinity.ExceptionNone, miss)
	target, miss = affinityCoordinator(tracker, derived).affinityIntent()
	require.Equal(t, "host-a", target)
	require.Equal(t, affinity.ExceptionNone, miss)
	require.Equal(t, "K", tracker.Session(derived))

	unknown := affinityCoordinator(tracker, "unknown-session")
	target, miss = unknown.affinityIntent()
	require.Equal(t, scheduler.NoTarget, target)
	require.Equal(t, affinity.ExceptionNewKey, miss)
	unknown.crownWinner(&liveAttempt{participant: "host-b"}, crownFirstClaim)
	participant, status := tracker.Lookup("unknown-session", 0)
	require.Equal(t, "host-b", participant)
	require.Equal(t, affinity.StatusHit, status)
}

// Test flow:
//  1. Build a coordinator whose request carries an affinity key, a different session digest, an issued session key and an admission count.
//  2. Crown a winner.
//  3. Assert the key alone was recorded with the session key and the count, and only after that was the digest aliased to the key.
//  4. Repeat with a digest equal to the key and assert the one record is made and nothing is aliased.
func TestTheSessionDigestIsRecordedAsAnAliasOfTheKey(t *testing.T) {
	memory := &spyMemory{}
	coordinator := affinityCoordinator(memory, "derived")
	coordinator.request.SessionDigest, coordinator.request.IssuedSession, coordinator.request.InputTokens = "digest", "K", 7_000

	coordinator.crownWinner(&liveAttempt{participant: "host-a"}, crownFirstClaim)

	require.Equal(t, []recordedWinner{{key: "derived", participant: "host-a", session: "K", promptTokens: 7_000}}, memory.recorded)
	require.Equal(t, []aliasedKey{{key: "derived", alias: "digest", recordsBefore: 1}}, memory.aliased)

	echoed := &spyMemory{}
	echo := affinityCoordinator(echoed, "digest")
	echo.request.SessionDigest = "digest"
	echo.crownWinner(&liveAttempt{participant: "host-a"}, crownFirstClaim)
	require.Len(t, echoed.recorded, 1)
	require.Empty(t, echoed.aliased)
}

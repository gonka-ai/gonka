package app

import (
	"sync"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/perf"
)

type windowReset interface {
	ResetAll() (pairs, cutOff int)
}

type hostReset interface {
	ResetHostStats() (withheld int)
}

type lookupReset interface {
	ResetLookupRefusals()
}

type hostStatsResetNarrator interface {
	HostStatsReset(epoch uint64, pairs, withheld, cutOff int)
}

type pocCeilingNarrator interface {
	PoCCeilingArmed(reason, source string, hosts int)
	PoCCeilingSourceChanged(from, to, lastError string)
	PoCCeilingLifted(reason string)
}

type narratedCeiling struct {
	phase  limits.PoCPhase
	reason chain.BlockReason
}

type epochBoundaryReset struct {
	mu             sync.Mutex
	epoch          uint64
	ceiling        narratedCeiling
	repriceWindows func(chain.PhaseSnapshot)
	windows        windowReset
	hosts          hostReset
	lookups        lookupReset
	narrator       hostStatsResetNarrator
	ceilings       pocCeilingNarrator
}

func (r *epochBoundaryReset) observe(snapshot chain.PhaseSnapshot) {
	r.repriceWindows(snapshot)
	r.narrateCeiling(snapshot)
	if !r.crossed(snapshot.EffectiveEpochIndex) {
		return
	}
	windowPairs, cutOff := r.windows.ResetAll()
	withheld := r.hosts.ResetHostStats()
	r.lookups.ResetLookupRefusals()
	r.narrator.HostStatsReset(snapshot.EffectiveEpochIndex, windowPairs, withheld, cutOff)
}

func (r *epochBoundaryReset) narrateCeiling(snapshot chain.PhaseSnapshot) {
	current := narratedCeiling{phase: pocPhaseOf(snapshot), reason: snapshot.BlockReason}
	r.mu.Lock()
	previous := r.ceiling
	r.ceiling = current
	r.mu.Unlock()

	switch {
	case current.phase.Armed() && (!previous.phase.Armed() || current.reason != previous.reason):
		r.ceilings.PoCCeilingArmed(string(current.reason), string(current.phase.Source), hostsWeighed(participantWeightsOf(snapshot)))
	case current.phase.Armed() && current.phase.Source != previous.phase.Source:
		r.ceilings.PoCCeilingSourceChanged(string(previous.phase.Source), string(current.phase.Source), snapshot.LastError)
	case !current.phase.Armed() && previous.phase.Armed():
		r.ceilings.PoCCeilingLifted(string(previous.reason))
	}
}

func (r *epochBoundaryReset) crossed(epoch uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch == chain.EpochIndexUnknown || epoch <= r.epoch {
		return false
	}
	previous := r.epoch
	r.epoch = epoch
	return previous != chain.EpochIndexUnknown
}

func subscribeEpochBoundaryReset(observer *chain.PhaseObserver, participants *limits.ParticipantLimiter, hosts *perf.Tracker, races *engine.Engine, events *journal.Journal) {
	observer.Subscribe((&epochBoundaryReset{
		repriceWindows: func(snapshot chain.PhaseSnapshot) {
			participants.ObserveModels(contextWindowsOf(snapshot))
			participants.ObserveWeights(participantWeightsOf(snapshot), pocPhaseOf(snapshot))
		},
		windows: participants, hosts: hosts, lookups: races, narrator: events, ceilings: events,
	}).observe)
}

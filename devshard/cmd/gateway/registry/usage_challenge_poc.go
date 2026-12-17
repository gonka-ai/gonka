package registry

import (
	"devshard/cmd/gateway/chain"
	"devshard/user"
)

// pocActivityWatcher is satisfied by *chain.PhaseObserver.
type pocActivityWatcher interface {
	WatchPoCActivity(window chain.PoCWindow, done func(chain.PoCActivity)) bool
}

type emptyStreamPoC struct{ observer pocActivityWatcher }

// NewEmptyStreamPoC decides from observed chain facts whether proof of compute explains an empty stream.
func NewEmptyStreamPoC(observer pocActivityWatcher) user.UsageChallengePoC {
	return emptyStreamPoC{observer: observer}
}

func (p emptyStreamPoC) CheckEmptyStream(check user.UsageChallengePoCCheck, done func(user.UsageChallengePoCResult)) bool {
	window := chain.PoCWindow{Participant: check.Participant, StartedAt: check.StartedAt, CompletedAt: check.CompletedAt}
	return p.observer.WatchPoCActivity(window, func(activity chain.PoCActivity) {
		switch activity {
		case chain.PoCGenerationStarted, chain.PoCParticipantChallenged:
			done(user.UsageChallengePoCExplains)
		case chain.PoCActivityNone:
			done(user.UsageChallengePoCDoesNotExplain)
		default:
			done(user.UsageChallengePoCUnknown)
		}
	})
}

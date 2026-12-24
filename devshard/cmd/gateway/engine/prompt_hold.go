package engine

import "time"

// PromptRecheckDelay is how long a vote that waits with its race's prompt goes before asking again whether it still needs it. See ../docs/race.md, "What a waiting vote holds".
const PromptRecheckDelay = 15 * time.Second

// PromptShedder is a poster that carries the race's prompt and can vote without it, once no vote on the nonces can read it. See ../docs/race.md, "What a waiting vote holds".
type PromptShedder interface {
	WithoutPrompt(nonces []uint64) (poster TimeoutPoster, shed bool)
}

// ShedPrompt returns the poster to vote on the nonces with, and whether it still carries the prompt.
func ShedPrompt(poster TimeoutPoster, nonces ...uint64) (lightest TimeoutPoster, carriesPrompt bool) {
	shedder, canShed := poster.(PromptShedder)
	if !canShed {
		return poster, false
	}
	if withoutPrompt, shed := shedder.WithoutPrompt(nonces); shed {
		return withoutPrompt, false
	}
	return poster, true
}

type raceVoter struct {
	poster     TimeoutPoster
	mediaBytes int
	holdPrompt func() (release func())
}

type groupVoter struct {
	raceVoter
	steps         []TimeoutStep
	carriesPrompt bool
	releasePrompt func()
}

func (v raceVoter) forGroup(steps []TimeoutStep) groupVoter {
	poster, carriesPrompt := ShedPrompt(v.poster, nonces(steps)...)
	if !carriesPrompt {
		return groupVoter{raceVoter: raceVoter{poster: poster}, steps: steps, releasePrompt: func() {}}
	}
	group := groupVoter{raceVoter: v, steps: steps, carriesPrompt: true, releasePrompt: func() {}}
	if v.holdPrompt != nil {
		group.releasePrompt = v.holdPrompt()
	}
	return group
}

func (g groupVoter) due() time.Time { return earliestDue(g.steps, g.poster) }

func (g groupVoter) waitsWithPrompt(now time.Time) bool { return g.carriesPrompt && g.due().After(now) }

func (g groupVoter) wakesAt(recheck time.Time) time.Time {
	if g.waitsWithPrompt(recheck) {
		return recheck
	}
	return g.due()
}

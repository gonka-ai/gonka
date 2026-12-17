package chain

import (
	"context"
	"sync"
	"time"
)

const pocActivityTimeout = 3 * time.Minute

// PoCActivity is what the observer found out about proof of compute around one request.
type PoCActivity uint8

const (
	PoCActivityUnknown PoCActivity = iota
	PoCGenerationStarted
	PoCParticipantChallenged
	PoCActivityNone
)

// PoCWindow is the participant that served a request and when it ran.
type PoCWindow struct {
	Participant string
	StartedAt   time.Time
	CompletedAt time.Time
}

type pocChallengeReader interface {
	ParticipantUnderPoCChallenge(ctx context.Context, participant string) (bool, error)
}

type pocWatchRun struct {
	ctx     context.Context
	watches sync.WaitGroup
}

type pocPhases struct {
	mu           sync.Mutex
	changed      chan struct{}
	latest       time.Time
	previous     time.Time
	epoch        pocGeneration
	confirmation pocGeneration
}

type pocGeneration struct {
	active    bool
	startedAt time.Time
}

func (g *pocGeneration) observe(active bool, at time.Time) {
	if active && !g.active {
		g.startedAt = at
	}
	g.active = active
}

// observe records a successful phase read even when the same refresh later fails to read weights.
func (p *pocPhases) observe(startedAt time.Time, snapshot PhaseSnapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.previous, p.latest = p.latest, startedAt
	p.epoch.observe(snapshot.EpochPhase == EpochPhasePoCGenerate, snapshot.LastUpdatedAt)
	p.confirmation.observe(snapshot.ConfirmationPoCPhase == ConfirmationPoCGeneration, snapshot.LastUpdatedAt)
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

func (p *pocPhases) after(window PoCWindow) (ready, generationStarted bool, changed <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.changed == nil {
		p.changed = make(chan struct{})
	}
	started := p.epoch.startedAt.After(window.StartedAt) || p.confirmation.startedAt.After(window.StartedAt)
	return p.previous.After(window.CompletedAt), started, p.changed
}

// WatchPoCActivity starts a wait owned by the active phase observer. Stop joins its callback.
func (o *PhaseObserver) WatchPoCActivity(window PoCWindow, done func(PoCActivity)) bool {
	o.lifecycleMu.Lock()
	defer o.lifecycleMu.Unlock()
	run := o.pocWatchRun
	if run == nil || run.ctx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(run.ctx, pocActivityTimeout)
	run.watches.Go(func() {
		defer cancel()
		done(o.pocActivity(ctx, window))
	})
	return true
}

func (o *PhaseObserver) pocActivity(ctx context.Context, window PoCWindow) PoCActivity {
	for ctx.Err() == nil {
		ready, started, changed := o.pocPhases.after(window)
		if ready {
			if started {
				return PoCGenerationStarted
			}
			return o.pocChallengeActivity(ctx, window.Participant)
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
	return PoCActivityUnknown
}

func (o *PhaseObserver) pocChallengeActivity(ctx context.Context, participant string) PoCActivity {
	reader, ok := o.chain.(pocChallengeReader)
	if !ok || participant == "" {
		return PoCActivityUnknown
	}
	for ctx.Err() == nil {
		readContext, cancel := o.chainReadContext(ctx)
		active, err := reader.ParticipantUnderPoCChallenge(readContext, participant)
		cancel()
		if err == nil && ctx.Err() == nil {
			if active {
				return PoCParticipantChallenged
			}
			return PoCActivityNone
		}
		timer := time.NewTimer(o.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return PoCActivityUnknown
}

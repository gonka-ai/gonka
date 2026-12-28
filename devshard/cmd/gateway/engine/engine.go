package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"devshard/cmd/gateway/affinity"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/perf"
	"devshard/cmd/gateway/timeouts"
)

// Errors the engine returns. See README.md, "Errors the engine returns".
var (
	ErrStopped           = errors.New("engine stopped")
	ErrAllAttemptsFailed = errors.New("every attempt failed")
	ErrHostsUnavailable  = errors.New("every host refused the request as unavailable")
	ErrPoCTookTheHosts   = fmt.Errorf("%w: proof of compute started on every host the request reached", ErrHostsUnavailable)
)

const (
	crownDenialStrikes         = 3
	refusedVoteFirstRetryDelay = 30 * time.Second
	refusedVoteRetries         = 4
	firstVoteRound             = 0
)

// hostTracker is satisfied by *perf.Tracker.
type hostTracker interface {
	hostPerf
	RecordSample(sample perf.Sample)
}

// hostWindows is satisfied by *limits.ParticipantLimiter; neither Acquire nor a release is on it. See rules.md, "5. The slot and the escrow hold are taken with the nonce, and given back after the vote".
type hostWindows interface {
	OnResult(result limits.Result)
	CountRefusal(participant, model string, launchedAt time.Time)
}

type raceMetrics interface {
	RecordRace(outcome RaceOutcome)
	RecordAwaitedFinish(outcome RaceOutcome, attempt AttemptOutcome)
	RecordTimeout(event TimeoutEvent)
	RecordClassifyOverflow(participant, model string)
}

// raceLedger runs on the client's response path, so it must return without waiting on its storage.
type raceLedger interface {
	RecordRequest(outcome RaceOutcome)
}

// escrowLifecycle is called on the response path, so an implementation must mark and return, not reach the chain.
type escrowLifecycle interface {
	OnEscrowMissing(escrowID string)
}

// escrowTargets is the dispatch boundary main wires; resolving a target also takes a hold that outlives the race.
type escrowTargets interface {
	Target(escrowID string) (target DispatchTarget, release func(), ok bool)
}

// Deps is what an engine is wired to. See README, "Timeout votes", for why Timeouts is resolved per race.
type Deps struct {
	Picker    picker
	Targets   escrowTargets
	Windows   hostWindows
	Perf      hostTracker
	Snapshots snapshotSource
	Config    *config.Holder
	Metrics   raceMetrics
	Ledger    raceLedger
	Lifecycle escrowLifecycle
	Journal   raceJournal
	Affinity  hostMemory

	Suspicious func(participant string) bool

	Timeouts  func(escrowID string, params any) (TimeoutPoster, bool)
	OwedVotes owedVoteBook
	// Schedule posts execution and refusal votes. Nil posts none; miss claims stay on the settle queue.
	Schedule *timeouts.Schedule

	Now   func() time.Time
	Timer func() raceTimer

	E2E E2EOverrides
}

// Request is one client request as a race sees it; OnEscrow fires at the last moment a header can still be set, OnOutcome receives the final outcome of a race that ran, once, and Run calls OnFinished exactly once, after the race's last report.
type Request struct {
	RequestID               string
	Model                   string
	Escrow                  string
	InputTokens             uint64
	InputTokensSource       filters.InputTokensSource
	InputTokensFromBytes    uint64
	InputBytes              uint64
	OutputTokens            uint64
	ClientStream            bool
	EmptyAnswerCountsTokens bool
	AffinityKey             affinity.Key
	SessionDigest           affinity.Key
	IssuedSession           string

	Params any

	OnEscrow   func(escrowID string)
	OnOutcome  func(outcome RaceOutcome)
	OnFinished func()
}

// Engine admits races and is the barrier that outlives them. See race.md, "Stop".
type Engine struct {
	deps           Deps
	carry          *carryBudget
	prefixBudget   *carryBudget
	fleets         *fleetsByModel
	crown          *crownStrikes
	lookups        *lookupRefusals
	settles        *settleQueue
	heldFinishes   *heldFinishes
	stopping       context.Context
	cancelStopping context.CancelFunc

	mu      sync.Mutex
	stopped bool
	tracked sync.WaitGroup
}

// NewEngine refuses a dependency set it cannot race with, rather than panicking on the first request.
func NewEngine(deps Deps) (*Engine, error) {
	switch {
	case deps.Config == nil:
		return nil, errors.New("engine: Config is required")
	case deps.Picker == nil:
		return nil, errors.New("engine: Picker is required")
	case deps.Targets == nil:
		return nil, errors.New("engine: Targets is required")
	case deps.Windows == nil:
		return nil, errors.New("engine: Windows is required")
	case deps.Perf == nil:
		return nil, errors.New("engine: Perf is required")
	case deps.Snapshots == nil:
		return nil, errors.New("engine: Snapshots is required")
	}
	clock := deps.Now
	if clock == nil {
		clock = time.Now
	}
	stopping, cancelStopping := context.WithCancel(context.Background())
	return &Engine{
		deps:           deps,
		carry:          newCarryBudget(deps.Config.Load().Stream),
		prefixBudget:   newPrefixBudget(),
		fleets:         newFleetsByModel(),
		crown:          newCrownStrikes(deps.Journal),
		lookups:        newLookupRefusals(),
		settles:        newSettleQueue(clock),
		heldFinishes:   newHeldFinishes(),
		stopping:       stopping,
		cancelStopping: cancelStopping,
	}, nil
}

// Run races one request to a single winner and streams that winner's bytes to client. See README, "From pick to report".
func (e *Engine) Run(ctx context.Context, request Request, client io.Writer) (RaceOutcome, error) {
	request.OnFinished = finishOnce(request.OnFinished)
	registration := e.admit()
	if registration == nil {
		request.OnFinished()
		return RaceOutcome{}, ErrStopped
	}
	// A panicking race still owes the barrier its release. See race.md, "Stop".
	defer func() {
		if panicked := recover(); panicked != nil {
			registration.release()
			request.OnFinished()
			panic(panicked)
		}
	}()
	settings := e.deps.Config.Load()
	outcome, err := runRace(ctx, e.raceDeps(settings, request, registration), raceRequest{Request: request, Client: client})
	if err != nil {
		return outcome, err
	}
	return outcome, outcome.Failure()
}

func finishOnce(finished func()) func() {
	if finished == nil {
		return func() {}
	}
	return sync.OnceFunc(finished)
}

// OwedTimeoutVotes reports the votes taken and not yet posted. See race.md, "The timeout-vote queue".
func (e *Engine) OwedTimeoutVotes() int64 { return e.settles.Owed() }

// ResetLookupRefusals forgets every host's run of escrow-lookup refusals, as a restart does.
func (e *Engine) ResetLookupRefusals() { e.lookups.reset() }

// Stop returns once every race it admitted has posted its due votes and handed the rest on. See race.md, "Stop".
func (e *Engine) Stop() {
	e.mu.Lock()
	e.stopped = true
	e.mu.Unlock()
	e.cancelStopping()
	e.tracked.Wait()
	if e.deps.Schedule != nil {
		e.deps.Schedule.Stop(context.Background())
	}
}

func (e *Engine) policy(settings config.Engine) EscalationPolicy {
	return PolicyFor(settings, e.deps.E2E)
}

// admit registers a race before it starts, returning nil once the engine is stopped. See race.md, "Stop".
func (e *Engine) admit() *raceRegistration {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return nil
	}
	e.tracked.Add(1)
	return &raceRegistration{engine: e}
}

// raceRegistration is one race's place in the Stop barrier; releasing is idempotent. See README, "The Stop barrier and the escrow hold".
type raceRegistration struct {
	engine   *Engine
	released atomic.Bool

	mu         sync.Mutex
	escrowHold func()
	target     DispatchTarget
	claims     map[uint64]func()
	barrier    atomic.Bool
}

// holdEscrow keeps the first hold for as long as the vote is owed; a later one counts the same escrow and goes back.
func (r *raceRegistration) holdEscrow(release func()) {
	if release == nil {
		return
	}
	r.mu.Lock()
	if r.escrowHold == nil && !r.released.Load() {
		r.escrowHold, release = release, nil
	}
	r.mu.Unlock()
	if release != nil {
		release()
	}
}

func (r *raceRegistration) holdTarget(target DispatchTarget, release func()) {
	r.mu.Lock()
	if r.target == nil {
		r.target = target
	}
	r.mu.Unlock()
	r.holdEscrow(release)
}

func (r *raceRegistration) nonceFinished(nonce uint64) bool {
	r.mu.Lock()
	target := r.target
	r.mu.Unlock()
	return target != nil && target.NonceFinished(nonce)
}

func (r *raceRegistration) keepClaim(nonce uint64, release func()) {
	if release == nil {
		return
	}
	r.mu.Lock()
	if r.claims == nil {
		r.claims = map[uint64]func(){}
	}
	if !r.released.Load() {
		r.claims[nonce] = release
		release = nil
	}
	r.mu.Unlock()
	if release != nil {
		release()
	}
}

func (r *raceRegistration) releaseClaim(nonce uint64) {
	r.mu.Lock()
	release := r.claims[nonce]
	delete(r.claims, nonce)
	r.mu.Unlock()
	if release != nil {
		release()
	}
}

// releaseBarrier lets Stop return once this race has registered its votes.
// The escrow hold stays until release.
func (r *raceRegistration) releaseBarrier() {
	if r.barrier.CompareAndSwap(false, true) {
		r.engine.tracked.Done()
	}
}

func (r *raceRegistration) release() {
	if !r.released.CompareAndSwap(false, true) {
		r.releaseBarrier()
		return
	}
	r.mu.Lock()
	hold := r.escrowHold
	r.escrowHold = nil
	claims := r.claims
	r.claims = nil
	r.mu.Unlock()
	if hold != nil {
		hold()
	}
	for _, release := range claims {
		release()
	}
	r.releaseBarrier()
}

// heldTargets hands the coordinator a plain target and parks its hold on the registration.
type heldTargets struct {
	escrows      escrowTargets
	registration *raceRegistration
}

func (h heldTargets) Target(escrowID string) (DispatchTarget, bool) {
	target, release, ok := h.escrows.Target(escrowID)
	if !ok {
		return nil, false
	}
	h.registration.holdTarget(target, release)
	return target, true
}

func (e *Engine) raceDeps(settings *config.Config, request Request, registration *raceRegistration) raceDeps {
	settings = settings.For(request.Model)
	return raceDeps{
		Picker:       e.deps.Picker,
		Targets:      heldTargets{escrows: e.deps.Targets, registration: registration},
		Limiter:      e.deps.Windows,
		Perf:         e.deps.Perf,
		Crown:        suspicionGate{pinned: e.deps.Suspicious, strikes: e.crown},
		Snapshots:    e.deps.Snapshots,
		Policy:       e.policy(settings.Engine),
		Modes:        settings.Modes,
		DrainTimeout: DrainTimeoutFromConfig(settings.Stream),
		Classify:     e.classify(request.Model, request.EmptyAnswerCountsTokens),
		PrefixBudget: e.prefixBudget,
		Fleet:        e.fleets.forModel(request.Model),
		Now:          e.deps.Now,
		Timer:        e.deps.Timer,
		Journal:      e.deps.Journal,
		Affinity:     e.deps.Affinity,

		ModelContextLength: settings.Limits.ContextLength(e.deps.Snapshots.Snapshot().Models[request.Model].MaxModelLen),

		Hold: registration.holdEscrow,
		Claim: func(escrowID string, nonce uint64) func() {
			if e.deps.Schedule == nil {
				return nil
			}
			return e.deps.Schedule.Claim(escrowID, nonce)
		},
		KeepClaim: registration.keepClaim,
		Report: func(outcome RaceOutcome) {
			e.record(outcome, request.Params, registration)
			if request.OnOutcome != nil {
				request.OnOutcome(outcome)
			}
			request.OnFinished()
		},
	}
}

// suspicionGate folds the operator's manual pins into the automatic crowning penalty. See race.md, "Crown denial".
type suspicionGate struct {
	pinned  func(participant string) bool
	strikes *crownStrikes
}

func (g suspicionGate) Denied(participant, model string) bool {
	return (g.pinned != nil && g.pinned(participant)) || g.strikes.Denied(participant, model)
}

func (g suspicionGate) Observe(participant, model string, contentless bool) {
	g.strikes.Observe(participant, model, contentless)
}

func (e *Engine) classify(model string, emptyAnswerCountsTokens bool) func(string) streamClassifier {
	return func(participant string) streamClassifier {
		return newSSEClassifier(e.carry, participant, emptyAnswerCountsTokens, func() {
			if e.deps.Metrics != nil {
				e.deps.Metrics.RecordClassifyOverflow(participant, model)
			}
		})
	}
}

// latencyPressure reads how far a host sits above its own best, in the windows' vocabulary. See capacity.md, "The participant limiter: IOCW".
func latencyPressure(tracker hostPerf, participant, model string) limits.Pressure {
	observed := tracker.Pressure(participant, model)
	return limits.Pressure{Input: observed.FirstContent, Output: observed.Decode}
}

// record translates one outcome into every consumer's vocabulary, applying the exemption ladder once. See rules.md, "2. Exactly one outcome and exactly one winner per race, on every path".
func (e *Engine) record(outcome RaceOutcome, params any, registration *raceRegistration) {
	for index, attempt := range outcome.Attempts {
		outcome.Attempts[index] = e.lookups.judge(attempt, outcome.Model)
	}
	for _, attempt := range outcome.Attempts {
		e.recordSample(outcome, attempt, registration)
		if outcome.overranReservation(attempt) {
			e.deps.Perf.RecordOutputOverrun(attempt.Participant, outcome.Model)
		}
		if verdict, moves := outcome.Verdict(attempt); moves {
			e.deps.Windows.OnResult(limits.Result{
				Participant: attempt.Participant,
				Model:       outcome.Model,
				Verdict:     verdict,
				Carried:     limits.TokenCost{Input: int64(outcome.InputTokens), Output: int64(outcome.OutputTokens)},
				Pressure:    latencyPressure(e.deps.Perf, attempt.Participant, outcome.Model),
				LaunchedAt:  attempt.LaunchedAt,
			})
		}
	}
	if e.deps.Metrics != nil {
		e.deps.Metrics.RecordRace(outcome)
	}
	// Marked before the row is queued, so an observer that has seen the row has also seen the mark.
	if e.deps.Lifecycle != nil && outcome.Lifecycle.EscrowMissing && outcome.EscrowID != "" {
		e.deps.Lifecycle.OnEscrowMissing(outcome.EscrowID)
	}
	if e.deps.Ledger != nil {
		e.deps.Ledger.RecordRequest(outcome)
	}
	e.settle(outcome, params, registration)
}

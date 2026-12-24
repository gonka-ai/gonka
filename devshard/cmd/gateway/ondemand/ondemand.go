// Package ondemand has finished answers validated by another host and follows each one to its verdict. See README.md.
package ondemand

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/store"
	"devshard/host"
	"devshard/logging"
	"devshard/types"
)

// Session is one escrow's session as a validation uses it.
type Session interface {
	Inference(id uint64) (types.InferenceRecord, bool)
	SealedInference(id uint64) (types.InferenceRecord, bool)
	SnapshotStateNoInferences() types.EscrowState
	HostParticipantKeyList() []string
	VoteThreshold() uint32
	RequestValidation(ctx context.Context, hostIdx int, inferenceID uint64) (host.OnDemandAnswer, error)
	CollectVerdicts(ctx context.Context, inferenceIDs map[uint64]struct{}) (map[string]bool, error)
}

// Escrows holds a session open while a step uses it.
type Escrows interface {
	HoldSession(escrowID string) (Session, func(), bool)
}

// Store keeps the validations; *store.Store satisfies it.
type Store interface {
	SaveOnDemandValidation(ctx context.Context, validation store.OnDemandValidation, knownRequests int64) (bool, error)
	FindOnDemandValidation(ctx context.Context, escrowID string, nonce uint64) (store.OnDemandValidation, bool, error)
	UnsettledOnDemandValidations(ctx context.Context) ([]store.OnDemandValidation, error)
	DeleteOnDemandValidationsBefore(ctx context.Context, cutoff time.Time) error
}

// Recorder counts finished validations; *metrics.OnDemandValidationRecorder satisfies it.
type Recorder interface {
	Finished(state store.OnDemandState)
	Invalid(executor string)
}

// Narrator writes one line per finished validation; *journal.Journal satisfies it.
type Narrator interface {
	OnDemandValidationFinished(validation store.OnDemandValidation)
}

type Deps struct {
	Store     Store
	Escrows   Escrows
	Recorder  Recorder
	Narrator  Narrator
	Retention time.Duration
	Now       func() time.Time
}

// Service owns the on-demand validations. Its loop works from the stored rows, so a restart goes on where the last step ended.
type Service struct {
	deps       Deps
	requesting sync.Mutex
	stop       context.CancelFunc
	done       chan struct{}
}

func New(deps Deps) *Service { return &Service{deps: deps} }

func (s *Service) Find(ctx context.Context, escrowID string, nonce uint64) (store.OnDemandValidation, bool, error) {
	return s.deps.Store.FindOnDemandValidation(ctx, escrowID, nonce)
}

// Request opens a validation, or opens it again after a result that another host may still overturn. A validation that is running or final is returned as it is, and so is one that no host can take any more. A first request that late gets a closed row and counts nothing.
func (s *Service) Request(ctx context.Context, escrowID string, nonce uint64) (store.OnDemandValidation, error) {
	s.requesting.Lock()
	defer s.requesting.Unlock()
	validation, known, err := s.Find(ctx, escrowID, nonce)
	if err != nil {
		return store.OnDemandValidation{}, err
	}
	if known && (validation.Final || !finished(validation.State)) {
		return validation, nil
	}
	session, release, held := s.deps.Escrows.HoldSession(escrowID)
	if !held {
		return store.OnDemandValidation{}, fmt.Errorf("%w: %s", ErrUnknownEscrow, escrowID)
	}
	defer release()
	record, sealed, found := findRecord(session, nonce)
	if !found {
		return store.OnDemandValidation{}, fmt.Errorf("%w: escrow %s nonce %d", ErrUnknownAnswer, escrowID, nonce)
	}
	escrow := session.SnapshotStateNoInferences()
	now := s.deps.Now()
	deadline := verdictDeadline(record, escrow.Config, now)
	tooLate := sealed || escrow.Phase != types.PhaseActive || !now.Before(deadline)
	if known && tooLate {
		return validation, nil
	}
	previousRequests := validation.Requests
	if !known {
		validation = store.OnDemandValidation{
			EscrowID: escrowID, Nonce: nonce, HostAnswers: map[string]string{},
			Executor: participantOf(session, escrow.Group, record.ExecutorSlot),
		}
	}
	validation.RequestedAt, validation.UpdatedAt, validation.Deadline = now, now, deadline
	if tooLate {
		s.closeLateRequest(session, &validation)
	} else {
		openRound(&validation, escrow.Group, record)
	}
	saved, err := s.deps.Store.SaveOnDemandValidation(ctx, validation, previousRequests)
	if err != nil {
		return store.OnDemandValidation{}, err
	}
	if !saved {
		validation, _, err = s.Find(ctx, escrowID, nonce)
	}
	return validation, err
}

func (s *Service) closeLateRequest(session Session, validation *store.OnDemandValidation) {
	validation.State = store.OnDemandWaiting
	s.judge(session, validation)
	if validation.State == store.OnDemandWaiting {
		closeUndecided(validation, store.OnDemandNoteTooLate)
	}
}

// Start runs a step every stepInterval until ctx ends or Stop is called.
func (s *Service) Start(ctx context.Context) {
	loopCtx, stop := context.WithCancel(ctx)
	s.stop, s.done = stop, make(chan struct{})
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(stepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				s.step(loopCtx)
			}
		}
	}()
}

// Stop ends the loop and waits for the step in progress. It does nothing for a service that never started.
func (s *Service) Stop() {
	if s.stop == nil {
		return
	}
	s.stop()
	<-s.done
}

func stopped(ctx context.Context) bool {
	// A step that ran out of time ends with DeadlineExceeded and is still worth a line.
	return errors.Is(ctx.Err(), context.Canceled)
}

func (s *Service) step(ctx context.Context) {
	validations, err := s.deps.Store.UnsettledOnDemandValidations(ctx)
	if err != nil {
		if !stopped(ctx) {
			logging.Error("on-demand validations not read", logkey.Subsystem, "on_demand_validation", logkey.Error, err)
		}
		return
	}
	byEscrow := make(map[string][]store.OnDemandValidation)
	for _, validation := range validations {
		byEscrow[validation.EscrowID] = append(byEscrow[validation.EscrowID], validation)
	}
	var running errgroup.Group
	running.SetLimit(concurrentEscrows)
	for escrowID, ofEscrow := range byEscrow {
		running.Go(func() error {
			s.stepEscrow(ctx, escrowID, ofEscrow)
			return nil
		})
	}
	_ = running.Wait()
	if err := s.deps.Store.DeleteOnDemandValidationsBefore(ctx, s.deps.Now().Add(-s.deps.Retention)); err != nil && !stopped(ctx) {
		logging.Error("old on-demand validations not deleted", logkey.Subsystem, "on_demand_validation", logkey.Error, err)
	}
}

func (s *Service) stepEscrow(ctx context.Context, escrowID string, validations []store.OnDemandValidation) {
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	session, release, held := s.deps.Escrows.HoldSession(escrowID)
	if !held {
		s.closeOverdue(ctx, validations)
		return
	}
	defer release()
	now := s.deps.Now()
	followed := make(map[uint64]struct{})
	for _, validation := range validations {
		if !finished(validation.State) && now.Before(validation.Deadline) {
			followed[validation.Nonce] = struct{}{}
		}
	}
	var reachable map[string]bool
	if len(followed) > 0 && session.SnapshotStateNoInferences().Phase == types.PhaseActive {
		var err error
		if reachable, err = session.CollectVerdicts(ctx, followed); err != nil && !stopped(ctx) {
			logging.Warn("verdicts of on-demand validations not collected", logkey.Subsystem, "on_demand_validation", logkey.Escrow, escrowID, logkey.Error, err)
		}
	}
	var advancing errgroup.Group
	advancing.SetLimit(validationsAtOnce)
	for _, validation := range validations {
		advancing.Go(func() error {
			s.advance(ctx, session, validation, reachable)
			return nil
		})
	}
	_ = advancing.Wait()
}

func (s *Service) closeOverdue(ctx context.Context, validations []store.OnDemandValidation) {
	for _, validation := range validations {
		if validation.State != store.OnDemandWaiting || s.deps.Now().Before(validation.Deadline) {
			continue
		}
		before := validation
		closeUndecided(&validation, store.OnDemandNoteEscrowClosed)
		s.save(ctx, before, validation)
	}
}

// EscrowClosing takes the last look at an escrow's validations. The registry calls it when an escrow leaves routing and again once finalize has settled every record; only the second call decides.
func (s *Service) EscrowClosing(escrowID string, session Session) {
	if session.SnapshotStateNoInferences().Phase == types.PhaseActive {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepTimeout)
	defer cancel()
	validations, err := s.deps.Store.UnsettledOnDemandValidations(ctx)
	if err != nil {
		logging.Error("on-demand validations not read", logkey.Subsystem, "on_demand_validation", logkey.Escrow, escrowID, logkey.Error, err)
		return
	}
	validations = slices.DeleteFunc(validations, func(validation store.OnDemandValidation) bool { return validation.EscrowID != escrowID })
	for _, validation := range validations {
		before := validation
		s.judge(session, &validation)
		s.save(ctx, before, validation)
	}
}

func (s *Service) save(ctx context.Context, before, after store.OnDemandValidation) {
	if reflect.DeepEqual(before, after) {
		return
	}
	// The end of a step or a stop must not lose what the step learned.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	after.UpdatedAt = s.deps.Now()
	saved, err := s.deps.Store.SaveOnDemandValidation(ctx, after, before.Requests)
	if err != nil {
		logging.Error("on-demand validation not saved", logkey.Subsystem, "on_demand_validation", logkey.Escrow, after.EscrowID, logkey.Nonce, after.Nonce, logkey.Error, err)
		return
	}
	if !saved {
		return
	}
	if after.State != before.State && finished(after.State) {
		s.deps.Recorder.Finished(after.State)
		s.deps.Narrator.OnDemandValidationFinished(after)
	}
	if foundInvalid(before, after) {
		s.deps.Recorder.Invalid(after.Executor)
	}
}

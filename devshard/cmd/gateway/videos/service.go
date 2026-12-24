package videos

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sync"
	"time"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store"
	"devshard/logging"
	"devshard/user"
)

const (
	pollInterval   = 5 * time.Second
	firstSendGrace = 2 * time.Second
	recordAge      = 7 * 24 * time.Hour

	unknownHostURL = ""
	neverRepeated  = ""
)

// What a client is told instead of a video. ErrHostUnreachable and ErrRecordsUnusable stand in for a cause that is only logged, because it names the host, the escrow and the nonce.
var (
	ErrHostsFull       = errors.New("every host is already generating as many videos as it may")
	ErrHostUnreachable = errors.New("the host that keeps this video cannot be reached")
	ErrRecordsUnusable = errors.New("the gateway cannot use its records of videos now")
	ErrStopped         = errors.New("the gateway is shutting down")

	errNotAnInference = errors.New("the scheduler committed something that is not an inference")
	errEscrowGone     = errors.New("the escrow closed while the video was being started")
)

// Picker commits a nonce for a request on a host it chooses; *scheduler.Scheduler satisfies it.
type Picker interface {
	Pick(ctx context.Context, request scheduler.RequestProfile) (scheduler.Assignment, error)
}

// Escrows is the live escrow set; *registry.Registry satisfies it.
type Escrows interface {
	AcquireCommitted(escrowID string) (registry.EscrowSession, func(), bool)
	HoldForVote(escrowID string) (registry.EscrowSession, func(), bool)
}

// Records keeps the videos over a restart; *store.Store satisfies it.
type Records interface {
	Devshard(ctx context.Context, escrowID string) (store.DevshardRecord, bool, error)
	SaveVideo(ctx context.Context, video store.VideoRecord) error
	Video(ctx context.Context, id string) (store.VideoRecord, bool, error)
	UnfinishedVideos(ctx context.Context) ([]store.VideoRecord, error)
	DeleteVideo(ctx context.Context, id string) error
	DeleteVideosBefore(ctx context.Context, moment time.Time) error
}

// HostVideos is a host's own API for a video; *Hosts satisfies it.
type HostVideos interface {
	State(ctx context.Context, video store.VideoRecord) (HostState, error)
	Content(ctx context.Context, video store.VideoRecord, byteRange string) (*http.Response, error)
	Delete(ctx context.Context, video store.VideoRecord) error
}

// Voter settles a nonce no host took; warmup.Voter satisfies it.
type Voter interface {
	Settle(ctx context.Context, escrowID, model string, params user.InferenceParams, nonce uint64, acknowledged bool) (posted engine.TimeoutEvent, voted bool)
}

// Events files how a video ended in the ledger and the log; *journal.Journal satisfies it.
type Events interface {
	ProbeRecorded(escrowID string, attempt accounting.Attempt)
	VideoFinished(result Result)
}

// Result is how one video ended.
type Result struct {
	ID          string
	Escrow      string
	Participant string
	Model       string
	Nonce       uint64
	Status      store.VideoStatus
	Failure     store.VideoFailure
	Tokens      uint64
	Total       time.Duration
	Err         error
}

// Deps is everything the service needs.
type Deps struct {
	Picker  Picker
	Escrows Escrows
	Records Records
	Hosts   HostVideos
	Voter   Voter
	Events  Events
	Now     func() time.Time
}

// Service makes each video with one nonce on one host: no second attempt, no race and no mark on the host's health.
type Service struct {
	deps       Deps
	lifetime   context.Context
	stop       context.CancelFunc
	send       sendFunc
	starting   chan struct{}
	firstSends sync.WaitGroup
	working    sync.WaitGroup

	mu      sync.Mutex
	stopped bool
	making  map[string]store.VideoRecord
}

// New returns a service that has taken up no earlier video yet; Resume does. Only Stop ends its waits for hosts.
func New(deps Deps) *Service {
	lifetime, stop := context.WithCancel(context.Background())
	return &Service{deps: deps, lifetime: lifetime, stop: stop, send: dispatch, starting: make(chan struct{}, 1), making: map[string]store.VideoRecord{}}
}

// Order is a video a client may have: MaxPerHost is how many one host makes at once. An Anonymous order is never a repeat, because callers without a key share one Caller.
type Order struct {
	ID         string
	Caller     string
	Anonymous  bool
	Request    Request
	MaxPerHost int
}

// Create returns the caller's video of the same request if one is being made; otherwise it commits a nonce on a host with room and returns before the video is made. Starts go one at a time, so a host's count holds and the second of two equal orders finds the first.
func (s *Service) Create(ctx context.Context, order Order) (store.VideoRecord, error) {
	body, err := order.Request.hostBody()
	if err != nil {
		return store.VideoRecord{}, err
	}
	select {
	case s.starting <- struct{}{}:
		defer func() { <-s.starting }()
	case <-ctx.Done():
		return store.VideoRecord{}, ctx.Err()
	}
	if s.lifetime.Err() != nil {
		return store.VideoRecord{}, ErrStopped
	}
	requestHash := order.hashOf(body)
	if video, isRepeat := s.beingMade(order.Caller, requestHash); isRepeat {
		return video, nil
	}
	if err := s.deps.Records.DeleteVideosBefore(ctx, s.deps.Now().Add(-recordAge)); err != nil {
		return store.VideoRecord{}, inPlainWords(ErrRecordsUnusable, order.ID, err)
	}

	params := user.InferenceParams{
		Model:       order.Request.Model,
		Prompt:      body,
		InputLength: uint64(len(body)),
		MaxTokens:   order.Request.Tokens(),
		StartedAt:   s.deps.Now().Unix(),
	}
	full := s.fullHosts(order.MaxPerHost)
	assignment, err := s.deps.Picker.Pick(ctx, scheduler.RequestProfile{
		RequestID:      order.ID,
		Model:          params.Model,
		InputBytes:     len(body),
		OutputTokens:   int(params.MaxTokens),
		Exclude:        full,
		StrictExclude:  true,
		OutsideWindows: true,
		Params:         params,
		Burns:          &scheduler.BurnTally{},
	})
	if len(full) > 0 && errors.Is(err, scheduler.ErrNoAvailableHost) {
		return store.VideoRecord{}, ErrHostsFull
	}
	if err != nil {
		return store.VideoRecord{}, err
	}
	return s.start(context.WithoutCancel(ctx), order, requestHash, params, assignment)
}

func (s *Service) start(ctx context.Context, order Order, requestHash string, params user.InferenceParams, assignment scheduler.Assignment) (store.VideoRecord, error) {
	defer assignment.ReleaseEscrow()
	prepared, isInference := assignment.Nonce.(*user.PreparedInference)
	if !isInference {
		assignment.ReleaseHostSlot()
		return store.VideoRecord{}, errNotAnInference
	}
	session, release, held := s.deps.Escrows.AcquireCommitted(assignment.Escrow)
	if !held {
		assignment.ReleaseHostSlot()
		return store.VideoRecord{}, errEscrowGone
	}
	request := order.Request
	video := store.VideoRecord{
		ID: order.ID, Caller: order.Caller, RequestHash: requestHash, Model: request.Model,
		EscrowID: assignment.Escrow, Nonce: prepared.Nonce(), Participant: assignment.Host, HostURL: hostURLOf(session, assignment.Host),
		Width: request.Width, Height: request.Height, Seconds: request.Seconds, FPS: request.FPS, Tokens: params.MaxTokens,
		Status: store.VideoQueued, CreatedAt: time.Unix(params.StartedAt, 0),
	}
	timeouts := session.SnapshotStateNoInferences().Config
	dueAfter := func(seconds int64) time.Time {
		return video.CreatedAt.Add(time.Duration(seconds)*time.Second + user.TimeoutBuffer)
	}
	video.Deadline = dueAfter(timeouts.ExecutionTimeout)
	escrow, _, err := s.deps.Records.Devshard(ctx, assignment.Escrow)
	video.PrivateKeyEnv = escrow.PrivateKeyEnv
	err = inPlainWords(ErrRecordsUnusable, video.ID, errors.Join(err, s.deps.Records.SaveVideo(ctx, video)))
	s.firstSends.Add(1)
	sent := sentVideo{
		video: video, prepared: prepared, params: params, session: session, refusalDue: dueAfter(timeouts.RefusalTimeout),
		sentOnce: func() { assignment.ReleaseHostSlot(); s.firstSends.Done() }, release: release,
	}
	if !s.begin(video, func() { s.make(sent) }) {
		sent.sentOnce()
		release()
		return store.VideoRecord{}, ErrStopped
	}
	return video, err
}

func (s *Service) begin(video store.VideoRecord, work func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return false
	}
	s.making[video.ID] = video
	s.working.Go(work)
	return true
}

// Resume takes up the videos an earlier process left unfinished. Their prompts are gone, so it only follows what the hosts make.
func (s *Service) Resume(ctx context.Context) error {
	unfinished, err := s.deps.Records.UnfinishedVideos(ctx)
	if err != nil {
		return err
	}
	for _, video := range unfinished {
		s.begin(video, func() { s.followUnprompted(video) })
	}
	return nil
}

// Stop gives nonces not sent yet a moment to go out, then ends every wait and returns once nothing here uses a session or the store. The next process resumes the videos.
func (s *Service) Stop() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	allSent := make(chan struct{})
	go func() { defer close(allSent); s.firstSends.Wait() }()
	select {
	case <-allSent:
	case <-time.After(firstSendGrace):
	}
	s.stop()
	s.working.Wait()
	<-allSent
}

func (s *Service) Find(ctx context.Context, id string) (store.VideoRecord, bool, error) {
	video, found, err := s.deps.Records.Video(ctx, id)
	return video, found, inPlainWords(ErrRecordsUnusable, id, err)
}

func (s *Service) Content(ctx context.Context, video store.VideoRecord, byteRange string) (*http.Response, error) {
	answer, err := s.deps.Hosts.Content(ctx, video, byteRange)
	if errors.Is(err, ErrNotOnHost) || errors.Is(err, ErrStillRunning) {
		return nil, err
	}
	return answer, inPlainWords(ErrHostUnreachable, video.ID, err)
}

// Refusal is the host's own words on why it refused the request. They may quote the prompt, so they are read when asked for and never stored.
func (s *Service) Refusal(ctx context.Context, video store.VideoRecord) (string, bool) {
	if video.Failure != store.VideoFailureRequestRefused {
		return "", false
	}
	state, err := s.deps.Hosts.State(ctx, video)
	if err != nil || state.Error == nil {
		return "", false
	}
	return state.Error.Message, true
}

// Delete removes a finished video from its host, then its record. A failed one has no file, so whatever its host answers does not keep the record.
func (s *Service) Delete(ctx context.Context, video store.VideoRecord) error {
	hasFile := video.Status == store.VideoCompleted
	if !hasFile && video.Status != store.VideoFailed {
		return ErrStillRunning
	}
	switch err := s.deps.Hosts.Delete(ctx, video); {
	case hasFile && errors.Is(err, ErrStillRunning):
		return err
	case hasFile && err != nil && !errors.Is(err, ErrNotOnHost):
		return inPlainWords(ErrHostUnreachable, video.ID, err)
	}
	return inPlainWords(ErrRecordsUnusable, video.ID, s.deps.Records.DeleteVideo(ctx, video.ID))
}

func inPlainWords(told error, id string, cause error) error {
	if cause == nil {
		return nil
	}
	if !errors.Is(cause, context.Canceled) {
		logging.Warn("video request failed", logkey.Request, id, logkey.Error, cause)
	}
	return told
}

func (o Order) hashOf(body []byte) string {
	if o.Anonymous {
		return neverRepeated
	}
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func (s *Service) beingMade(caller, requestHash string) (store.VideoRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, video := range s.making {
		if requestHash != neverRepeated && video.Caller == caller && video.RequestHash == requestHash {
			return video, true
		}
	}
	return store.VideoRecord{}, false
}

func (s *Service) fullHosts(maxPerHost int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := make(map[string]int, len(s.making))
	var full []string
	for _, video := range s.making {
		counts[video.Participant]++
		if counts[video.Participant] == maxPerHost {
			full = append(full, video.Participant)
		}
	}
	return full
}

func hostURLOf(session registry.EscrowSession, participant string) string {
	for _, dial := range session.HostDials() {
		if dial.ParticipantKey == participant {
			return dial.URL("")
		}
	}
	return unknownHostURL
}

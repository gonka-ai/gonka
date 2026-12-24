package video

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"common/completionapi"
	"devshard/logging"
)

// The node is asked every askPause, and gets maxDownloadTries tries to hand over a finished file.
const (
	responseObject = "video"
	failureType    = "video_error"

	askPause         = 5 * time.Second
	maxDownloadTries = 12
)

// Failure is why a video was not made. It is stored and served in the response's error field.
type Failure struct {
	Code    int    `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Error leaves the message out of the host's log: an ML node may quote the prompt in a refusal.
func (f *Failure) Error() string { return fmt.Sprintf("video failure %d", f.Code) }

func newFailure(code int, format string, arguments ...any) *Failure {
	return &Failure{Code: code, Type: failureType, Message: shortMessage(fmt.Sprintf(format, arguments...))}
}

// Task is one nonce that asks for a video.
type Task struct {
	EscrowID string
	Nonce    uint64
	Model    string
	Body     []byte
}

// Answer is the response the finish commits to, and the tokens it claims.
type Answer struct {
	Response []byte
	Tokens   uint64
}

// LockNode runs one call on an ML node that serves the model and holds the node until the call returns. After a failed call it tries another node, unless ctx has ended.
type LockNode func(ctx context.Context, run func(endpoint string) (*http.Response, error)) (*http.Response, error)

// Runner generates videos.
type Runner struct {
	library *Library
	client  *http.Client
}

// NewRunner returns a runner that keeps its videos in library.
func NewRunner(library *Library, client *http.Client) *Runner {
	return &Runner{library: library, client: client}
}

// response is the stored answer. Its usage and error fields are where chat completions have them, so the host's recovery reads both kinds the same way.
type response struct {
	ID         string          `json:"id"`
	Object     string          `json:"object"`
	Model      string          `json:"model"`
	Status     Status          `json:"status"`
	Size       string          `json:"size,omitempty"`
	Seconds    uint64          `json:"seconds,omitempty"`
	FPS        uint64          `json:"fps,omitempty"`
	Bytes      int64           `json:"bytes,omitempty"`
	SHA256     string          `json:"sha256,omitempty"`
	Request    json.RawMessage `json:"request,omitempty"`
	Commitment *Commitment     `json:"commitment,omitempty"`
	Usage      *usage          `json:"usage,omitempty"`
	Error      *Failure        `json:"error,omitempty"`
}

type usage struct {
	PromptTokens     uint64 `json:"prompt_tokens"`
	CompletionTokens uint64 `json:"completion_tokens"`
	TotalTokens      uint64 `json:"total_tokens"`
}

// IsFailure reports a stored response of a video that was not made, which the host charges nothing for.
func IsFailure(stored []byte) bool {
	var answer response
	return json.Unmarshal(stored, &answer) == nil && answer.Object == responseObject && answer.Error != nil
}

// CheckClaim holds a finish's tokens against the request and the stored record. It says nothing about the file.
func CheckClaim(body, stored []byte, inputTokens, outputTokens uint64) error {
	var answer response
	if err := json.Unmarshal(stored, &answer); err != nil {
		return fmt.Errorf("read the video's record: %w", err)
	}
	if answer.Object != responseObject {
		return errors.New("the stored answer is not a video's record")
	}
	var price uint64
	if answer.Error == nil {
		if answer.Status != StatusCompleted {
			return fmt.Errorf("the video was finished as %q", answer.Status)
		}
		request, err := ParseRequest(body)
		if err != nil {
			return fmt.Errorf("a video was made for a request every host refuses: %w", err)
		}
		price = request.Tokens()
	}
	if inputTokens != 0 || outputTokens != price {
		return fmt.Errorf("the finish claims %d input and %d output tokens, the video costs %d", inputTokens, outputTokens, price)
	}
	return nil
}

// Generate makes the task's video and keeps the file, or goes on with the one an earlier process ordered. A video that cannot be made is an answer too, at no cost, so the host always has a finish to sign. The error is a broken encoding.
func (r *Runner) Generate(ctx context.Context, task Task, lockNode LockNode) (Answer, error) {
	key := videoKey{task.EscrowID, task.Nonce}
	request, err := ParseRequest(task.Body)
	if err != nil {
		return r.refuse(key, task, newFailure(http.StatusBadRequest, "%s", err))
	}
	request.Model = task.Model

	stored, err := r.library.load(key)
	isKnown := err == nil
	switch {
	case isKnown && stored.isFinished():
		return Answer{Response: stored.Response, Tokens: stored.Tokens}, nil
	case err != nil && !errors.Is(err, ErrNotFound):
		return failureAnswer(key, task, newFailure(http.StatusInternalServerError, "the host cannot read its videos"))
	case isKnown && stored.VideoID == "":
		return r.refuse(key, task, newFailure(http.StatusBadGateway, "the host restarted before the video was made"))
	case !isKnown && !request.fitsRecord():
		return r.refuse(key, task, newFailure(http.StatusBadRequest, "the prompt is too long for a video's record of %d bytes", maxRecordSize))
	}

	if !isKnown {
		stored = job{Prompt: task.Body, State: State{Status: StatusQueued}}
	}
	return r.makeAndRecord(ctx, key, task, request, stored, lockNode)
}

// refuse answers a task that never reaches the ML node, and keeps the answer so its owner can read why.
func (r *Runner) refuse(key videoKey, task Task, failure *Failure) (Answer, error) {
	answer, err := failureAnswer(key, task, failure)
	if err != nil {
		return Answer{}, err
	}
	r.record(key, job{State: State{Status: StatusFailed, Error: failure}, Response: answer.Response})
	return answer, nil
}

func (r *Runner) makeAndRecord(ctx context.Context, key videoKey, task Task, request Request, stored job, lockNode LockNode) (Answer, error) {
	started := time.Now()
	state, err := r.run(ctx, key, request, &stored, lockNode)
	var answer Answer
	if err != nil {
		failure := describeFailure(err)
		logging.Warn("a video was not made", "escrow_id", key.escrowID, "nonce", key.nonce, "code", failure.Code, "error", err)
		state = State{Status: StatusFailed, Error: failure}
		answer, err = failureAnswer(key, task, failure)
	} else {
		logging.Info("a video was made", "escrow_id", key.escrowID, "nonce", key.nonce, "bytes", state.Bytes, "took", time.Since(started).String())
		answer, err = videoAnswer(key, request, state, stored.Committed)
	}
	if err != nil {
		return Answer{}, err
	}
	stored.State, stored.Response, stored.Tokens = state, answer.Response, answer.Tokens
	r.record(key, stored)
	return answer, nil
}

func (r *Runner) record(key videoKey, changed job) {
	if err := r.library.save(key, changed); err != nil {
		logging.Warn("a video's job was not saved", "escrow_id", key.escrowID, "nonce", key.nonce, "error", err)
	}
}

func (r *Runner) run(ctx context.Context, key videoKey, request Request, stored *job, lockNode LockNode) (State, error) {
	if err := r.library.save(key, *stored); err != nil {
		return State{}, err
	}
	// Only now: saving made a resumed job fresh, so it is not among the expired.
	if err := r.library.RemoveExpired(time.Now()); err != nil {
		logging.Warn("expired videos were not removed", "error", err)
	}
	isOrderedHere := stored.VideoID == ""
	if isOrderedHere {
		if err := r.order(ctx, key, request, stored, lockNode); err != nil {
			return State{}, err
		}
	}
	if stored.Committed == nil {
		if err := r.wait(ctx, key, request, stored, isOrderedHere); err != nil {
			return State{}, err
		}
	}
	return r.download(ctx, key, stored)
}

// order asks one node to make the video and keeps the node's id for it. The node is held for this call only.
func (r *Runner) order(ctx context.Context, key videoKey, request Request, stored *job, lockNode LockNode) error {
	handled := &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
	// stop gives the node back as failed and keeps lockNode from asking a second one.
	held, stop := context.WithCancel(ctx)
	defer stop()
	var orderErr error
	_, err := lockNode(held, func(endpoint string) (*http.Response, error) {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		answered, err := node{r.client, endpoint}.create(callCtx, request)
		if tookNoVideo(answered, err) {
			return answered, err
		}
		// From here an error must not move the request to another node: this one may be making the video.
		if err != nil {
			orderErr = err
			stop()
			return nil, err
		}
		defer func() { _ = answered.Body.Close() }()
		stored.Endpoint = endpoint
		stored.VideoID, orderErr = readOrdered(answered)
		if answered.StatusCode >= http.StatusInternalServerError {
			stop()
			return answered, nil
		}
		return handled, nil
	})
	if err := cmp.Or(orderErr, err); err != nil {
		return err
	}
	return r.library.save(key, *stored)
}

// wait asks the node about the video until it is made. Each good answer is kept, which also keeps a long video from expiring.
func (r *Runner) wait(ctx context.Context, key videoKey, request Request, stored *job, isOrderedHere bool) error {
	source := node{r.client, stored.Endpoint}
	heardAt := time.Now()
	for {
		state, err := source.state(ctx, stored.VideoID)
		switch {
		case errors.Is(err, errVideoGone) || err != nil && time.Since(heardAt) >= nodeSilence:
			return err
		case err != nil:
			logging.Debug("no answer about a video", "escrow_id", key.escrowID, "nonce", key.nonce, "error", err)
		case state.Status == StatusFailed:
			failure := newFailure(http.StatusBadGateway, "the ML node could not make the video")
			return fmt.Errorf("%w: it reported a failed video with %d bytes of text", failure, len(state.Error))
		case state.Status == StatusCompleted:
			if err := SameRequest(request, state.Request); err != nil {
				return err
			}
			stored.Committed = &state.committed
			// After a restart the video may have been made long ago, so its age stays unknown.
			if isOrderedHere {
				stored.MadeAt = time.Now()
			}
			return r.library.save(key, *stored)
		default:
			heardAt = time.Now()
			stored.State = State{Status: state.Status, Progress: state.Progress}
			r.record(key, *stored)
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// download keeps the file. A broken transfer is tried again, because the video itself is finished.
func (r *Runner) download(ctx context.Context, key videoKey, stored *job) (State, error) {
	source := node{r.client, stored.Endpoint}
	for attempt := 1; ; attempt++ {
		digest := sha256.New()
		tryCtx, cancel := context.WithTimeout(ctx, nodeSilence)
		size, err := r.library.replace(r.library.path(key, fileSuffix), func(file io.Writer) (int64, error) {
			return source.download(tryCtx, stored.Committed.Commitment.ID, io.MultiWriter(file, digest))
		})
		cancel()
		if err == nil {
			return State{Status: StatusCompleted, Progress: doneProgress, Bytes: size, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
		}
		if finalDownloadError(err) != nil || attempt >= maxDownloadTries {
			return State{}, err
		}
		logging.Debug("a video's download broke off", "escrow_id", key.escrowID, "nonce", key.nonce, "attempt", attempt, "error", err)
		if err := pause(ctx); err != nil {
			return State{}, err
		}
	}
}

// finalDownloadError finds the reason in err that no further try can change, without the paths err may name.
func finalDownloadError(err error) error {
	for _, final := range []error{errVideoGone, errVideoTooLarge, errVideoEmpty} {
		if errors.Is(err, final) {
			return final
		}
	}
	return nil
}

func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(askPause):
		return nil
	}
}

// nodeFailure keeps the blame straight. The owner needs the node's words to correct a refused request; those about its own failure may quote the prompt, so the log gets only their length.
func nodeFailure(statusCode int, message string) error {
	if !completionapi.IsRefusalStatus(statusCode) {
		failure := newFailure(http.StatusBadGateway, "the ML node could not make the video")
		return fmt.Errorf("%w: the ML node answered %d with %d bytes of text", failure, statusCode, len(message))
	}
	if message == "" {
		message = fmt.Sprintf("the ML node answered %d", statusCode)
	}
	return newFailure(http.StatusBadRequest, "%s", message)
}

// describeFailure hides what only the operator should see: an endpoint or a path in an error stays in the log.
func describeFailure(err error) *Failure {
	var failure *Failure
	switch {
	case errors.As(err, &failure):
		return failure
	case finalDownloadError(err) != nil:
		return newFailure(http.StatusBadGateway, "%s", finalDownloadError(err))
	default:
		return newFailure(http.StatusBadGateway, "the host could not make the video")
	}
}

func videoAnswer(key videoKey, request Request, state State, made *committed) (Answer, error) {
	tokens := request.Tokens()
	return encodeAnswer(tokens, response{
		ID: key.name(), Object: responseObject, Model: request.Model, Status: state.Status,
		Size: fmt.Sprintf("%dx%d", request.Width, request.Height), Seconds: request.Seconds, FPS: request.FPS,
		Bytes: state.Bytes, SHA256: state.SHA256, Request: made.Request, Commitment: &made.Commitment,
		Usage: &usage{CompletionTokens: tokens, TotalTokens: tokens},
	})
}

func failureAnswer(key videoKey, task Task, failure *Failure) (Answer, error) {
	return encodeAnswer(0, response{ID: key.name(), Object: responseObject, Model: task.Model, Status: StatusFailed, Error: failure})
}

// encodeAnswer stores the bytes the gateway is served: both of the finish's hashes then cover what it received.
func encodeAnswer(tokens uint64, answer response) (Answer, error) {
	encoded, err := json.Marshal(answer)
	if err != nil {
		return Answer{}, fmt.Errorf("encode the video answer: %w", err)
	}
	served, err := completionapi.StripForGateway(encoded)
	if err != nil {
		return Answer{}, fmt.Errorf("encode the video answer: %w", err)
	}
	return Answer{Response: served, Tokens: tokens}, nil
}

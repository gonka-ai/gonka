package video

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/labstack/echo/v4"
)

const (
	validationPath = "/v1/videos/validation"
	maxVerdictSize = 64 << 10
)

// ErrCannotCheck means that this host will not find out whether the video is right, so it has no verdict.
var ErrCannotCheck = errors.New("the video cannot be checked")

// ErrNotOpened means that the executor's host did not hand over the step.
var ErrNotOpened = errors.New("the executor did not open its video")

// ErrCheckRunning means that this process is checking another video.
var ErrCheckRunning = errors.New("another video is being checked")

// CheckTask is a finished video of another host. Prompt and Response are the signed ones. Randomness picks the step.
type CheckTask struct {
	Model            string
	Prompt, Response []byte
	Randomness       []byte
	Ask              ExecutorStep
}

// Verdict is what a check found. Details are pairs for the log.
type Verdict struct {
	IsValid bool
	Details []any
}

// Checker checks videos on this host's ML nodes, one at a time: a check holds a node for minutes, and more of them could leave none for a video a client waits for.
type Checker struct {
	relay     *Relay
	client    *http.Client
	isRunning atomic.Bool
}

// NewChecker returns a checker whose ML nodes reach the executor through relay.
func NewChecker(relay *Relay, client *http.Client) *Checker {
	return &Checker{relay: relay, client: client}
}

// IsBusy reports that a video of the model would have to wait for the running check. Asking first saves fetching its payload.
func (c *Checker) IsBusy(model string) bool {
	_, isChecked := modelLimits[model]
	return isChecked && c.isRunning.Load()
}

// Check judges a video whose claim CheckClaim accepted. The error wraps ErrCannotCheck when no later try would help, and ErrNotOpened when the executor's host failed. It is lockNode's own when no ML node took the check, and the context's when the caller stopped it.
func (c *Checker) Check(ctx context.Context, task CheckTask, lockNode LockNode) (Verdict, error) {
	var made response
	if err := json.Unmarshal(task.Response, &made); err != nil || made.Error != nil || len(made.Request) == 0 || made.Commitment == nil {
		return Verdict{}, fmt.Errorf("%w: its record has no commitment", ErrCannotCheck)
	}
	asked, err := ParseRequest(task.Prompt)
	if err != nil {
		return Verdict{}, fmt.Errorf("%w: %w", ErrCannotCheck, err)
	}
	asked.Model = task.Model
	if err := SameRequest(asked, made.Request); err != nil {
		return Verdict{Details: []any{"reasons", []string{shortMessage(err.Error())}}}, nil
	}
	allowed, isKnown := modelLimits[task.Model]
	if !isKnown {
		return Verdict{}, fmt.Errorf("%w: the model has no limits", ErrCannotCheck)
	}
	if !c.isRunning.CompareAndSwap(false, true) {
		return Verdict{}, ErrCheckRunning
	}
	defer c.isRunning.Store(false)

	request := checkRequest{Request: made.Request, Commitment: *made.Commitment, Randomness: hex.EncodeToString(task.Randomness), Limits: allowed}
	handled := &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
	// stop gives the node back as failed and keeps lockNode from asking a second one.
	held, stop := context.WithCancel(ctx)
	defer stop()
	var verdict Verdict
	var checkErr error
	_, err = lockNode(held, func(endpoint string) (*http.Response, error) {
		// Each node gets a token of its own: one that answered 503 may have used up its opening.
		opening := &passage{check: ctx, videoID: made.Commitment.ID, randomness: task.Randomness, ask: task.Ask}
		address, revoke, err := c.relay.admit(opening)
		if err != nil {
			checkErr = err
			return handled, nil
		}
		defer revoke()
		request.ExecutorURL = address
		answered, err := node{c.client, endpoint}.validate(ctx, request)
		if tookNoVideo(answered, err) {
			return answered, err
		}
		if err != nil {
			checkErr = err
			stop()
			return nil, err
		}
		defer func() { _ = answered.Body.Close() }()
		verdict, checkErr = readVerdict(answered)
		reached, unopened := opening.close()
		if unopened != nil {
			checkErr = fmt.Errorf("%w: %w", ErrNotOpened, unopened)
			return handled, nil
		}
		// The plugin also answers 502 when the executor failed. That breaks the passage and is not this node's fault.
		if answered.StatusCode >= http.StatusInternalServerError && reached != broken {
			stop()
			return answered, nil
		}
		if checkErr == nil && reached != revealed && (verdict.IsValid || reached != opened) {
			checkErr = errors.New("the ML node judged the video without all of the executor's messages")
		}
		return handled, nil
	})
	if errors.Is(ctx.Err(), context.Canceled) {
		return Verdict{}, ctx.Err()
	}
	if checkErr != nil {
		return Verdict{}, fmt.Errorf("%w: %w", ErrCannotCheck, checkErr)
	}
	return verdict, err
}

type checkRequest struct {
	Request     json.RawMessage `json:"request"`
	Commitment  Commitment      `json:"commitment"`
	ExecutorURL string          `json:"executor_url"`
	Randomness  string          `json:"randomness"`
	Limits      limits          `json:"limits"`
}

func (n node) validate(ctx context.Context, request checkRequest) (*http.Response, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encode the video check: %w", err)
	}
	return n.call(ctx, http.MethodPost, validationPath, echo.MIMEApplicationJSON, bytes.NewReader(body))
}

func readVerdict(answered *http.Response) (Verdict, error) {
	if answered.StatusCode != http.StatusOK {
		// The node's words may quote the prompt, and the host logs this error.
		return Verdict{}, fmt.Errorf("the ML node answered the video check with status %d and %d bytes of text", answered.StatusCode, len(readNodeMessage(answered.Body)))
	}
	raw, err := io.ReadAll(io.LimitReader(answered.Body, maxVerdictSize))
	if err != nil {
		return Verdict{}, fmt.Errorf("read the ML node's verdict: %w", err)
	}
	var found struct {
		Valid *bool `json:"valid"`
	}
	if err := json.Unmarshal(raw, &found); err != nil {
		return Verdict{}, fmt.Errorf("read the ML node's verdict: %w", err)
	}
	if found.Valid == nil {
		return Verdict{}, errors.New("the ML node gave no verdict")
	}
	var line bytes.Buffer
	_ = json.Compact(&line, raw)
	return Verdict{IsValid: *found.Valid, Details: []any{"plugin_answer", shortMessage(line.String())}}, nil
}

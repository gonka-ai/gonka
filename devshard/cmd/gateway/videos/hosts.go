package videos

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"common/httpguard"

	"devshard/cmd/gateway/store"
	"devshard/signing"
	"devshard/transport"
)

const (
	hostCallTimeout    = 10 * time.Second
	hostHeaderTimeout  = 30 * time.Second
	maxHostAnswerBytes = 64 << 10
	maxProgress        = 100

	stateSuffix = ""

	wholeFile      = ""
	rangeSeparator = ","
)

// What a host says about a video it cannot hand over or remove: it never had it or removed it, or it is still making it.
var (
	ErrNotOnHost    = errors.New("the host does not have this video")
	ErrStillRunning = errors.New("the video is still being generated")
)

// HostState is what a host says about a video, in its status answer and in the record a finished nonce is answered with.
type HostState struct {
	Status   store.VideoStatus `json:"status"`
	Progress int               `json:"progress"`
	Error    *HostFailure      `json:"error"`
}

// HostFailure is why a host did not make a video; Code is an HTTP status.
type HostFailure struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (state HostState) isOver() bool {
	return state.Status == store.VideoCompleted || state.Status == store.VideoFailed
}

func (state HostState) isRunning() bool {
	return state.Status == store.VideoQueued || state.Status == store.VideoInProgress
}

func (state HostState) failure() store.VideoFailure {
	if state.Status == store.VideoCompleted {
		return store.VideoFailureNone
	}
	if state.Error == nil {
		return store.VideoFailureGeneration
	}
	switch state.Error.Code {
	case http.StatusBadRequest:
		return store.VideoFailureRequestRefused
	case http.StatusTooManyRequests:
		return store.VideoFailureHostBusy
	case http.StatusGatewayTimeout:
		return store.VideoFailureTimedOut
	}
	return store.VideoFailureGeneration
}

// Signer resolves the key an escrow was created with from the variable that holds it.
type Signer interface {
	SignerFor(privateKeyEnv string) (*signing.Secp256k1Signer, error)
}

// Hosts reads and removes videos on the hosts that made them, signed as the escrow's owner.
type Hosts struct {
	client *http.Client
	signer Signer
	now    func() time.Time
}

// NewHosts dials through the guard every other host call goes through: a host names its own address.
func NewHosts(signer Signer, now func() time.Time) *Hosts {
	guarded := http.DefaultTransport.(*http.Transport).Clone()
	guarded.Proxy = nil
	guarded.DialContext = httpguard.NewDialer().DialContext
	guarded.ResponseHeaderTimeout = hostHeaderTimeout
	guarded.DisableCompression = true
	return &Hosts{
		client: &http.Client{Transport: guarded, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		signer: signer,
		now:    now,
	}
}

// State asks the host how far the video is.
func (h *Hosts) State(ctx context.Context, video store.VideoRecord) (HostState, error) {
	ctx, cancel := context.WithTimeout(ctx, hostCallTimeout)
	defer cancel()
	answer, err := h.call(ctx, http.MethodGet, video, stateSuffix, wholeFile)
	if err != nil {
		return HostState{}, err
	}
	defer func() { _ = answer.Body.Close() }()
	if err := refusalOf(answer, http.StatusOK); err != nil {
		return HostState{}, err
	}
	var state HostState
	if err := json.NewDecoder(io.LimitReader(answer.Body, maxHostAnswerBytes)).Decode(&state); err != nil {
		return HostState{}, fmt.Errorf("reading the video's status: %w", err)
	}
	state.Progress = min(max(state.Progress, 0), maxProgress)
	return state, nil
}

// Content opens the video's file on the host, whole or the one byte range the client named; several at once would come back as a multipart body, so they get the whole file. The caller closes the body.
func (h *Hosts) Content(ctx context.Context, video store.VideoRecord, byteRange string) (*http.Response, error) {
	if strings.Contains(byteRange, rangeSeparator) {
		byteRange = wholeFile
	}
	answer, err := h.call(ctx, http.MethodGet, video, contentSuffix, byteRange)
	if err != nil {
		return nil, err
	}
	if err := refusalOf(answer, http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable); err != nil {
		_ = answer.Body.Close()
		return nil, err
	}
	return answer, nil
}

// Delete removes the video from the host. ErrNotOnHost means there was nothing left to remove.
func (h *Hosts) Delete(ctx context.Context, video store.VideoRecord) error {
	ctx, cancel := context.WithTimeout(ctx, hostCallTimeout)
	defer cancel()
	answer, err := h.call(ctx, http.MethodDelete, video, stateSuffix, wholeFile)
	if err != nil {
		return err
	}
	defer func() { _ = answer.Body.Close() }()
	return refusalOf(answer, http.StatusNoContent)
}

func (h *Hosts) call(ctx context.Context, method string, video store.VideoRecord, suffix, byteRange string) (*http.Response, error) {
	path := videosPath + strconv.FormatUint(video.Nonce, 10) + suffix
	request, err := http.NewRequestWithContext(ctx, method, video.HostURL+sessionsPath+video.EscrowID+path, nil)
	if err != nil {
		return nil, fmt.Errorf("asking the host for a video: %w", err)
	}
	signer, err := h.signer.SignerFor(video.PrivateKeyEnv)
	if err != nil {
		return nil, fmt.Errorf("asking the host for a video: %w", err)
	}
	signedAt := h.now().Unix()
	signature, err := transport.SignRequest(signer, video.EscrowID, []byte(method+" "+path), signedAt)
	if err != nil {
		return nil, fmt.Errorf("signing a video request: %w", err)
	}
	if byteRange != wholeFile {
		request.Header.Set(rangeHeader, byteRange)
	}
	request.Header.Set(transport.HeaderSignature, hex.EncodeToString(signature))
	request.Header.Set(transport.HeaderTimestamp, strconv.FormatInt(signedAt, 10))
	answer, err := h.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("asking the host for a video: %w", err)
	}
	return answer, nil
}

func refusalOf(answer *http.Response, accepted ...int) error {
	if slices.Contains(accepted, answer.StatusCode) {
		return nil
	}
	switch answer.StatusCode {
	case http.StatusNotFound:
		return ErrNotOnHost
	case http.StatusConflict:
		return ErrStillRunning
	}
	return fmt.Errorf("the host answered a video request with status %d", answer.StatusCode)
}

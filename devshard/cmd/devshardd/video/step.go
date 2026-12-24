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
	"net/url"
	"time"

	"github.com/labstack/echo/v4"
)

// maxStepSize is the longest message about one step, the plugin's own limit. Longer ones would make it refuse the video. maxOpenAge is below the two hours an ML node keeps the steps by default, which leaves time for the download.
const (
	maxOpenAge   = 110 * time.Minute
	maxStepSize  = 512 << 20
	maxStepPiece = 1 << 20

	openStep   = "open"
	revealStep = "reveal"
)

// ErrTooOld means that a video's steps are too old or deleted, or that it is unknown here, so an honest executor cannot open it.
var ErrTooOld = errors.New("the video is too old to open, or this host keeps nothing about it")

var errStepTooLarge = errors.New("the ML node's message is longer than 512 MiB")

// stepRequest is the body of both calls about a step. Answer is set in reveal only: the hash of what the checking node computed.
type stepRequest struct {
	Randomness string `json:"randomness"`
	Answer     string `json:"answer,omitempty"`
}

// OpenStep passes on the ML node's message about the step randomness picks, or its closed fingerprints when answerHash is set, in pieces that are not kept. Any error means that the message is not whole; ErrNotFound means that the ML node no longer has the video.
func (r *Runner) OpenStep(ctx context.Context, escrowID string, nonce uint64, randomness, answerHash []byte, send func(piece []byte) error) error {
	stored, err := r.library.load(videoKey{escrowID, nonce})
	if errors.Is(err, ErrNotFound) || err == nil && time.Since(stored.MadeAt) > maxOpenAge {
		return ErrTooOld
	}
	if err != nil {
		return err
	}
	response, err := node{r.client, stored.Endpoint}.openStep(ctx, stored.Committed.Commitment.ID, randomness, answerHash)
	if err != nil {
		return fmt.Errorf("open the video: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if response.StatusCode == http.StatusGone {
		return ErrTooOld
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("open the video: the ML node answered %d", response.StatusCode)
	}
	size, err := io.CopyBuffer(pieceWriter(send), io.LimitReader(response.Body, maxStepSize+1), make([]byte, maxStepPiece))
	if err != nil {
		return fmt.Errorf("open the video: %w", err)
	}
	if size > maxStepSize {
		return errStepTooLarge
	}
	return nil
}

func (n node) openStep(ctx context.Context, videoID string, randomness, answerHash []byte) (*http.Response, error) {
	step := openStep
	if len(answerHash) > 0 {
		step = revealStep
	}
	body, err := json.Marshal(stepRequest{Randomness: hex.EncodeToString(randomness), Answer: hex.EncodeToString(answerHash)})
	if err != nil {
		return nil, err
	}
	return n.call(ctx, http.MethodPost, committedPath+"/"+url.PathEscape(videoID)+"/"+step, echo.MIMEApplicationJSON, bytes.NewReader(body))
}

type pieceWriter func(piece []byte) error

func (w pieceWriter) Write(piece []byte) (int, error) {
	if err := w(piece); err != nil {
		return 0, err
	}
	return len(piece), nil
}

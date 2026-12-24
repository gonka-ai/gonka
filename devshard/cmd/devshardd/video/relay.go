package video

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"devshard/logging"
)

const (
	relayPath  = "/video-relay/"
	relayRoute = relayPath + ":token" + committedPath + "/:id/:step"

	relayTokenSize   = 32
	maxRelayRequest  = 4 << 10
	maxMessageHead   = 4 << 20
	messageSizeBytes = 4

	relayTryPause = 15 * time.Second
)

// stepTime is long because the executor's host may learn of its own finish up to two minutes late.
const stepTime = 5 * time.Minute

// ErrTryAgain marks an ExecutorStep's error that may pass: the executor's host is busy, not connected or has not seen its finish yet.
var ErrTryAgain = errors.New("the executor's host is not ready")

var (
	errMessageCut = errors.New("the executor's message does not have the length it states")
	errNodeGone   = errors.New("the ML node stopped reading the executor's message")
)

// ExecutorStep asks the executor's host to open the step randomness picks, or to reveal it when answerHash is set. It hands the message to write in pieces that are not kept, and returns nil only for a whole one.
type ExecutorStep func(ctx context.Context, randomness, answerHash []byte, write func(piece []byte) error) error

// Relay lets this host's own ML node reach the executor of the one video it checks, and nothing else. Its routes are open to anyone who reaches the host, so a random token guards each check.
type Relay struct {
	baseURL string

	mu       sync.Mutex
	passages map[string]*passage
}

// NewRelay returns a relay whose routes the ML node reaches under baseURL.
func NewRelay(baseURL string) *Relay {
	return &Relay{baseURL: baseURL, passages: make(map[string]*passage)}
}

// Register mounts the relay.
func (r *Relay) Register(group *echo.Group) {
	group.POST(relayRoute, r.handle)
}

// passage is what one token allows: one open and then one reveal, for one video and one random value, until the check ends. mu is held while a step runs. unopened is why the executor's host did not hand over a step.
type passage struct {
	check      context.Context
	videoID    string
	randomness []byte
	ask        ExecutorStep

	mu       sync.Mutex
	stage    stage
	unopened error
}

// stage is how far a check has come with the executor's messages. A passage that failed or ended is broken and allows nothing more.
type stage int

const (
	unopened stage = iota
	opened
	revealed
	broken
)

// admit makes the address for one call of the ML node.
func (r *Relay) admit(allowed *passage) (address string, revoke func(), err error) {
	random := make([]byte, relayTokenSize)
	if _, err := rand.Read(random); err != nil {
		return "", nil, fmt.Errorf("make a relay token: %w", err)
	}
	token := hex.EncodeToString(random)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.passages[token] = allowed
	return r.baseURL + relayPath + token, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.passages, token)
	}, nil
}

func (r *Relay) find(token string) *passage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.passages[token]
}

func (r *Relay) handle(c echo.Context) error {
	allowed := r.find(c.Param("token"))
	if allowed == nil || !allowed.mu.TryLock() {
		return echo.ErrNotFound
	}
	defer allowed.mu.Unlock()
	answerHash, isAllowed := allowed.accepts(c)
	if !isAllowed {
		return echo.ErrNotFound
	}

	ctx, cancel := context.WithTimeout(c.Request().Context(), stepTime)
	defer cancel()
	defer context.AfterFunc(allowed.check, cancel)()
	// Ending ctx does not wake a blocked write. The deadline stays set so that it also bounds the flush of a broken connection; net/http clears it after a whole answer.
	_ = http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(stepTime))
	message := &relayedMessage{response: c.Response()}
	if err := allowed.passOn(ctx, answerHash, message); err != nil {
		allowed.stage = broken
		// A message that ran out of time halfway may have met a slow ML node or a slow line, so it is not held against the executor.
		isOutOfTime := ctx.Err() != nil && message.hasBegun()
		if c.Request().Context().Err() == nil && !errors.Is(err, errNodeGone) && !isOutOfTime {
			allowed.unopened = err
		}
		logging.Warn("the executor did not open a video for its check", "video_id", allowed.videoID, "step", c.Param("step"), "error", shortMessage(err.Error()))
		// The plugin takes a message that ends early for a false one, so the connection must break instead of ending.
		panic(http.ErrAbortHandler)
	}
	allowed.stage++
	return nil
}

// accepts reads the ML node's request. answerHash is nil for an opening.
func (p *passage) accepts(c echo.Context) (answerHash []byte, isAllowed bool) {
	var asked stepRequest
	if err := json.NewDecoder(io.LimitReader(c.Request().Body, maxRelayRequest)).Decode(&asked); err != nil {
		return nil, false
	}
	if c.Param("id") != p.videoID || asked.Randomness != hex.EncodeToString(p.randomness) {
		return nil, false
	}
	switch step := c.Param("step"); {
	case step == openStep && p.stage == unopened:
		return nil, asked.Answer == ""
	case step == revealStep && p.stage == opened:
		answerHash, err := hex.DecodeString(asked.Answer)
		return answerHash, err == nil && len(answerHash) == sha256.Size
	default:
		return nil, false
	}
}

func (p *passage) passOn(ctx context.Context, answerHash []byte, message *relayedMessage) error {
	for {
		err := p.ask(ctx, p.randomness, answerHash, message.write)
		if err == nil {
			return message.checkWhole()
		}
		if message.hasBegun() || !errors.Is(err, ErrTryAgain) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(relayTryPause):
		}
	}
}

// close ends the passage and returns the stage it reached, and why the executor's host stopped it there. It waits for a step whose last bytes the ML node already has.
func (p *passage) close() (reached stage, unopened error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	reached = p.stage
	p.stage = broken
	return reached, p.unopened
}

// relayedMessage passes on a message whose head states its length. The answer then has a Content-Length, so a cut shows behind any proxy.
type relayedMessage struct {
	response       http.ResponseWriter
	head           []byte
	length, passed int64
}

func (m *relayedMessage) hasBegun() bool { return len(m.head) > 0 || m.length > 0 }

func (m *relayedMessage) write(piece []byte) error {
	if m.length == 0 {
		m.head = append(m.head, piece...)
		length, err := messageLength(m.head)
		if err != nil || length == 0 {
			return err
		}
		m.length, piece, m.head = length, m.head, nil
		m.response.Header().Set("Content-Type", echo.MIMEOctetStream)
		m.response.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		m.response.WriteHeader(http.StatusOK)
	}
	m.passed += int64(len(piece))
	if m.passed > m.length {
		return errMessageCut
	}
	if _, err := m.response.Write(piece); err != nil {
		return fmt.Errorf("%w: %w", errNodeGone, err)
	}
	return nil
}

func (m *relayedMessage) checkWhole() error {
	if m.length == 0 || m.passed != m.length {
		return errMessageCut
	}
	return nil
}

// messageLength reads the length of a plugin's message from its beginning: the size of a JSON head in four bytes, the head, and parts of the sizes it lists. It is 0 while the head is incomplete.
func messageLength(beginning []byte) (int64, error) {
	if len(beginning) < messageSizeBytes {
		return 0, nil
	}
	headSize := int64(binary.BigEndian.Uint32(beginning))
	if headSize > maxMessageHead {
		return 0, fmt.Errorf("the head of the executor's message has %d bytes", headSize)
	}
	length := messageSizeBytes + headSize
	if int64(len(beginning)) < length {
		return 0, nil
	}
	var head struct {
		Sizes []int64 `json:"sizes"`
	}
	if err := json.Unmarshal(beginning[messageSizeBytes:length], &head); err != nil {
		return 0, fmt.Errorf("read the head of the executor's message: %w", err)
	}
	for _, size := range head.Sizes {
		if size < 0 || size > maxStepSize-length {
			return 0, errStepTooLarge
		}
		length += size
	}
	return length, nil
}

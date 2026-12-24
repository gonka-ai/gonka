package video

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
)

const (
	checkedModel = "MiniMaxAI/MiniMax-H3"
	relayBase    = "http://host/devshard/v1"
	checkedID    = "c0de"
)

var (
	checkedValue = []byte{0xab, 0xcd}
	openBody     = `{"randomness":"abcd"}`
	revealBody   = `{"randomness":"abcd","answer":"` + strings.Repeat("0f", 32) + `"}`
	wholeMessage = messageOf("weights")
)

func messageOf(part string) []byte {
	head := fmt.Appendf(nil, `{"meta":{},"sizes":[%d]}`, len(part))
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(len(head))), head...), part...)
}

func sendMessage(_ context.Context, _, _ []byte, write func([]byte) error) error {
	return write(wholeMessage)
}

// relayWeb serves a relay without a network. A broken connection shows as status 0.
func relayWeb(relay *Relay) func(address, body string) *httptest.ResponseRecorder {
	web := echo.New()
	relay.Register(web.Group("/devshard/v1"))
	return func(address, body string) (recorded *httptest.ResponseRecorder) {
		recorded = httptest.NewRecorder()
		defer func() {
			if reason := recover(); reason != nil {
				if reason != http.ErrAbortHandler {
					panic(reason)
				}
				recorded.Code = 0
			}
		}()
		web.ServeHTTP(recorded, httptest.NewRequest(http.MethodPost, address, strings.NewReader(body)))
		return recorded
	}
}

func stepAddress(base, id, step string) string {
	return base + "/v1/videos/committed/" + id + "/" + step
}

// Test flow:
//  1. Give the ML node a token, and call the relay out of order, twice, with a wrong token, id, value, step and body, and after the check ended.
//  2. Assert one open and then one reveal get through whole, with their length, and every other call gets 404 without reaching the executor.
func TestATokenAllowsOneOpenAndOneReveal(t *testing.T) {
	relay := NewRelay(relayBase)
	asked := 0
	ask := func(ctx context.Context, randomness, answerHash []byte, write func([]byte) error) error {
		asked++
		require.Equal(t, checkedValue, randomness)
		require.Equal(t, asked == 2, len(answerHash) == 32)
		return sendMessage(ctx, randomness, answerHash, write)
	}
	call := relayWeb(relay)
	opening := &passage{check: t.Context(), videoID: checkedID, randomness: checkedValue, ask: ask}
	base, revoke, err := relay.admit(opening)
	require.NoError(t, err)
	foreign, _, err := relay.admit(&passage{check: t.Context(), videoID: "f00d", randomness: checkedValue, ask: ask})
	require.NoError(t, err)
	wrongToken := relayBase + relayPath + strings.Repeat("0", 2*relayTokenSize)

	for _, step := range []struct {
		name, address, body string
		want                int
	}{
		{"reveal first", stepAddress(base, checkedID, "reveal"), revealBody, http.StatusNotFound},
		{"wrong token", stepAddress(wrongToken, checkedID, "open"), openBody, http.StatusNotFound},
		{"token of another check", stepAddress(foreign, checkedID, "open"), openBody, http.StatusNotFound},
		{"another video", stepAddress(base, "f00d", "open"), openBody, http.StatusNotFound},
		{"another value", stepAddress(base, checkedID, "open"), `{"randomness":"abce"}`, http.StatusNotFound},
		{"another step", stepAddress(base, checkedID, "content"), openBody, http.StatusNotFound},
		{"no body", stepAddress(base, checkedID, "open"), "", http.StatusNotFound},
		{"open", stepAddress(base, checkedID, "open"), openBody, http.StatusOK},
		{"open again", stepAddress(base, checkedID, "open"), openBody, http.StatusNotFound},
		{"reveal without an answer", stepAddress(base, checkedID, "reveal"), openBody, http.StatusNotFound},
		{"reveal", stepAddress(base, checkedID, "reveal"), revealBody, http.StatusOK},
		{"reveal again", stepAddress(base, checkedID, "reveal"), revealBody, http.StatusNotFound},
	} {
		got := call(step.address, step.body)
		require.Equal(t, step.want, got.Code, step.name)
		if step.want == http.StatusOK {
			require.Equal(t, wholeMessage, got.Body.Bytes(), step.name)
			require.Equal(t, fmt.Sprint(len(wholeMessage)), got.Header().Get("Content-Length"), step.name)
		}
	}
	require.Equal(t, 2, asked)
	reached, unopened := opening.close()
	require.Equal(t, revealed, reached)
	require.NoError(t, unopened)

	late := &passage{check: t.Context(), videoID: checkedID, randomness: checkedValue, ask: ask}
	lateBase, revokeLate, err := relay.admit(late)
	require.NoError(t, err)
	late.close()
	require.Equal(t, http.StatusNotFound, call(stepAddress(lateBase, checkedID, "open"), openBody).Code)
	revokeLate()
	revoke()
	require.Equal(t, http.StatusNotFound, call(stepAddress(lateBase, checkedID, "open"), openBody).Code)
	require.Equal(t, 2, asked)
}

// Test flow:
//  1. Let the executor's host answer that it is not ready, for a while or for good, that it refuses, that it breaks off after a part, or let it end well with a message of another length than it states.
//  2. Assert the relay asks again only before the first byte and within its time, and otherwise breaks the connection, refuses the token from then on and holds it against the executor.
func TestTheRelayWaitsForALateFinish(t *testing.T) {
	notReady := fmt.Errorf("%w: not finished here", ErrTryAgain)
	for name, testCase := range map[string]struct {
		readyAfter time.Duration
		before     error
		sentBefore []byte
		wantCode   int
		wantTook   time.Duration
		wantStage  stage
	}{
		"ready after two minutes": {2 * time.Minute, notReady, nil, http.StatusOK, 2 * time.Minute, opened},
		"never ready":             {time.Hour, notReady, nil, 0, stepTime, broken},
		"refused":                 {time.Hour, errors.New("another value"), nil, 0, 0, broken},
		"broken after a part":     {time.Hour, notReady, wholeMessage[:9], 0, 0, broken},
		"broken in the weights":   {time.Hour, notReady, wholeMessage[:len(wholeMessage)-1], 0, 0, broken},
		"longer than it states":   {time.Hour, nil, append(messageOf("weights"), 'x'), 0, 0, broken},
		"shorter than it states":  {time.Hour, nil, wholeMessage[:len(wholeMessage)-1], 0, 0, broken},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, relay := time.Now(), NewRelay(relayBase)
				opening := &passage{check: t.Context(), videoID: checkedID, randomness: checkedValue, ask: func(ctx context.Context, randomness, answerHash []byte, write func([]byte) error) error {
					if time.Since(started) >= testCase.readyAfter {
						return sendMessage(ctx, randomness, answerHash, write)
					}
					if testCase.sentBefore != nil {
						if err := write(testCase.sentBefore); err != nil {
							return err
						}
					}
					return testCase.before
				}}
				base, _, err := relay.admit(opening)
				require.NoError(t, err)
				call := relayWeb(relay)

				require.Equal(t, testCase.wantCode, call(stepAddress(base, checkedID, "open"), openBody).Code)
				require.Equal(t, testCase.wantTook, time.Since(started))
				reached, unopened := opening.close()
				require.Equal(t, testCase.wantStage, reached)
				require.Equal(t, testCase.wantStage == broken, unopened != nil)
			})
		})
	}
}

// stalledReader is a connection whose reader takes nothing after the head: a write ends only by its deadline.
type stalledReader struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (r *stalledReader) SetWriteDeadline(deadline time.Time) error {
	r.deadline = deadline
	return nil
}

func (r *stalledReader) Write([]byte) (int, error) {
	if r.deadline.IsZero() {
		return 0, errors.New("a write without a deadline")
	}
	<-time.After(time.Until(r.deadline))
	return 0, os.ErrDeadlineExceeded
}

// Test flow:
//  1. Open a step for an ML node that keeps the connection but stops reading after the head, on a fake clock.
//  2. Assert the write ends with the step, the connection breaks, and the passage is broken, can be closed and does not blame the executor.
func TestAStalledReaderDoesNotHoldTheRelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, relay := time.Now(), NewRelay(relayBase)
		opening := &passage{check: t.Context(), videoID: checkedID, randomness: checkedValue, ask: sendMessage}
		base, _, err := relay.admit(opening)
		require.NoError(t, err)
		web := echo.New()
		relay.Register(web.Group("/devshard/v1"))
		reader := &stalledReader{ResponseRecorder: httptest.NewRecorder()}

		require.PanicsWithValue(t, http.ErrAbortHandler, func() {
			web.ServeHTTP(reader, httptest.NewRequest(http.MethodPost, stepAddress(base, checkedID, "open"), strings.NewReader(openBody)))
		})

		require.Equal(t, http.StatusOK, reader.Code)
		require.Equal(t, stepTime, time.Since(started))
		reached, unopened := opening.close()
		require.Equal(t, broken, reached)
		require.NoError(t, unopened)
	})
}

// goneReader is a connection that breaks as soon as something is written to it.
type goneReader struct{ *httptest.ResponseRecorder }

func (goneReader) Write([]byte) (int, error) { return 0, errors.New("connection reset") }

// Test flow:
//  1. On a fake clock, let the executor's host send nothing or a part of its message and then hang, and let the ML node hang up while it waits or while it reads.
//  2. Assert only silence for the whole time of a step is held against the executor.
func TestOnlySilenceIsHeldAgainstTheExecutor(t *testing.T) {
	for name, testCase := range map[string]struct {
		sent        []byte
		nodeWaits   time.Duration
		reader      http.ResponseWriter
		wantBlaming bool
	}{
		"silent":                    {nil, 2 * stepTime, httptest.NewRecorder(), true},
		"slow after a part":         {wholeMessage[:9], 2 * stepTime, httptest.NewRecorder(), false},
		"the ML node leaves":        {nil, stepTime / 2, httptest.NewRecorder(), false},
		"the ML node stops reading": {wholeMessage, 2 * stepTime, goneReader{httptest.NewRecorder()}, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				relay := NewRelay(relayBase)
				opening := &passage{check: t.Context(), videoID: checkedID, randomness: checkedValue, ask: func(ctx context.Context, _, _ []byte, write func([]byte) error) error {
					if err := write(testCase.sent); err != nil {
						return err
					}
					<-ctx.Done()
					return ctx.Err()
				}}
				base, _, err := relay.admit(opening)
				require.NoError(t, err)
				web := echo.New()
				relay.Register(web.Group("/devshard/v1"))
				node, leave := context.WithTimeout(t.Context(), testCase.nodeWaits)
				defer leave()

				require.PanicsWithValue(t, http.ErrAbortHandler, func() {
					web.ServeHTTP(testCase.reader, httptest.NewRequestWithContext(node, http.MethodPost, stepAddress(base, checkedID, "open"), strings.NewReader(openBody)))
				})

				reached, unopened := opening.close()
				require.Equal(t, broken, reached)
				require.Equal(t, testCase.wantBlaming, unopened != nil)
			})
		})
	}
}

// Test flow:
//  1. Let the executor's host refuse a step with a text of 100,000 characters.
//  2. Assert the log gets the first maxMessageLength of them.
func TestTheLogHasTheExecutorsErrorCut(t *testing.T) {
	logged, relay := captureLog(t), NewRelay(relayBase)
	base, _, err := relay.admit(&passage{check: t.Context(), videoID: checkedID, randomness: checkedValue, ask: func(context.Context, []byte, []byte, func([]byte) error) error {
		return errors.New(strings.Repeat("z", 100_000))
	}})
	require.NoError(t, err)

	require.Zero(t, relayWeb(relay)(stepAddress(base, checkedID, "open"), openBody).Code)

	require.Equal(t, maxMessageLength, strings.Count(logged.String(), "z"))
}

// Test flow:
//  1. Read the length of a message from its whole text, from a part of it, and from heads that are malformed or too large.
//  2. Assert a whole head gives the full length, a partial one gives 0, and a malformed or too large one is an error.
func TestMessageLength(t *testing.T) {
	withHead := func(head string) []byte {
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(head))), head...)
	}
	for name, testCase := range map[string]struct {
		beginning []byte
		want      int64
		wantErr   bool
	}{
		"whole":                {wholeMessage, int64(len(wholeMessage)), false},
		"head only":            {wholeMessage[:len(wholeMessage)-7], int64(len(wholeMessage)), false},
		"part of the head":     {wholeMessage[:9], 0, false},
		"part of the size":     {[]byte{0, 0}, 0, false},
		"no parts":             {withHead(`{"sizes":[]}`), 16, false},
		"negative part":        {withHead(`{"sizes":[-1]}`), 0, true},
		"over 512 MiB":         {withHead(`{"sizes":[536870912]}`), 0, true},
		"sum that overflows":   {withHead(`{"sizes":[9223372036854775807,9223372036854775807]}`), 0, true},
		"head that is no JSON": {withHead(`no`), 0, true},
		"endless head":         {[]byte{0xff, 0xff, 0xff, 0xff}, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := messageLength(testCase.beginning)
			require.Equal(t, testCase.wantErr, err != nil, "%v", err)
			require.Equal(t, testCase.want, got)
		})
	}
}

// checkedTask is an honest video of a model with limits.
func checkedTask() CheckTask {
	request := `{"model":"` + checkedModel + `","prompt":"a cat","size":"64x64","aspect_ratio":"1:1","seconds":"1","fps":8.0,"seed":7}`
	return CheckTask{
		Model:      checkedModel,
		Prompt:     []byte(`{"prompt":"a cat","width":64,"height":64,"seconds":1,"fps":8,"seed":7,"max_tokens":1000}`),
		Response:   []byte(`{"object":"video","request":` + request + `,"commitment":{"id":"` + checkedID + `","root":"beef"}}`),
		Randomness: checkedValue,
		Ask:        sendMessage,
	}
}

// tryNodes calls run on one node after another until one takes the call or ctx ends, as the engine does.
func tryNodes(nodes ...string) LockNode {
	return func(ctx context.Context, run func(string) (*http.Response, error)) (*http.Response, error) {
		for _, endpoint := range nodes {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if answered, err := run(endpoint); err == nil && answered.StatusCode < http.StatusInternalServerError {
				return answered, nil
			}
		}
		return nil, errors.New("no node left")
	}
}

// Test flow:
//  1. Let the first ML node answer 503 or 502 after it used its token, and the second one finish the check.
//  2. Assert only a 503 moves on, that the second node gets a token of its own, and that the plugin is sent the signed request, the limits and the value unchanged.
func TestOnlyANodeThatTookNothingIsReplaced(t *testing.T) {
	for status, wantErr := range map[int]error{http.StatusServiceUnavailable: nil, http.StatusBadGateway: ErrCannotCheck} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			relay := NewRelay(relayBase)
			call := relayWeb(relay)
			var addresses []string
			client := &http.Client{Transport: nodeAnswer(func(request *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(request.Body)
				var sent map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &sent))
				require.Contains(t, string(sent["request"]), `"fps":8.0`)
				require.JSONEq(t, `{"difference":0.1,"rounding":1.5,"novelty":0.7,"part":0.6,"chain":0.02}`, string(sent["limits"]))
				require.Equal(t, `"`+hex.EncodeToString(checkedValue)+`"`, string(sent["randomness"]))
				var address string
				require.NoError(t, json.Unmarshal(sent["executor_url"], &address))
				addresses = append(addresses, address)
				require.Equal(t, http.StatusOK, call(stepAddress(address, checkedID, "open"), openBody).Code)
				answered := httptest.NewRecorder()
				if request.URL.Host == "first" {
					answered.WriteHeader(status)
					return answered.Result(), nil
				}
				require.Equal(t, http.StatusOK, call(stepAddress(address, checkedID, "reveal"), revealBody).Code)
				_, _ = answered.WriteString(`{"valid":true}`)
				return answered.Result(), nil
			})}

			verdict, err := NewChecker(relay, client).Check(t.Context(), checkedTask(), tryNodes("http://first", "http://second"))

			require.ErrorIs(t, err, wantErr)
			require.Equal(t, wantErr == nil, verdict.IsValid)
			if wantErr == nil {
				require.Len(t, addresses, 2)
				require.NotEqual(t, addresses[0], addresses[1])
			} else {
				require.Len(t, addresses, 1)
			}
			require.Empty(t, relay.passages)
		})
	}
}

// Test flow:
//  1. Hold one check on the ML node, and start a second one.
//  2. Assert the second is put off and only models with limits count as busy, then end the first by its deadline or by its caller.
//  3. Assert a deadline means no verdict, a stopped caller gets its own error so another process can check, and the place is free again.
func TestOneCheckRunsAtATime(t *testing.T) {
	for name, testCase := range map[string]struct {
		end     func(context.Context) (context.Context, context.CancelFunc)
		wantErr error
	}{
		"deadline": {func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Minute)
		}, ErrCannotCheck},
		"stopped": {func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(time.Minute, cancel)
			return ctx, cancel
		}, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checker := NewChecker(NewRelay(relayBase), &http.Client{Transport: nodeAnswer(func(request *http.Request) (*http.Response, error) {
					<-request.Context().Done()
					return nil, request.Context().Err()
				})})
				ctx, cancel := testCase.end(t.Context())
				defer cancel()
				first := make(chan error, 1)
				go func() {
					_, err := checker.Check(ctx, checkedTask(), tryNodes("http://node"))
					first <- err
				}()
				synctest.Wait()

				_, err := checker.Check(t.Context(), checkedTask(), tryNodes("http://node"))
				require.ErrorIs(t, err, ErrCheckRunning)
				require.True(t, checker.IsBusy(checkedModel))
				require.False(t, checker.IsBusy("a-text-model"))

				err = <-first
				require.ErrorIs(t, err, testCase.wantErr)
				require.Equal(t, testCase.wantErr == ErrCannotCheck, errors.Is(err, ErrCannotCheck))
				require.False(t, checker.IsBusy(checkedModel))
			})
		})
	}
}

// Test flow:
//  1. Check a video when no ML node takes the call.
//  2. Assert the check can be tried again later.
func TestACheckNoNodeTookIsTriedAgain(t *testing.T) {
	checker := NewChecker(NewRelay(relayBase), &http.Client{})
	_, err := checker.Check(t.Context(), checkedTask(), tryNodes())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrCannotCheck)
}

// Test flow:
//  1. Open a step, and let the executor's reveal have one byte more than it states, after a whole message has reached the ML node.
//  2. Let the ML node call the video false, and assert the failed reveal drops that verdict and is the executor's fault.
func TestAFailedRevealDropsTheVerdict(t *testing.T) {
	relay := NewRelay(relayBase)
	call := relayWeb(relay)
	client := &http.Client{Transport: nodeAnswer(func(request *http.Request) (*http.Response, error) {
		var sent checkRequest
		require.NoError(t, json.NewDecoder(request.Body).Decode(&sent))
		require.Equal(t, http.StatusOK, call(stepAddress(sent.ExecutorURL, checkedID, "open"), openBody).Code)
		require.Equal(t, wholeMessage, call(stepAddress(sent.ExecutorURL, checkedID, "reveal"), revealBody).Body.Bytes())
		answered := httptest.NewRecorder()
		_, _ = answered.WriteString(`{"valid":false}`)
		return answered.Result(), nil
	})}
	task := checkedTask()
	task.Ask = func(ctx context.Context, randomness, answerHash []byte, write func([]byte) error) error {
		if err := sendMessage(ctx, randomness, answerHash, write); err != nil || answerHash == nil {
			return err
		}
		return write([]byte("x"))
	}

	_, err := NewChecker(relay, client).Check(t.Context(), task, tryNodes("http://node"))

	require.ErrorIs(t, err, ErrNotOpened)
}

// Test flow:
//  1. Let the ML node refuse a check with a text that quotes the prompt.
//  2. Assert the error, which the host logs, has the status and the length of the text but none of its words.
func TestTheErrorHasNoWordsOfTheMLNode(t *testing.T) {
	const quoted = "cannot use a cat"
	client := &http.Client{Transport: nodeAnswer(func(*http.Request) (*http.Response, error) {
		answered := httptest.NewRecorder()
		answered.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(answered, `{"detail":%q}`, quoted)
		return answered.Result(), nil
	})}

	_, err := NewChecker(NewRelay(relayBase), client).Check(t.Context(), checkedTask(), tryNodes("http://node"))

	require.ErrorIs(t, err, ErrCannotCheck)
	require.NotContains(t, err.Error(), quoted)
	require.ErrorContains(t, err, fmt.Sprintf("400 and %d bytes of text", len(quoted)))
}

// Test flow:
//  1. Read a verdict that the ML node spreads over lines, and one with endless reasons.
//  2. Assert the log gets the numbers on one line of a bounded length.
func TestTheLogHasThePluginsAnswerOnOneLine(t *testing.T) {
	verdict, err := readVerdict(&http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
		"{\n  \"difference\": 0.4,\r\n  \"reasons\": [\"" + strings.Repeat("я", maxMessageLength) + "\"],\n  \"valid\": false\n}"))})
	require.NoError(t, err)
	require.False(t, verdict.IsValid)
	require.Len(t, verdict.Details, 2)
	line := verdict.Details[1].(string)
	require.True(t, strings.HasPrefix(line, `{"difference":0.4,"reasons":["я`), line)
	require.NotContains(t, line, "\n")
	require.Len(t, []rune(line), maxMessageLength)
}

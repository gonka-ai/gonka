package video

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"common/completionapi"
)

const (
	testEscrow    = "42"
	testRunBudget = 32 * time.Minute
	testEndpoint  = "http://ml-node"
	nextEndpoint  = "http://next-ml-node"
	movie         = "not really an mp4"
	madeCat       = `{"prompt":"a cat","model":"m","seconds":"5","size":"1280x720","fps":24.0,"aspect_ratio":"16:9","num_outputs_per_prompt":1,"seed":7}`
)

func lockTestNode(ctx context.Context, run func(string) (*http.Response, error)) (*http.Response, error) {
	for _, endpoint := range []string{testEndpoint, nextEndpoint} {
		answered, err := run(endpoint)
		if err == nil && answered.StatusCode < http.StatusInternalServerError {
			return answered, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.New("no node took the video")
}

func newTestRunner(t *testing.T, scripted *mlNode, directory string) (*Runner, *Library) {
	t.Helper()
	library, err := NewLibrary(directory)
	require.NoError(t, err)
	return NewRunner(library, &http.Client{Transport: scripted}), library
}

func catTask(nonce uint64) Task {
	return Task{EscrowID: testEscrow, Nonce: nonce, Model: "m", Body: []byte(catVideo)}
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testRunBudget)
	t.Cleanup(cancel)
	return ctx
}

func decodeResponse(t *testing.T, answer Answer) response {
	t.Helper()
	var decoded response
	require.NoError(t, json.Unmarshal(answer.Response, &decoded))
	return decoded
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var written bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&written, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &written
}

func requireKeptFiles(t *testing.T, directory string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.ElementsMatch(t, want, names)
}

// Test flow:
//  1. Generate a video on a node that commits to it.
//  2. Assert the node got only the allowed fields, the file is kept and the answer claims the video's tokens.
//  3. Assert the signed record carries the node's request, with 24.0 still 24.0, and its commitment.
//  4. Assert a second call answers from disk without the node, and the job on disk still names the node and the commitment.
func TestAVideoIsMadeOnceAndKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := finishingNode()
		runner, library := newTestRunner(t, scripted, t.TempDir())

		answer, err := runner.Generate(testContext(t), catTask(7), lockTestNode)
		require.NoError(t, err)

		require.EqualValues(t, 108_000, answer.Tokens)
		made := decodeResponse(t, answer)
		require.Equal(t, StatusCompleted, made.Status)
		require.EqualValues(t, len(movie), made.Bytes)
		require.EqualValues(t, 108_000, made.Usage.CompletionTokens)
		require.Equal(t, map[string][]string{
			"model": {"m"}, "prompt": {"a cat"}, "size": {"1280x720"}, "aspect_ratio": {"16:9"}, "seconds": {"5"}, "fps": {"24"},
		}, scripted.form)
		require.Contains(t, string(answer.Response), `"fps":24.0,`)
		require.JSONEq(t, madeCat, string(made.Request))
		require.Equal(t, &Commitment{ID: "c0de", Root: "beef"}, made.Commitment)

		file, err := library.Open(testEscrow, 7)
		require.NoError(t, err)
		defer func() { _ = file.Close() }()
		kept, err := io.ReadAll(file)
		require.NoError(t, err)
		require.Equal(t, movie, string(kept))
		state, err := library.State(testEscrow, 7)
		require.NoError(t, err)
		require.Equal(t, State{Status: StatusCompleted, Progress: doneProgress, Bytes: made.Bytes, SHA256: made.SHA256}, state)

		served, err := completionapi.StripForGateway(answer.Response)
		require.NoError(t, err)
		require.Equal(t, string(served), string(answer.Response), "the stored bytes are the served ones")

		again, err := runner.Generate(testContext(t), catTask(7), lockTestNode)
		require.NoError(t, err)
		require.JSONEq(t, string(answer.Response), string(again.Response))
		require.Equal(t, answer.Tokens, again.Tokens)
		require.Equal(t, []string{testEndpoint}, scripted.creates())
		require.Equal(t, []string{"GET " + testEndpoint + "/v1/videos/committed/c0de/content"}, scripted.downloads)
		stored, err := library.load(videoKey{testEscrow, 7})
		require.NoError(t, err)
		require.Equal(t, testEndpoint, stored.Endpoint)
		require.Equal(t, *made.Commitment, stored.Committed.Commitment)
	})
}

// Test flow:
//  1. Generate videos the node refuses, fails, breaks off, never finishes, makes for another request or never hands over, and one the host itself refuses. The node's lock moves on after every error and every 5xx, as the engine's does.
//  2. Assert each still has an answer, at no cost, with the code of the side at fault, after no more waiting than each call may take.
//  3. Assert no node was asked a second time for the same video.
//  4. Assert the node's words about its own failure are in neither the answer nor the host's log, which has their status and length, and the prompt is not in the log.
//  5. Assert the owner reads the same reason from the host.
func TestAVideoThatCannotBeMadeCostsNothing(t *testing.T) {
	for name, testCase := range map[string]struct {
		body           string
		createStatus   int
		createBody     string
		createError    error
		createTime     time.Duration
		ask            func(*http.Request, int) (*http.Response, error)
		hangsDownload  bool
		downloadStatus int
		breaksDownload bool
		wantCode       int
		wantMessage    string
		hiddenWords    string
		wantLogged     string
		wantDownloads  int
		wantTime       time.Duration
	}{
		"the host refuses the request":  {body: `{"prompt":"a cat"}`, wantCode: http.StatusBadRequest, wantMessage: "width"},
		"the node refuses the request":  {createStatus: 422, createBody: `{"detail":"size must be divisible by 16"}`, wantCode: http.StatusBadRequest, wantMessage: "divisible"},
		"the refusal quotes the prompt": {createStatus: 400, createBody: `{"detail":"bad prompt: a cat"}`, wantCode: http.StatusBadRequest, wantMessage: "bad prompt: a cat"},
		"a refusal without a reason":    {createStatus: 422, createBody: `{"detail":null}`, wantCode: http.StatusBadRequest, wantMessage: "answered 422"},
		"the node has no plugin":        {createStatus: 404, createBody: `{"detail":"Not Found"}`, wantCode: http.StatusBadGateway, wantMessage: "could not make", hiddenWords: "Not Found", wantLogged: "answered 404 with 9 bytes"},
		"the generation breaks down":    {createStatus: 500, createBody: `{"detail":"no file /models/h3"}`, wantCode: http.StatusBadGateway, wantMessage: "could not make", hiddenWords: "no file /models/h3", wantLogged: "answered 500 with 18 bytes"},
		"the failure quotes the prompt": {createStatus: 500, createBody: `{"detail":"cannot render: a cat"}`, wantCode: http.StatusBadGateway, wantMessage: "could not make", hiddenWords: "cannot render: a cat", wantLogged: "answered 500 with 20 bytes"},
		"the node's proxy gives up":     {createStatus: 502, createBody: "vLLM connection failed", createTime: 30 * time.Second, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantTime: 30 * time.Second},
		"the connection breaks":         {createError: io.ErrUnexpectedEOF, createTime: 3 * time.Second, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantTime: 3 * time.Second},
		"the order is never answered":   {createTime: time.Hour, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantTime: callTimeout},
		"the order gets no id":          {createBody: `{"status":"queued"}`, wantCode: http.StatusBadGateway, wantMessage: "could not make"},
		"the generation fails":          {ask: says(`{"id":"c0de","status":"failed","error":"cannot render: a cat","seconds":1.5}`), wantCode: http.StatusBadGateway, wantMessage: "could not make", hiddenWords: "cannot render: a cat", wantLogged: "failed video with 20 bytes"},
		"the engine stops":              {ask: says(`{"id":"c0de","status":"failed","error":"the engine stopped"}`), wantCode: http.StatusBadGateway, wantMessage: "could not make", wantLogged: "failed video with 18 bytes"},
		"an unknown id":                 {ask: answers(http.StatusNotFound, `{"detail":"no generation c0de"}`), wantCode: http.StatusBadGateway, wantMessage: "does not know"},
		"another request was made":      {ask: says(madeAnswer(strings.Replace(madeCat, "a cat", "a dog", 1))), wantCode: http.StatusBadGateway, wantMessage: "could not make"},
		"fewer steps than asked":        {body: strings.Replace(catVideo, `"fps":24`, `"fps":24,"num_inference_steps":40`, 1), ask: says(madeAnswer(strings.Replace(madeCat, `"seed":7`, `"seed":7,"num_inference_steps":1`, 1))), wantCode: http.StatusBadGateway, wantMessage: "could not make", wantLogged: "num_inference_steps"},
		"no commitment":                 {ask: says(`{"status":"completed","request":` + madeCat + `}`), wantCode: http.StatusBadGateway, wantMessage: "could not make", wantTime: nodeSilence},
		"an unknown status":             {ask: says(`{"status":"paused"}`), wantCode: http.StatusBadGateway, wantMessage: "could not make", wantTime: nodeSilence},
		"an answer nobody can read":     {ask: says(`<html>`), wantCode: http.StatusBadGateway, wantMessage: "could not make", wantTime: nodeSilence},
		"a node that answers 500":       {ask: answers(http.StatusInternalServerError, ``), wantCode: http.StatusBadGateway, wantMessage: "could not make", wantTime: nodeSilence},
		"a question that hangs":         {ask: func(request *http.Request, _ int) (*http.Response, error) { return nil, hang(request) }, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantTime: 10*callTimeout + 9*askPause},
		"a download that hangs":         {hangsDownload: true, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantDownloads: maxDownloadTries, wantTime: maxDownloadTries*nodeSilence + (maxDownloadTries-1)*askPause},
		"the node forgets the video":    {downloadStatus: 404, wantCode: http.StatusBadGateway, wantMessage: "does not know", wantDownloads: 1},
		"the file never arrives whole":  {breaksDownload: true, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantDownloads: maxDownloadTries, wantTime: (maxDownloadTries - 1) * askPause},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				scripted := &mlNode{createBody: testCase.createBody, createTime: testCase.createTime, ask: testCase.ask, hangsDownload: testCase.hangsDownload, downloadStatus: testCase.downloadStatus}
				if testCase.createStatus != 0 {
					scripted.createStatuses = []int{testCase.createStatus}
				}
				if testCase.createError != nil {
					scripted.createErrors = []error{testCase.createError}
				}
				if testCase.breaksDownload {
					scripted.brokenDownloads = maxDownloadTries
				}
				directory := t.TempDir()
				runner, library := newTestRunner(t, scripted, directory)
				hostLog := captureLog(t)
				task := catTask(7)
				wantCreates := []string{testEndpoint}
				if testCase.body != "" {
					task.Body = []byte(testCase.body)
				}
				if testCase.wantMessage == "width" {
					wantCreates = nil
				}
				started := time.Now()

				answer, err := runner.Generate(context.Background(), task, lockTestNode)

				require.NoError(t, err)
				require.Equal(t, testCase.wantTime, time.Since(started))
				require.Zero(t, answer.Tokens)
				require.True(t, IsFailure(answer.Response))
				failure := decodeResponse(t, answer).Error
				require.Equal(t, testCase.wantCode, failure.Code)
				require.Contains(t, failure.Message, testCase.wantMessage)
				require.NotContains(t, failure.Message, testEndpoint)
				require.Contains(t, hostLog.String(), testCase.wantLogged)
				if testCase.hiddenWords != "" {
					require.NotContains(t, failure.Message, testCase.hiddenWords)
					require.NotContains(t, hostLog.String(), testCase.hiddenWords)
					require.Contains(t, hostLog.String(), "escrow_id=42 nonce=7")
				}
				require.NotContains(t, hostLog.String(), "a cat")
				state, err := library.State(testEscrow, 7)
				require.NoError(t, err)
				require.Equal(t, State{Status: StatusFailed, Error: failure}, state)
				requireKeptFiles(t, directory, "42-7.json")
				require.Equal(t, wantCreates, scripted.creates())
				require.Len(t, scripted.downloads, testCase.wantDownloads)
			})
		})
	}
}

// Test flow:
//  1. Give the video to a node that cannot be reached, and to one that answers 503.
//  2. Assert the next node makes it, once, and the file comes from that node.
func TestAVideoNoNodeBeganMovesToTheNextNode(t *testing.T) {
	for name, scripted := range map[string]*mlNode{
		"a failed dial": {createErrors: []error{&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}},
		"no backend":    {createStatuses: []int{http.StatusServiceUnavailable}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runner, _ := newTestRunner(t, scripted, t.TempDir())

				answer, err := runner.Generate(testContext(t), catTask(7), lockTestNode)

				require.NoError(t, err)
				require.EqualValues(t, 108_000, answer.Tokens)
				require.Equal(t, []string{testEndpoint, nextEndpoint}, scripted.creates())
				require.Equal(t, []string{"GET " + nextEndpoint + "/v1/videos/committed/c0de/content"}, scripted.downloads)
			})
		})
	}
}

// Test flow:
//  1. Ask for videos whose prompts grow six times in JSON: the longest one a record holds, and one character more.
//  2. Assert the first is made and its record is no longer than a gateway reads.
//  3. Assert the second is refused at no cost before any node is asked.
func TestARecordIsNeverLongerThanAGatewayReads(t *testing.T) {
	const escaped = `\u003c`
	spare := maxRecordSize - recordReserve - len(mustEncode(t, Request{Model: "m", Width: 1280, Height: 720, Seconds: 5, FPS: 24, MaxTokens: 108_000}))
	longest := spare / len(escaped)
	for name, testCase := range map[string]struct {
		length int
		isMade bool
	}{"longest": {longest, true}, "too long": {longest + 1, false}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				prompt := strings.Repeat("<", testCase.length)
				scripted := &mlNode{madeRequest: strings.Replace(madeCat, "a cat", prompt, 1)}
				runner, _ := newTestRunner(t, scripted, t.TempDir())
				task := catTask(7)
				task.Body = []byte(strings.Replace(catVideo, "a cat", prompt, 1))

				answer, err := runner.Generate(testContext(t), task, lockTestNode)

				require.NoError(t, err)
				if testCase.isMade {
					require.EqualValues(t, 108_000, answer.Tokens)
					require.LessOrEqual(t, len(answer.Response), maxRecordSize)
					return
				}
				require.Zero(t, answer.Tokens)
				require.Equal(t, http.StatusBadRequest, decodeResponse(t, answer).Error.Code)
				require.Empty(t, scripted.creates())
			})
		})
	}
}

func mustEncode(t *testing.T, request Request) []byte {
	t.Helper()
	encoded, err := json.Marshal(request)
	require.NoError(t, err)
	return encoded
}

// Test flow:
//  1. Describe a final download error that the file handling wrapped in a path.
//  2. Assert the owner gets the reason without the path.
func TestAFailedDownloadNamesNoPath(t *testing.T) {
	kept := errors.Join(fmt.Errorf("keep a video file: %w", errVideoEmpty), errors.New("remove /data/videos/42-7.mp4"))

	failure := describeFailure(kept)

	require.Equal(t, http.StatusBadGateway, failure.Code)
	require.Equal(t, errVideoEmpty.Error(), failure.Message)
}

// Test flow:
//  1. Leave a job as a stopped process does, with the node's id of the video and no file.
//  2. Assert a new process asks about it, downloads it without ordering a second one, and signs what an undisturbed run signs.
func TestARestartedHostGoesOnWithItsVideo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		undisturbed, _ := newTestRunner(t, finishingNode(), t.TempDir())
		want, err := undisturbed.Generate(context.Background(), catTask(7), lockTestNode)
		require.NoError(t, err)
		scripted := finishingNode()
		directory := t.TempDir()
		runner, library := newTestRunner(t, scripted, directory)
		leaveJob(t, library, "c0de", time.Now().Add(-2*videoRetention))

		answer, err := runner.Generate(context.Background(), catTask(7), lockTestNode)

		require.NoError(t, err)
		require.Equal(t, want, answer)
		require.Empty(t, scripted.creates())
		stored, err := library.load(videoKey{testEscrow, 7})
		require.NoError(t, err)
		require.Zero(t, stored.MadeAt, "a video a restarted process saw made has no known age")
		requireKeptFiles(t, directory, "42-7.json", "42-7.mp4")
	})
}

// Test flow:
//  1. Leave a job whose process stopped while it was ordering, so the node's id is not known.
//  2. Assert the video fails at no cost and no node is asked: it may be making the first one.
func TestAVideoLostWhileOrderedIsNotStartedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := finishingNode()
		runner, library := newTestRunner(t, scripted, t.TempDir())
		leaveJob(t, library, "", time.Now())

		answer, err := runner.Generate(context.Background(), catTask(7), lockTestNode)

		require.NoError(t, err)
		require.Zero(t, answer.Tokens)
		require.Equal(t, http.StatusBadGateway, decodeResponse(t, answer).Error.Code)
		require.Empty(t, scripted.creates())
		require.Zero(t, scripted.asks)
	})
}

// Test flow:
//  1. Order a video whose prompt holds characters JSON may escape, on a node that reports progress for hours, with a silence of nine minutes twice.
//  2. Assert the node's id and the signed prompt are on disk before the first question and are read back byte for byte.
//  3. Assert the progress is served while it runs, the job stays fresh, the video is made, and one order was placed.
func TestAVideoIsAskedAboutUntilItIsMade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const hours = 4 * time.Hour
		prompt := strings.Replace(catVideo, "a cat", "<a&cat>", 1)
		scripted := finishingNode()
		scripted.madeRequest = strings.Replace(madeCat, "a cat", "<a&cat>", 1)
		directory := t.TempDir()
		runner, library := newTestRunner(t, scripted, directory)
		started := time.Now()
		scripted.ask = func(_ *http.Request, count int) (*http.Response, error) {
			if count == 0 {
				stored, err := library.load(videoKey{testEscrow, 7})
				require.NoError(t, err)
				require.Equal(t, "c0de", stored.VideoID)
				prompts, err := runner.Prompts(testEscrow)
				require.NoError(t, err)
				require.Equal(t, map[uint64][]byte{7: []byte(prompt)}, prompts)
			}
			elapsed := time.Since(started)
			silent := elapsed > time.Hour && elapsed < time.Hour+9*time.Minute || elapsed > 2*time.Hour && elapsed < 2*time.Hour+9*time.Minute
			switch {
			case silent:
				return nil, io.ErrUnexpectedEOF
			case elapsed < hours:
				return jsonAnswer(http.StatusOK, `{"status":"in_progress","progress":41}`)
			}
			return jsonAnswer(http.StatusOK, madeAnswer(scripted.madeRequest))
		}
		task := catTask(7)
		task.Body = []byte(prompt)
		done := make(chan Answer, 1)
		go func() {
			answer, err := runner.Generate(context.Background(), task, lockTestNode)
			assert.NoError(t, err)
			done <- answer
		}()

		time.Sleep(3 * time.Hour)
		synctest.Wait()
		state, err := library.State(testEscrow, 7)
		require.NoError(t, err)
		require.Equal(t, State{Status: StatusInProgress, Progress: 41}, state)
		require.ErrorIs(t, library.Delete(testEscrow, 7), ErrStillRunning)
		info, err := os.Stat(library.path(videoKey{testEscrow, 7}, jobSuffix))
		require.NoError(t, err)
		require.Less(t, time.Since(info.ModTime()), time.Minute)

		require.NotZero(t, (<-done).Tokens)
		require.Len(t, scripted.creates(), 1)
		stored, err := library.load(videoKey{testEscrow, 7})
		require.NoError(t, err)
		require.WithinDuration(t, started.Add(hours), stored.MadeAt, askPause)
	})
}

func leaveJob(t *testing.T, library *Library, videoID string, changedAt time.Time) {
	t.Helper()
	key := videoKey{testEscrow, 7}
	require.NoError(t, library.save(key, job{
		Endpoint: testEndpoint, VideoID: videoID, Prompt: []byte(catVideo), State: State{Status: StatusInProgress},
	}))
	require.NoError(t, os.Chtimes(library.path(key, jobSuffix), changedAt, changedAt))
}

func says(body string) func(*http.Request, int) (*http.Response, error) {
	return answers(http.StatusOK, body)
}

func answers(status int, body string) func(*http.Request, int) (*http.Response, error) {
	return func(*http.Request, int) (*http.Response, error) { return jsonAnswer(status, body) }
}

// Test flow:
//  1. Break off the first two downloads of a finished video.
//  2. Assert the third is kept whole, without a second video or a partial file.
func TestABrokenDownloadIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := finishingNode()
		scripted.brokenDownloads = 2
		directory := t.TempDir()
		runner, _ := newTestRunner(t, scripted, directory)

		answer, err := runner.Generate(testContext(t), catTask(7), lockTestNode)

		require.NoError(t, err)
		require.EqualValues(t, len(movie), decodeResponse(t, answer).Bytes)
		require.Len(t, scripted.creates(), 1)
		requireKeptFiles(t, directory, "42-7.json", "42-7.mp4")
	})
}

// Test flow:
//  1. Take the video directory away while the node makes the video.
//  2. Assert the video fails at no cost, without the path in its reason and without a second video.
func TestAVideoTheHostCannotRecordCostsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := finishingNode()
		directory := t.TempDir()
		scripted.onCreate = func() { _ = os.RemoveAll(directory) }
		runner, _ := newTestRunner(t, scripted, directory)

		answer, err := runner.Generate(testContext(t), catTask(7), lockTestNode)

		require.NoError(t, err)
		require.Zero(t, answer.Tokens)
		require.NotContains(t, decodeResponse(t, answer).Error.Message, directory)
		require.Len(t, scripted.creates(), 1)
	})
}

// Test flow:
//  1. Write one file twice at the same time, as two processes of a host may.
//  2. Assert the later one is kept whole and no partial file is left, also after a write that fails.
func TestTwoWritersOfOneFileDoNotMix(t *testing.T) {
	directory := t.TempDir()
	library, err := NewLibrary(directory)
	require.NoError(t, err)
	path := library.path(videoKey{testEscrow, 7}, fileSuffix)
	write := func(content string) func(io.Writer) (int64, error) {
		return func(file io.Writer) (int64, error) {
			written, err := io.WriteString(file, content)
			return int64(written), err
		}
	}

	_, err = library.replace(path, func(file io.Writer) (int64, error) {
		_, innerErr := library.replace(path, write("the other process"))
		require.NoError(t, innerErr)
		return write(movie)(file)
	})
	require.NoError(t, err)
	_, err = library.replace(path, func(io.Writer) (int64, error) { return 0, errors.New("broke off") })
	require.ErrorContains(t, err, "broke off")

	kept, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, movie, string(kept))
	requireKeptFiles(t, directory, "42-7.mp4")
}

// Test flow:
//  1. Keep two finished videos, age the files of one past the retention and make a third video.
//  2. Assert the new run removed the expired one only, and the owner can delete the others.
func TestVideosLeaveTheDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		directory := t.TempDir()
		runner, library := newTestRunner(t, finishingNode(), directory)
		makeVideo := func(nonce uint64) {
			_, err := runner.Generate(testContext(t), catTask(nonce), lockTestNode)
			require.NoError(t, err)
		}
		makeVideo(1)
		makeVideo(2)
		expired := time.Now().Add(-2 * videoRetention)
		for _, suffix := range []string{jobSuffix, fileSuffix} {
			require.NoError(t, os.Chtimes(library.path(videoKey{testEscrow, 1}, suffix), expired, expired))
		}

		makeVideo(3)

		_, err := library.State(testEscrow, 1)
		require.ErrorIs(t, err, ErrNotFound)
		requireKeptFiles(t, directory, "42-2.json", "42-2.mp4", "42-3.json", "42-3.mp4")
		require.NoError(t, library.Delete(testEscrow, 2))
		require.NoError(t, library.Delete(testEscrow, 3))
		require.ErrorIs(t, library.Delete(testEscrow, 2), ErrNotFound)
		requireKeptFiles(t, directory)
	})
}

// Test flow:
//  1. Read a node's error message in the shapes vLLM and FastAPI send, and a very long one.
//  2. Assert the text is found and cut.
func TestTheNodesOwnWordsReachTheOwner(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":{"message":"bad size"}}`: "bad size",
		`{"message":"bad size"}`:           "bad size",
		`{"detail":"bad size"}`:            "bad size",
		`{"detail":[{"loc":["size"]}]}`:    `[{"loc":["size"]}]`,
		`{"detail":null}`:                  "",
		`<html>`:                           "",
		`{"detail":"` + strings.Repeat("я", maxMessageLength+1) + `"}`: strings.Repeat("я", maxMessageLength),
	} {
		require.Equal(t, want, readNodeMessage(strings.NewReader(body)))
	}
}

// Test flow:
//  1. Leave an unfinished job older than the retention, and one older than the time an unfinished one is kept.
//  2. Assert the clean-up keeps the first, so that its video is not ordered again, and removes the second.
func TestAnUnfinishedVideoOutlivesTheRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		directory := t.TempDir()
		_, library := newTestRunner(t, finishingNode(), directory)
		leaveJob(t, library, "c0de", time.Now().Add(-2*videoRetention))

		require.NoError(t, library.RemoveExpired(time.Now()))
		requireKeptFiles(t, directory, "42-7.json")

		require.NoError(t, library.RemoveExpired(time.Now().Add(unfinishedRetention)))
		requireKeptFiles(t, directory)
	})
}

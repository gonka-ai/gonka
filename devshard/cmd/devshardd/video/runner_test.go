package video

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"common/completionapi"
)

const (
	testEscrow    = "42"
	testRunBudget = 32 * time.Minute
	testEndpoint  = "http://ml-node"
	movie         = "not really an mp4"
	createdVideo  = `{"id":"video-1","status":"queued"}`

	nodeRestarting = "restarting"
)

func lockTestNode(_ context.Context, run func(string) (*http.Response, error)) (*http.Response, error) {
	return run(testEndpoint)
}

func newTestRunner(t *testing.T, scripted *mlNode, directory string, maxRunning int) (*Runner, *Library) {
	t.Helper()
	library, err := NewLibrary(directory, maxRunning, time.Hour)
	require.NoError(t, err)
	return NewRunner(library, &http.Client{Transport: scripted}), library
}

func catTask(nonce uint64) Task {
	return Task{EscrowID: testEscrow, Nonce: nonce, Model: "m", Body: []byte(catVideo)}
}

func resumedCatTask(nonce uint64) Task {
	task := catTask(nonce)
	task.IsStartedElsewhere = true
	return task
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
//  1. Generate a video on a node that queues it, works on it and completes it.
//  2. Assert the node got only the allowed fields, the file is kept and the answer claims the video's tokens.
//  3. Assert the node's copy is deleted and a second call answers from disk without the node.
func TestAVideoIsMadeOnceAndKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := scriptedNode(`{"status":"queued"}`, `{"status":"in_progress","progress":40}`, `{"status":"completed","progress":100}`)
		runner, library := newTestRunner(t, scripted, t.TempDir(), 1)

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
		creates, deletes := scripted.counts()
		require.Equal(t, 1, creates)
		require.Equal(t, 1, deletes)
	})
}

// Test flow:
//  1. Generate videos the node refuses, fails, forgets, never finishes or never hands over, and one the host itself refuses.
//  2. Assert each still has an answer, at no cost, with the code of the side at fault, a minute before the run's deadline at the latest, or nodeDeleteTimeout later when the node hangs on the delete.
//  3. Assert the node's words about its own failure are in neither the answer nor the host's log, which has their status and length, and the prompt is not in the log.
//  4. Assert the owner reads the same reason from the host.
func TestAVideoThatCannotBeMadeCostsNothing(t *testing.T) {
	for name, testCase := range map[string]struct {
		body            string
		createStatus    int
		createBody      string
		status          string
		pollStatus      int
		hangsOnDelete   bool
		brokenDownloads int
		wantCode        int
		wantMessage     string
		hiddenWords     string
		wantLogged      string
		wantDeletes     int
		wantTime        time.Duration
	}{
		"the host refuses the request":  {body: `{"prompt":"a cat"}`, wantCode: http.StatusBadRequest, wantMessage: "width"},
		"the node refuses the request":  {createStatus: 422, createBody: `{"detail":"size must be divisible by 16"}`, wantCode: http.StatusBadRequest, wantMessage: "divisible"},
		"the refusal quotes the prompt": {createStatus: 400, createBody: `{"detail":"bad prompt: a cat"}`, wantCode: http.StatusBadRequest, wantMessage: "bad prompt: a cat"},
		"the node has no video API":     {createStatus: 404, createBody: `{"detail":"Not Found"}`, wantCode: http.StatusBadGateway, wantMessage: "could not make", hiddenWords: "Not Found", wantLogged: "answered 404 with 9 bytes"},
		"the node gives no id":          {createStatus: 200, createBody: `{}`, wantCode: http.StatusBadGateway, wantMessage: "could not make"},
		"the generation fails":          {createStatus: 200, createBody: createdVideo, status: `{"status":"failed","error":{"code":"x","message":"out of memory"}}`, wantCode: http.StatusBadGateway, wantMessage: "could not make", hiddenWords: "out of memory", wantLogged: "answered 200 with 13 bytes", wantDeletes: 1},
		"the generation breaks down":    {createStatus: 200, createBody: createdVideo, status: `{"status":"failed","error":{"code":500,"message":"no file /models/h3"}}`, pollStatus: 500, wantCode: http.StatusBadGateway, wantMessage: "could not make", hiddenWords: "no file /models/h3", wantLogged: "answered 500 with 18 bytes", wantDeletes: 1},
		"the failure quotes the prompt": {createStatus: 200, createBody: createdVideo, status: `{"status":"failed","error":{"code":500,"message":"cannot render: a cat"}}`, pollStatus: 500, wantCode: http.StatusBadGateway, wantMessage: "could not make", hiddenWords: "cannot render: a cat", wantLogged: "answered 500 with 20 bytes", wantDeletes: 1},
		"the model refuses the video":   {createStatus: 200, createBody: createdVideo, status: `{"status":"failed","error":{"code":400,"message":"too many frames"}}`, pollStatus: 400, wantCode: http.StatusBadRequest, wantMessage: "too many frames", wantDeletes: 1},
		"a refusal without a reason":    {createStatus: 200, createBody: createdVideo, status: `{"status":"failed","error":null}`, pollStatus: 422, wantCode: http.StatusBadRequest, wantMessage: "answered 422", wantDeletes: 1},
		"an error about a running job":  {createStatus: 200, createBody: createdVideo, status: `{"status":"in_progress"}`, pollStatus: 500, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantDeletes: 1, wantTime: (maxMissedPolls - 1) * pollInterval},
		"the node forgets the video":    {createStatus: 200, createBody: createdVideo, status: "", wantCode: http.StatusBadGateway, wantMessage: "does not know", wantDeletes: 1},
		"the node does not come back":   {createStatus: 200, createBody: createdVideo, status: nodeRestarting, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantDeletes: 1, wantTime: (maxMissedPolls - 1) * pollInterval},
		"the node never finishes":       {createStatus: 200, createBody: createdVideo, status: `{"status":"in_progress"}`, wantCode: http.StatusGatewayTimeout, wantMessage: "in time", wantDeletes: 1, wantTime: testRunBudget - finishMargin},
		"the node hangs on the delete":  {createStatus: 200, createBody: createdVideo, status: `{"status":"in_progress"}`, hangsOnDelete: true, wantCode: http.StatusGatewayTimeout, wantMessage: "in time", wantDeletes: 1, wantTime: testRunBudget - finishMargin + nodeDeleteTimeout},
		"the file never arrives whole":  {createStatus: 200, createBody: createdVideo, status: `{"status":"completed"}`, brokenDownloads: maxMissedPolls, wantCode: http.StatusBadGateway, wantMessage: "could not make", wantDeletes: 1, wantTime: (maxMissedPolls - 1) * pollInterval},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				scripted := scriptedNode(testCase.status)
				scripted.createStatus, scripted.createBody, scripted.brokenDownloads = testCase.createStatus, testCase.createBody, testCase.brokenDownloads
				scripted.pollStatus, scripted.hangsOnDelete = testCase.pollStatus, testCase.hangsOnDelete
				directory := t.TempDir()
				runner, library := newTestRunner(t, scripted, directory, 1)
				hostLog := captureLog(t)
				task := catTask(7)
				if testCase.body != "" {
					task.Body = []byte(testCase.body)
				}
				started := time.Now()

				answer, err := runner.Generate(testContext(t), task, lockTestNode)

				require.NoError(t, err)
				require.Equal(t, testCase.wantTime, time.Since(started))
				require.Zero(t, answer.Tokens)
				require.True(t, IsFailure(answer.Response))
				failure := decodeResponse(t, answer).Error
				require.Equal(t, testCase.wantCode, failure.Code)
				require.Contains(t, failure.Message, testCase.wantMessage)
				require.NotContains(t, failure.Message, testEndpoint)
				if testCase.wantLogged != "" {
					require.NotContains(t, failure.Message, testCase.hiddenWords)
					require.NotContains(t, hostLog.String(), testCase.hiddenWords)
					require.Contains(t, hostLog.String(), testCase.wantLogged)
					require.Contains(t, hostLog.String(), "escrow_id=42 nonce=7")
				}
				require.NotContains(t, hostLog.String(), "a cat")
				state, err := library.State(testEscrow, 7)
				require.NoError(t, err)
				require.Equal(t, State{Status: StatusFailed, Error: failure}, state)
				requireKeptFiles(t, directory, "42-7.json")
				_, deletes := scripted.counts()
				require.Equal(t, testCase.wantDeletes, deletes)
				require.Zero(t, library.running, "the place is free again")
			})
		})
	}
}

// Test flow:
//  1. Describe a final download error that the file handling wrapped in a path.
//  2. Assert the owner gets the reason without the path.
func TestAFailedDownloadNamesNoPath(t *testing.T) {
	kept := errors.Join(fmt.Errorf("keep a video file: %w", errVideoEmpty), errors.New("remove /data/videos/42-7.mp4"))

	failure := describeFailure(context.Background(), kept)

	require.Equal(t, http.StatusBadGateway, failure.Code)
	require.Equal(t, errVideoEmpty.Error(), failure.Message)
}

// Test flow:
//  1. Fill the host's only place with a video the node keeps working on.
//  2. Assert the next one is refused at no cost, never reaches the node and its owner can read why, while the running one reports progress.
//  3. Let the first finish and assert the place is free.
func TestAHostMakesNoMoreVideosAtOnceThanItsLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := scriptedNode(`{"status":"in_progress","progress":40}`, `{"status":"in_progress","progress":40}`, `{"status":"completed"}`)
		runner, library := newTestRunner(t, scripted, t.TempDir(), 1)
		first := make(chan error, 1)
		go func() {
			_, err := runner.Generate(testContext(t), catTask(1), lockTestNode)
			first <- err
		}()
		time.Sleep(pollInterval / 2)
		state, err := library.State(testEscrow, 1)
		require.NoError(t, err)
		require.Equal(t, State{Status: StatusInProgress, Progress: 40}, state)
		require.ErrorIs(t, library.Delete(testEscrow, 1), ErrStillRunning)

		second, err := runner.Generate(testContext(t), catTask(2), lockTestNode)
		require.NoError(t, err)
		require.Zero(t, second.Tokens)
		refusal := decodeResponse(t, second).Error
		require.Equal(t, http.StatusTooManyRequests, refusal.Code)
		state, err = library.State(testEscrow, 2)
		require.NoError(t, err)
		require.Equal(t, State{Status: StatusFailed, Error: refusal}, state)
		creates, _ := scripted.counts()
		require.Equal(t, 1, creates)

		require.NoError(t, <-first)
		third, err := runner.Generate(testContext(t), catTask(3), lockTestNode)
		require.NoError(t, err)
		require.NotZero(t, third.Tokens)
	})
}

// Test flow:
//  1. Leave a job on disk as a stopped process does: the node already works on it.
//  2. Assert a new process reports it as interrupted, then resumes it without asking for a second video, even with no free place.
func TestARestartedHostResumesTheVideoItStarted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := scriptedNode(`{"status":"completed"}`)
		runner, library := newTestRunner(t, scripted, t.TempDir(), 0)
		leaveJob(t, library, "video-1", time.Now().Add(-2*watcherTimeout))

		state, err := library.State(testEscrow, 7)
		require.NoError(t, err)
		require.Equal(t, State{Status: StatusInterrupted}, state)

		answer, err := runner.Generate(testContext(t), resumedCatTask(7), lockTestNode)
		require.NoError(t, err)
		require.EqualValues(t, 108_000, answer.Tokens)
		creates, _ := scripted.counts()
		require.Zero(t, creates)
	})
}

// Test flow:
//  1. Leave a job whose process stopped before the node took the video, on a host with no free place.
//  2. Assert the resumed video counts against the limit like a new one.
func TestAVideoTheNodeNeverTookWaitsForAPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := scriptedNode(`{"status":"completed"}`)
		runner, library := newTestRunner(t, scripted, t.TempDir(), 0)
		leaveJob(t, library, "", time.Now().Add(-2*watcherTimeout))

		answer, err := runner.Generate(testContext(t), resumedCatTask(7), lockTestNode)

		require.NoError(t, err)
		require.Equal(t, http.StatusTooManyRequests, decodeResponse(t, answer).Error.Code)
		creates, _ := scripted.counts()
		require.Zero(t, creates)
	})
}

// Test flow:
//  1. Send again a nonce whose video another process of this host is still generating, and one nobody here began.
//  2. Assert neither gives an answer, so the host never signs two finishes for one video.
func TestAVideoOfAnotherProcessIsLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := scriptedNode(`{"status":"completed"}`)
		runner, library := newTestRunner(t, scripted, t.TempDir(), 1)
		leaveJob(t, library, "video-1", time.Now())

		state, err := library.State(testEscrow, 7)
		require.NoError(t, err)
		require.Equal(t, StatusInProgress, state.Status)
		for _, nonce := range []uint64{7, 8} {
			_, err := runner.Generate(testContext(t), resumedCatTask(nonce), lockTestNode)
			require.ErrorIs(t, err, ErrNotStarted)
		}
		creates, deletes := scripted.counts()
		require.Zero(t, creates+deletes)
	})
}

// Test flow:
//  1. Leave an interrupted job on disk whose files are older than the retention.
//  2. Sweep, or make another video, and assert the job is gone and the node was asked to delete its video.
//  3. Resume such a job instead, and assert the only delete is the one after its download.
func TestAnExpiredInterruptedVideoLeavesTheNode(t *testing.T) {
	expired := -2 * time.Hour
	for name, testCase := range map[string]struct {
		act         func(*testing.T, *Runner) error
		wantDeletes int
		wantFiles   []string
	}{
		"swept": {
			act:         func(t *testing.T, runner *Runner) error { return runner.RemoveExpired(t.Context(), time.Now()) },
			wantDeletes: 1,
		},
		"swept by another video": {
			act: func(t *testing.T, runner *Runner) error {
				_, err := runner.Generate(testContext(t), catTask(8), lockTestNode)
				return err
			},
			wantDeletes: 2,
			wantFiles:   []string{"42-8.json", "42-8.mp4"},
		},
		"resumed": {
			act: func(t *testing.T, runner *Runner) error {
				answer, err := runner.Generate(testContext(t), resumedCatTask(7), lockTestNode)
				require.NotZero(t, answer.Tokens)
				return err
			},
			wantDeletes: 1,
			wantFiles:   []string{"42-7.json", "42-7.mp4"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				scripted := scriptedNode(`{"status":"completed"}`)
				directory := t.TempDir()
				runner, library := newTestRunner(t, scripted, directory, 1)
				leaveJob(t, library, "video-1", time.Now().Add(expired))

				require.NoError(t, testCase.act(t, runner))

				_, deletes := scripted.counts()
				require.Equal(t, testCase.wantDeletes, deletes)
				requireKeptFiles(t, directory, testCase.wantFiles...)
			})
		})
	}
}

func leaveJob(t *testing.T, library *Library, videoID string, touchedAt time.Time) {
	t.Helper()
	key := videoKey{testEscrow, 7}
	require.NoError(t, library.save(key, job{
		Endpoint: testEndpoint, VideoID: videoID, Deadline: time.Now().Add(testRunBudget),
		State: State{Status: StatusInProgress, Progress: 40},
	}))
	require.NoError(t, os.Chtimes(library.path(key, jobSuffix), touchedAt, touchedAt))
}

// Test flow:
//  1. Let a run spend ten minutes waiting for a free node, and another ten minutes on one download.
//  2. Halfway, assert the video does not look abandoned and another process of the host leaves it alone.
//  3. Assert it is made once.
func TestALongStepDoesNotLookAbandoned(t *testing.T) {
	const longStep = 10 * time.Minute
	for name, testCase := range map[string]struct{ waitForNode, downloadTime time.Duration }{
		"waiting for a node": {waitForNode: longStep},
		"downloading":        {downloadTime: longStep},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				scripted := scriptedNode(`{"status":"completed"}`)
				scripted.downloadTime = testCase.downloadTime
				directory := t.TempDir()
				runner, _ := newTestRunner(t, scripted, directory, 1)
				otherProcess, library := newTestRunner(t, scripted, directory, 1)
				first := make(chan error, 1)
				go func() {
					_, err := runner.Generate(testContext(t), catTask(7), func(ctx context.Context, run func(string) (*http.Response, error)) (*http.Response, error) {
						time.Sleep(testCase.waitForNode)
						return lockTestNode(ctx, run)
					})
					first <- err
				}()
				time.Sleep(longStep / 2)

				state, err := library.State(testEscrow, 7)
				require.NoError(t, err)
				require.Equal(t, StatusQueued, state.Status)
				_, err = otherProcess.Generate(testContext(t), resumedCatTask(7), lockTestNode)
				require.ErrorIs(t, err, ErrNotStarted)

				require.NoError(t, <-first)
				creates, deletes := scripted.counts()
				require.Equal(t, 1, creates)
				require.Equal(t, 1, deletes)
				requireKeptFiles(t, directory, "42-7.json", "42-7.mp4")
			})
		})
	}
}

// Test flow:
//  1. Break off the first two downloads of a finished video.
//  2. Assert the third is kept whole, without a second video or a partial file.
func TestABrokenDownloadIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := scriptedNode(`{"status":"completed"}`)
		scripted.brokenDownloads = 2
		directory := t.TempDir()
		runner, _ := newTestRunner(t, scripted, directory, 1)

		answer, err := runner.Generate(testContext(t), catTask(7), lockTestNode)

		require.NoError(t, err)
		require.EqualValues(t, len(movie), decodeResponse(t, answer).Bytes)
		creates, _ := scripted.counts()
		require.Equal(t, 1, creates)
		requireKeptFiles(t, directory, "42-7.json", "42-7.mp4")
	})
}

// Test flow:
//  1. Take the video directory away while the node accepts the video.
//  2. Assert the node's copy is deleted, since the host could never find it again, and the answer costs nothing.
func TestAVideoTheHostCannotRecordIsTakenOffTheNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripted := scriptedNode(`{"status":"completed"}`)
		directory := t.TempDir()
		scripted.onCreate = func() { _ = os.RemoveAll(directory) }
		runner, _ := newTestRunner(t, scripted, directory, 1)

		answer, err := runner.Generate(testContext(t), catTask(7), lockTestNode)

		require.NoError(t, err)
		require.Zero(t, answer.Tokens)
		require.NotContains(t, decodeResponse(t, answer).Error.Message, directory)
		_, deletes := scripted.counts()
		require.Equal(t, 1, deletes)
	})
}

// Test flow:
//  1. Write one file twice at the same time, as two processes of a host may.
//  2. Assert the later one is kept whole and no partial file is left, also after a write that fails.
func TestTwoWritersOfOneFileDoNotMix(t *testing.T) {
	directory := t.TempDir()
	library, err := NewLibrary(directory, 1, time.Hour)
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
		runner, library := newTestRunner(t, scriptedNode(`{"status":"completed"}`), directory, 1)
		makeVideo := func(nonce uint64) {
			_, err := runner.Generate(testContext(t), catTask(nonce), lockTestNode)
			require.NoError(t, err)
		}
		makeVideo(1)
		makeVideo(2)
		expired := time.Now().Add(-2 * time.Hour)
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

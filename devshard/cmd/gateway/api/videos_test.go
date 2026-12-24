package api

import (
	"context"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/store"
	"devshard/cmd/gateway/videos"
)

const videoBody = `{"model":"qwen","prompt":"a cat","size":"1280x720","seconds":"4","fps":24}`

type fakeVideos struct {
	records   map[string]store.VideoRecord
	orders    []videos.Order
	createErr error
	repeats   string
	findErr   error
	refusal   string
	file      func(byteRange string) (*http.Response, error)
	deleted   []string
	deleteErr error
}

func (f *fakeVideos) Create(_ context.Context, order videos.Order) (store.VideoRecord, error) {
	f.orders = append(f.orders, order)
	if f.createErr != nil {
		return store.VideoRecord{}, f.createErr
	}
	if f.repeats != "" {
		return f.records[f.repeats], nil
	}
	video := aVideo(order.ID, order.Caller, store.VideoQueued)
	f.records[video.ID] = video
	return video, nil
}

func (f *fakeVideos) Find(_ context.Context, id string) (store.VideoRecord, bool, error) {
	video, found := f.records[id]
	return video, found, f.findErr
}

func (f *fakeVideos) Refusal(context.Context, store.VideoRecord) (string, bool) {
	return f.refusal, f.refusal != ""
}

func (f *fakeVideos) Content(_ context.Context, _ store.VideoRecord, byteRange string) (*http.Response, error) {
	return f.file(byteRange)
}

func (f *fakeVideos) Delete(_ context.Context, video store.VideoRecord) error {
	f.deleted = append(f.deleted, video.ID)
	return f.deleteErr
}

func aVideo(id, caller string, status store.VideoStatus) store.VideoRecord {
	return store.VideoRecord{ID: id, Caller: caller, Model: "qwen", Width: 1280, Height: 720, Seconds: 4, FPS: 24, Status: status, CreatedAt: harnessClock}
}

type hostFile struct {
	status  int
	size    int64
	content string
	headers map[string]string
}

func (f hostFile) answer(string) (*http.Response, error) {
	answer := &http.Response{StatusCode: f.status, ContentLength: f.size, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(f.content))}
	for name, value := range f.headers {
		answer.Header.Set(name, value)
	}
	return answer, nil
}

func newVideoHarness(t *testing.T, tune ...func(*config.Config)) *harness {
	t.Helper()
	live := newHarness(t, tune...)
	switched := live.request(t, http.MethodPatch, "/v1/admin/filters/qwen?allow_off_chain=true", `{"filters":{"video_generation":"allow","video_generation_max_per_host":3,"video_generation_max_tokens":86400}}`, adminHeaders())
	if switched.Code != http.StatusOK {
		t.Fatalf("switching video generation on: %d (%s)", switched.Code, switched.Body.String())
	}
	return live
}

// Test flow:
//  1. Order a video as a client with a key, then read it back by its id.
//  2. Assert the order carries the caller, the parsed request and the model's own limit per host, and both answers are the same queued video.
func TestAVideoIsOrderedAndReadBack(t *testing.T) {
	live := newVideoHarness(t)

	ordered := live.request(t, http.MethodPost, "/v1/videos", videoBody, callerHeaders(clientKey))

	want := `{"id":"video_request-1","object":"video","model":"qwen","status":"queued","progress":0,"created_at":1700000000,"size":"1280x720","seconds":"4","fps":24,"error":null}` + "\n"
	if ordered.Code != http.StatusOK || ordered.Body.String() != want {
		t.Fatalf("POST = %d %s, want 200 %s", ordered.Code, ordered.Body.String(), want)
	}
	if got := ordered.Header().Get(RequestIDHeader); got != "video_request-1" {
		t.Errorf("%s = %q, want the video's id", RequestIDHeader, got)
	}
	if len(live.videos.orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(live.videos.orders))
	}
	order := live.videos.orders[0]
	if order.MaxPerHost != 3 || order.Caller != idOfAPIKey(clientKey) || order.Request.Prompt != "a cat" || order.Request.Tokens() != 86_400 {
		t.Errorf("order = %+v, want the caller's own request under the model's limit of 3", order)
	}
	if got := live.request(t, http.MethodGet, "/v1/videos/video_request-1", "", callerHeaders(clientKey)); got.Code != http.StatusOK || got.Body.String() != want {
		t.Errorf("GET = %d %s, want 200 %s", got.Code, got.Body.String(), want)
	}
	if got := live.inference.runs.Load() + live.limiter.acquires.Load(); got != 0 {
		t.Errorf("races and limiter slots = %d, want none: a video goes past the chat path", got)
	}
}

// Test flow:
//  1. Have the service answer an order with the caller's video in progress.
//  2. Assert the client gets that video with status 200, and both the object and the request id header name it.
func TestARepeatedOrderIsAnsweredWithTheVideoInProgress(t *testing.T) {
	live := newVideoHarness(t)
	live.videos.records["video_first"] = aVideo("video_first", idOfAPIKey(clientKey), store.VideoInProgress)
	live.videos.repeats = "video_first"

	got := live.request(t, http.MethodPost, "/v1/videos", videoBody, callerHeaders(clientKey))

	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"id":"video_first","object":"video","model":"qwen","status":"in_progress"`) {
		t.Errorf("POST = %d %s, want 200 with video_first in progress", got.Code, got.Body.String())
	}
	if id := got.Header().Get(RequestIDHeader); id != "video_first" {
		t.Errorf("%s = %q, want the id of the answered video", RequestIDHeader, id)
	}
}

// Test flow:
//  1. Order a video with a client's key, with the admin key, without a key and with a key nobody has.
//  2. Assert only the last two orders are anonymous.
func TestOnlyAnOrderWithoutAKnownKeyIsAnonymous(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		headers   map[string]string
		anonymous bool
	}{
		{"a client's key", callerHeaders(clientKey), false},
		{"the admin key", adminHeaders(), false},
		{"no key", nil, true},
		{"an unknown key", callerHeaders("nobody's"), true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			live := newVideoHarness(t)
			got := live.request(t, http.MethodPost, "/v1/videos", videoBody, testCase.headers)
			if len(live.videos.orders) != 1 || live.videos.orders[0].Anonymous != testCase.anonymous {
				t.Errorf("POST = %d, orders = %+v; want one with Anonymous = %t", got.Code, live.videos.orders, testCase.anonymous)
			}
		})
	}
}

// Test flow:
//  1. Order a video that must be refused before it costs a nonce: by the body, the model, the caller, the price, the switch, or the chain.
//  2. Assert the status, a message that names the reason, and no order; a caller without access learns none of the model's limits.
//  3. Assert an order without a valid model name gets a short answer and one refusal line that names no model.
func TestAVideoIsRefusedBeforeItCostsANonce(t *testing.T) {
	body := func(changes string) string { return `{"model":"qwen","prompt":"a cat"` + changes + `}` }
	for _, testCase := range []struct {
		name    string
		body    string
		headers map[string]string
		tune    func(*config.Config)
		limits  string
		off     bool
		noModel bool
		want    int
		says    string
	}{
		{name: "an unknown field", body: body(`,"lora":"/etc/passwd"`), want: http.StatusBadRequest, says: "lora"},
		{name: "no prompt", body: `{"model":"qwen"}`, want: http.StatusBadRequest, says: "prompt is required"},
		{name: "no model", body: `{"prompt":"a cat"}`, noModel: true, want: http.StatusBadRequest, says: "model is required"},
		{name: "a model name too long", body: `{"model":"` + strings.Repeat("m", 300) + `","prompt":"a cat"}`, noModel: true, want: http.StatusBadRequest, says: "at most 256"},
		{name: "a model name with a line break", body: `{"model":"qwen\nother","prompt":"a cat"}`, noModel: true, want: http.StatusBadRequest, says: "at most 256"},
		{name: "a model nobody serves", body: `{"model":"other","prompt":"a cat"}`, headers: adminHeaders(), want: http.StatusBadRequest, says: "unsupported model"},
		{name: "a model closed to the caller", body: body(""), tune: func(next *config.Config) {
			grantAccess(next, map[string]string{"qwen": config.ModelAccessAPIKey, "other": config.ModelAccessOpen})
		}, limits: `"video_generation_max_seconds":3`, want: http.StatusUnauthorized, says: "API key"},
		{name: "a dearer video than the model makes", body: body(`,"seconds":5`), want: http.StatusBadRequest, says: "108000 tokens"},
		{name: "a model that makes no videos", body: body(""), off: true, want: http.StatusBadRequest, says: "does not generate videos"},
		{name: "a body past the limit", body: body(`,"negative_prompt":"` + strings.Repeat("x", videoIngestLimit) + `"`), want: http.StatusRequestEntityTooLarge, says: ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			tune := testCase.tune
			if tune == nil {
				tune = func(*config.Config) {}
			}
			lines := logcapture.Install(t)
			live := newVideoHarness(t, tune)
			if testCase.off {
				live = newHarness(t)
			}
			if testCase.limits != "" {
				limited := live.request(t, http.MethodPatch, "/v1/admin/filters/qwen?allow_off_chain=true", `{"filters":{`+testCase.limits+`}}`, adminHeaders())
				if limited.Code != http.StatusOK {
					t.Fatalf("setting the limits: %d (%s)", limited.Code, limited.Body.String())
				}
			}
			got := live.request(t, http.MethodPost, "/v1/videos", testCase.body, testCase.headers)
			if got.Code != testCase.want || !strings.Contains(got.Body.String(), testCase.says) {
				t.Errorf("POST = %d %s, want %d naming %q", got.Code, got.Body.String(), testCase.want, testCase.says)
			}
			if testCase.noModel {
				refused := refusalLines(t, live, lines, refusedLineMessage)
				if len(refused) != 1 || logcapture.Field(refused[0], logkey.Model) != nil || got.Body.Len() >= 1<<10 {
					t.Errorf("refusal lines = %+v, answer of %d bytes; want one line without a model and under 1 KiB", refused, got.Body.Len())
				}
			}
			if len(live.videos.orders) != 0 {
				t.Errorf("orders = %+v, want none", live.videos.orders)
			}
		})
	}
	t.Run("a chain snapshot too old", func(t *testing.T) {
		live := newVideoHarness(t)
		live.snapshots.snapshot.LastHealthyAt = harnessClock.Add(-24 * time.Hour)
		if got := live.request(t, http.MethodPost, "/v1/videos", videoBody, nil); got.Code != http.StatusServiceUnavailable || len(live.videos.orders) != 0 {
			t.Errorf("POST = %d with %d orders, want 503 and none", got.Code, len(live.videos.orders))
		}
	})
}

// Test flow:
//  1. Have the service refuse an order: every host full, and a gateway shutting down.
//  2. Assert both answer 503, full hosts name a wait, and the log names them as the reason.
func TestAVideoNoHostCanTakeIsAskedForLater(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		err   error
		retry string
	}{
		{"every host full", videos.ErrHostsFull, "30"},
		{"shutting down", videos.ErrStopped, ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			live := newVideoHarness(t)
			live.videos.createErr = testCase.err
			got := live.request(t, http.MethodPost, "/v1/videos", videoBody, nil)
			if got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") != testCase.retry {
				t.Errorf("POST = %d, Retry-After %q; want 503 and %q", got.Code, got.Header().Get("Retry-After"), testCase.retry)
			}
		})
	}
	if got := refusalReason(videos.ErrHostsFull); got != refusalVideoHostsFull {
		t.Errorf("the log names full hosts %s = %q, want %q", logkey.Reason, got, refusalVideoHostsFull)
	}
}

// Test flow:
//  1. Keep a finished video of one client, and ask for its status, its file and its removal as its owner, the admin, a caller without a key, and for an id nobody has.
//  2. Assert the owner and the admin reach it, and everyone else reads the same 404 as for the unknown id.
func TestAVideoIsItsCallersAlone(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		id      string
		headers map[string]string
		want    int
	}{
		{"its owner", "video_1", callerHeaders(clientKey), http.StatusOK},
		{"the admin", "video_1", adminHeaders(), http.StatusOK},
		{"no key", "video_1", nil, http.StatusNotFound},
		{"an unknown id", "video_2", callerHeaders(clientKey), http.StatusNotFound},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			live := newHarness(t)
			live.videos.records["video_1"] = aVideo("video_1", idOfAPIKey(clientKey), store.VideoCompleted)
			live.videos.file = hostFile{status: http.StatusOK, size: 3, content: "mp4"}.answer
			for _, call := range []struct{ method, suffix string }{{http.MethodGet, ""}, {http.MethodGet, "/content"}, {http.MethodDelete, ""}} {
				got := live.request(t, call.method, "/v1/videos/"+testCase.id+call.suffix, "", testCase.headers)
				if got.Code != testCase.want {
					t.Errorf("%s %s = %d (%s), want %d", call.method, call.suffix, got.Code, got.Body.String(), testCase.want)
				}
				if got.Code == http.StatusNotFound && got.Body.String() != `{"error":{"message":"no such video"}}`+"\n" {
					t.Errorf("%s %s = %s, want nothing that tells the ids apart", call.method, call.suffix, got.Body.String())
				}
			}
			if wasDeleted := len(live.videos.deleted) == 1; wasDeleted != (testCase.want == http.StatusOK) {
				t.Errorf("deleted = %v", live.videos.deleted)
			}
		})
	}
}

// Test flow:
//  1. Have a host answer for the file: whole, in part, asked with HEAD, out of range, without a length, and larger than any video; each time it calls the file a web page.
//  2. Assert the client gets the bytes only as a video, the range it asked for, and no body under HEAD, and that an answer that cannot be a video is a 502.
func TestAVideosFileIsPassedOnAsAVideoOnly(t *testing.T) {
	page := map[string]string{"Content-Type": "text/html", "Set-Cookie": "stolen=1", "Content-Range": "bytes 0-2/9"}
	for _, testCase := range []struct {
		name   string
		method string
		file   hostFile
		want   int
		body   string
	}{
		{"whole", http.MethodGet, hostFile{http.StatusOK, 3, "mp4", page}, http.StatusOK, "mp4"},
		{"a part", http.MethodGet, hostFile{http.StatusPartialContent, 3, "mp4", page}, http.StatusPartialContent, "mp4"},
		{"head", http.MethodHead, hostFile{http.StatusOK, 3, "mp4", page}, http.StatusOK, ""},
		{"no such range", http.MethodGet, hostFile{http.StatusRequestedRangeNotSatisfiable, 3, "<p>", page}, http.StatusRequestedRangeNotSatisfiable, `{"error":{"message":"the video has no such range of bytes"}}` + "\n"},
		{"no length", http.MethodGet, hostFile{http.StatusOK, -1, "mp4", page}, http.StatusBadGateway, `{"error":{"message":"the host's answer is not a video file"}}` + "\n"},
		{"too large", http.MethodGet, hostFile{http.StatusOK, maxVideoBytes + 1, "mp4", page}, http.StatusBadGateway, `{"error":{"message":"the host's answer is not a video file"}}` + "\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			live := newHarness(t)
			live.videos.records["video_1"] = aVideo("video_1", callerAnonymous, store.VideoCompleted)
			var askedRange string
			live.videos.file = func(byteRange string) (*http.Response, error) {
				askedRange = byteRange
				return testCase.file.answer(byteRange)
			}
			got := live.request(t, testCase.method, "/v1/videos/video_1/content", "", map[string]string{"Range": "bytes=0-2"})
			if got.Code != testCase.want || got.Body.String() != testCase.body || askedRange != "bytes=0-2" {
				t.Errorf("content = %d %q after asking for %q, want %d %q", got.Code, got.Body.String(), askedRange, testCase.want, testCase.body)
			}
			if got.Header().Get("Set-Cookie") != "" || strings.Contains(got.Header().Get("Content-Type"), "html") {
				t.Errorf("headers = %v, want none of the host's own", got.Header())
			}
			if testCase.want < http.StatusBadRequest {
				want := map[string]string{"Content-Type": "video/mp4", "X-Content-Type-Options": "nosniff", "Content-Length": "3", "Content-Range": "bytes 0-2/9"}
				read := map[string]string{}
				for name := range want {
					read[name] = got.Header().Get(name)
				}
				if !maps.Equal(read, want) {
					t.Errorf("headers = %v, want %v", read, want)
				}
			}
		})
	}
}

// Test flow:
//  1. Ask for the file of a video still being made, of one its host has removed, and of one whose host is unreachable; delete a failed one and one still being made; read with the store broken.
//  2. Assert 409, 404, 502, 200, 409 and 500.
func TestAVideosTroubleHasItsOwnStatus(t *testing.T) {
	live := newHarness(t)
	live.videos.records["running"] = aVideo("running", callerAnonymous, store.VideoInProgress)
	live.videos.records["made"] = aVideo("made", callerAnonymous, store.VideoCompleted)
	ask := func(method, target string) int { return live.request(t, method, target, "", nil).Code }

	if got := ask(http.MethodGet, "/v1/videos/running/content"); got != http.StatusConflict {
		t.Errorf("the file of a running video = %d, want 409", got)
	}
	live.videos.file = func(string) (*http.Response, error) { return nil, videos.ErrNotOnHost }
	if got := ask(http.MethodGet, "/v1/videos/made/content"); got != http.StatusNotFound {
		t.Errorf("a file the host removed = %d, want 404", got)
	}
	live.videos.file = func(string) (*http.Response, error) { return nil, videos.ErrHostUnreachable }
	if got := ask(http.MethodGet, "/v1/videos/made/content"); got != http.StatusBadGateway {
		t.Errorf("a host out of reach = %d, want 502", got)
	}
	live.videos.records["failed"] = aVideo("failed", callerAnonymous, store.VideoFailed)
	if got := ask(http.MethodDelete, "/v1/videos/failed"); got != http.StatusOK {
		t.Errorf("deleting a failed video = %d, want 200", got)
	}
	live.videos.deleteErr = videos.ErrStillRunning
	if got := ask(http.MethodDelete, "/v1/videos/running"); got != http.StatusConflict {
		t.Errorf("deleting a running video = %d, want 409", got)
	}
	live.videos.findErr = videos.ErrRecordsUnusable
	if got := ask(http.MethodGet, "/v1/videos/made"); got != http.StatusInternalServerError {
		t.Errorf("a broken store = %d, want 500", got)
	}
}

// Test flow:
//  1. Read a failed video for every reason one is stored under, and one the host refused in its own words, control characters included.
//  2. Assert each reason has a message of its own, and the host's words follow it cleaned.
func TestAFailedVideoSaysWhy(t *testing.T) {
	live := newHarness(t)
	read := func(failure store.VideoFailure) string {
		video := aVideo("video_1", callerAnonymous, store.VideoFailed)
		video.Failure = failure
		live.videos.records["video_1"] = video
		return live.request(t, http.MethodGet, "/v1/videos/video_1", "", nil).Body.String()
	}
	for failure, message := range videoFailureMessages {
		if got := read(failure); !strings.Contains(got, `"error":{"message":"`+message+`","code":"`+string(failure)+`"}`) {
			t.Errorf("a video failed for %s = %s, want %q", failure, got, message)
		}
	}
	live.videos.refusal = "fps must be\x1b[31m 24"
	if got := read(store.VideoFailureRequestRefused); !strings.Contains(got, `"message":"the host refused the request: fps must be [31m 24"`) {
		t.Errorf("a refused video = %s, want the host's own words, cleaned", got)
	}
}

// Test flow:
//  1. Give a model a length and ratios of its own, then order a video that is too long and one of another shape.
//  2. Assert each is a 400 that names the field, the model and what is allowed, and no video is created.
func TestAVideoOutsideItsModelsLimitsIsRefusedBeforeAnOrder(t *testing.T) {
	live := newVideoHarness(t)
	limited := live.request(t, http.MethodPatch, "/v1/admin/filters/qwen?allow_off_chain=true", `{"filters":{"video_generation_min_seconds":4,"video_generation_max_seconds":15,"video_generation_aspect_ratios":["16:9","9:16"]}}`, adminHeaders())
	if limited.Code != http.StatusOK {
		t.Fatalf("setting the limits: %d (%s)", limited.Code, limited.Body.String())
	}
	for _, testCase := range []struct{ fields, refusal string }{
		{`"seconds":20`, "seconds must be between 4 and 15, got 20"},
		{`"size":"720x720"`, "size 720x720 must have one of the aspect ratios 16:9, 9:16"},
	} {
		refused := live.request(t, http.MethodPost, "/v1/videos", `{"model":"qwen","prompt":"a cat",`+testCase.fields+`}`, callerHeaders(clientKey))
		want := `model \"qwen\" does not make this video: ` + testCase.refusal
		if refused.Code != http.StatusBadRequest || !strings.Contains(refused.Body.String(), want) {
			t.Errorf("%s: %d %s, want 400 with %s", testCase.fields, refused.Code, refused.Body.String(), want)
		}
	}
	if len(live.videos.orders) != 0 {
		t.Errorf("orders = %d, want none", len(live.videos.orders))
	}
}

// Test flow:
//  1. Set a model's limits so that the general default size, length and frame rate are each outside, and order a video that leaves all three out.
//  2. Assert the refusal is for the default value, as for a given one.
func TestALeftOutFieldIsCheckedWithItsDefault(t *testing.T) {
	for _, testCase := range []struct{ limit, refusal string }{
		{`"video_generation_max_width":640`, "width must be between 16 and 640, got 1280"},
		{`"video_generation_min_seconds":5`, "seconds must be between 5 and 120, got 4"},
		{`"video_generation_min_fps":25`, "fps must be between 25 and 120, got 24"},
	} {
		live := newVideoHarness(t)
		limited := live.request(t, http.MethodPatch, "/v1/admin/filters/qwen?allow_off_chain=true", `{"filters":{`+testCase.limit+`}}`, adminHeaders())
		if limited.Code != http.StatusOK {
			t.Fatalf("setting %s: %d (%s)", testCase.limit, limited.Code, limited.Body.String())
		}
		refused := live.request(t, http.MethodPost, "/v1/videos", videoBody, callerHeaders(clientKey))
		if refused.Code != http.StatusBadRequest || !strings.Contains(refused.Body.String(), testCase.refusal) {
			t.Errorf("%s: %d %s, want 400 with %q", testCase.limit, refused.Code, refused.Body.String(), testCase.refusal)
		}
	}
}

// Test flow:
//  1. Order a very narrow video from a model with no limits of its own.
//  2. Assert it is ordered: the general bounds and the token limit are all that hold it.
func TestAModelWithoutLimitsTakesAnyShape(t *testing.T) {
	live := newVideoHarness(t)

	ordered := live.request(t, http.MethodPost, "/v1/videos", `{"model":"qwen","prompt":"a cat","size":"4096x16"}`, callerHeaders(clientKey))

	if ordered.Code != http.StatusOK || len(live.videos.orders) != 1 {
		t.Errorf("POST = %d %s with %d orders, want one order", ordered.Code, ordered.Body.String(), len(live.videos.orders))
	}
}

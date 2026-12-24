package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/modalities"
	"devshard/user"
)

const (
	mediaChatModel     = "qwen"
	mediaContextLength = 20_000
	wantImageTokens    = 66
	wantAudioTokens    = 8192
)

func imageChatBody(t *testing.T, appendedBytes int) string {
	t.Helper()
	var file bytes.Buffer
	if err := png.Encode(&file, image.NewGray(image.Rect(0, 0, 224, 224))); err != nil {
		t.Fatalf("png.Encode(): %v", err)
	}
	file.WriteString(strings.Repeat("x", appendedBytes))
	payload := base64.StdEncoding.EncodeToString(file.Bytes())
	return `{"model":"` + mediaChatModel + `","max_tokens":100,"messages":[{"role":"user","content":[{"type":"text","text":"what is it"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + payload + `"}}]}]}`
}

func audioChatBody(samples string) string {
	const openWAV = "RIFF\xff\xff\xff\xffWAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\xff\xff\xff\xff"
	return `{"model":"` + mediaChatModel + `","max_tokens":100,"messages":[{"role":"user","content":[{"type":"text","text":"what is it"},` +
		`{"type":"input_audio","input_audio":{"data":"` + base64.StdEncoding.EncodeToString([]byte(openWAV+samples)) + `","format":"wav"}}]}]}`
}

// Test flow:
//  1. Send a megabyte of audio to a model that takes none, and assert the 400 names the part and no host is asked.
//  2. Turn audio on under a 20 000-token context, leave the media budget room for one such body, and send it again.
//  3. Assert the race counts it as media: the clip and its flat estimate, marked media_estimate, no matter how long its base64 is, and the budget holds the body until the race ends.
func TestAudioIsCarriedAsMedia(t *testing.T) {
	live := newHarness(t, pinContextLength(mediaContextLength))
	body := audioChatBody(strings.Repeat("s", 1<<20))
	budget := NewBufferBudget(int64(len(body)) * 3 / 2)
	live.server.mediaBodies = budget
	send := func() *httptest.ResponseRecorder {
		return live.request(t, http.MethodPost, "/v1/chat/completions", body, nil)
	}
	if off := send(); off.Code != http.StatusBadRequest || !strings.Contains(off.Body.String(), `has unsupported value \"input_audio\"`) || live.inference.raced.Load() != nil {
		t.Fatalf("audio off: status = %d, body %s; want a 400 that names the part, and no race", off.Code, off.Body.String())
	}
	patchFilters(t, live, mediaChatModel, `{"filters":{"audio":"allow"}}`)
	live.inference.finishes = make(chan func(), 1)

	if on := send(); on.Code != http.StatusOK {
		t.Fatalf("audio on: status = %d, body %s", on.Code, on.Body.String())
	}

	raced := live.inference.raced.Load()
	if raced.Media.AudioClips != 1 || raced.InputTokensSource != filters.InputTokensMediaEstimate || raced.InputTokens < wantAudioTokens || raced.InputTokens > wantAudioTokens+100 {
		t.Errorf("race got %+v and %d tokens from %q, want one clip at its flat estimate and a little text", raced.Media, raced.InputTokens, raced.InputTokensSource)
	}
	if held := budget.Held(); held < 1<<20 {
		t.Errorf("the media budget holds %d bytes while the race runs, want the whole body", held)
	}
	(<-live.inference.finishes)()
	if held := budget.Held(); held != 0 {
		t.Errorf("the media budget holds %d bytes after the race, want 0", held)
	}
}

// Test flow:
//  1. Send a file to a model that takes none, and assert the 400 names the part and no host is asked.
//  2. Turn files on under a 20 000-token context the tokenizer counts, and send a file and a paste of the same text, both within the context, past it, and past what a host's request holds.
//  3. Assert both get the same status and the same error, and the same raced body, counts and source, with no media in either.
func TestAFileMeetsEveryLimitItsPastedTextMeets(t *testing.T) {
	forFiles, forPastes := newHarness(t, pinContextLength(mediaContextLength), enableStatsTokenizer), newHarness(t, pinContextLength(mediaContextLength), enableStatsTokenizer)
	ask := func(live *harness, part string) *httptest.ResponseRecorder {
		live.inference.raced.Store(nil)
		return live.request(t, http.MethodPost, "/v1/chat/completions", `{"model":"`+mediaChatModel+`","max_tokens":100,"messages":[{"role":"user","content":[`+part+`]}]}`, nil)
	}
	fileOf := func(text string) string {
		return `{"type":"file","file":{"filename":"a.txt","file_data":"data:text/plain;base64,` + base64.StdEncoding.EncodeToString([]byte(text)) + `"}}`
	}
	if off := ask(forFiles, fileOf("hello")); off.Code != http.StatusBadRequest || !strings.Contains(off.Body.String(), `has unsupported value \"file\"`) || forFiles.inference.raced.Load() != nil {
		t.Fatalf("files off: status = %d, body %s; want a 400 that names the part, and no race", off.Code, off.Body.String())
	}
	patchFilters(t, forFiles, mediaChatModel, `{"filters":{"files":"allow"}}`)

	for name, testCase := range map[string]struct {
		text   string
		tokens uint64
		status int
	}{
		"within the context":  {strings.Repeat("a line of text ", 1000), 4_000, http.StatusOK},
		"past the context":    {strings.Repeat("a line of text ", 10_000), 40_000, http.StatusBadRequest},
		"past a host's limit": {strings.Repeat("\"", 4_800_000), 4_000, http.StatusRequestEntityTooLarge},
	} {
		for _, live := range []*harness{forFiles, forPastes} {
			live.server.promptTokens = &fakePromptTokens{tokens: testCase.tokens, known: true}
		}
		file := ask(forFiles, fileOf(testCase.text))
		racedFile := forFiles.inference.raced.Load()
		paste := ask(forPastes, `{"type":"text","text":"File \"a.txt\":\n`+strings.ReplaceAll(testCase.text, `"`, `\"`)+`"}`)
		racedPaste := forPastes.inference.raced.Load()

		if file.Code != testCase.status || paste.Code != testCase.status || (racedFile != nil) != (testCase.status == http.StatusOK) {
			t.Fatalf("%s: file = %d (%s), paste = %d; want %d", name, file.Code, file.Body.String(), paste.Code, testCase.status)
		}
		if testCase.status != http.StatusOK {
			if gotError, wantError := errorMessageOf(t, file), errorMessageOf(t, paste); gotError != wantError {
				t.Errorf("%s: file error %q, paste error %q", name, gotError, wantError)
			}
			continue
		}
		got, want := racedFile.Params.(user.InferenceParams), racedPaste.Params.(user.InferenceParams)
		if !bytes.Equal(got.Prompt, want.Prompt) || !bytes.Equal(got.PromptHash, want.PromptHash) || got.InputLength != want.InputLength {
			t.Errorf("%s: a file races %d bytes at length %d, its paste %d at %d", name, len(got.Prompt), got.InputLength, len(want.Prompt), want.InputLength)
		}
		if racedFile.InputTokens != racedPaste.InputTokens || racedFile.InputTokensSource != racedPaste.InputTokensSource || !racedFile.Media.IsEmpty() {
			t.Errorf("%s: a file counts %d tokens from %q with media %+v, its paste %d from %q", name, racedFile.InputTokens, racedFile.InputTokensSource, racedFile.Media, racedPaste.InputTokens, racedPaste.InputTokensSource)
		}
	}
}

func errorMessageOf(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var refusal struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil || refusal.Error.Message == "" {
		t.Fatalf("refusal %s holds no message: %v", recorder.Body.String(), err)
	}
	return refusal.Error.Message
}

// Test flow:
//  1. Send an image to a model, then PATCH images on, send it again, PATCH images off and send it a third time.
//  2. Assert only the second reaches the hosts, with the image in the body, and no restart is needed.
func TestImagesAreSwitchedThroughTheAPI(t *testing.T) {
	live := newHarness(t)
	send := func() int {
		return live.request(t, http.MethodPost, "/v1/chat/completions", imageChatBody(t, 0), nil).Code
	}

	if got := send(); got != http.StatusBadRequest {
		t.Errorf("before: status = %d, want 400", got)
	}
	patchFilters(t, live, mediaChatModel, `{"filters":{"images":"allow"}}`)
	if got := send(); got != http.StatusOK {
		t.Fatalf("images on: status = %d, want 200", got)
	}
	if prompt := string(live.inference.raced.Load().Params.(user.InferenceParams).Prompt); !strings.Contains(prompt, `"image_url"`) {
		t.Errorf("raced body lost the image: %s", prompt)
	}
	patchFilters(t, live, mediaChatModel, `{"filters":{"images":"reject"}}`)
	if got := send(); got != http.StatusBadRequest {
		t.Errorf("images off: status = %d, want 400", got)
	}
}

// Test flow:
//  1. Pin a 20 000-token context, turn images on, and send an image whose base64 alone reads as far more tokens than that: without a tokenizer, and with the stats tokenizer counting nine tokens of text.
//  2. Assert both are served, and the limiter and the race get the text's count plus the image's estimate, marked media_estimate.
//  3. Assert the race still knows the whole body's bytes, which price the reserve and set the receipt deadline, and the image itself, which the ledger counts.
func TestALargeImageIsNotMeasuredAsText(t *testing.T) {
	const tokenizedText = 9
	for name, count := range map[string]*fakePromptTokens{"no tokenizer": {}, "tokenizer": {tokens: tokenizedText, known: true}} {
		t.Run(name, func(t *testing.T) {
			live := newHarness(t, pinContextLength(mediaContextLength), enableStatsTokenizer)
			live.server.promptTokens = count
			patchFilters(t, live, mediaChatModel, `{"filters":{"images":"allow"}}`)

			recorder := live.request(t, http.MethodPost, "/v1/chat/completions", imageChatBody(t, 1<<20), nil)

			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
			}
			raced := live.inference.raced.Load()
			if raced.InputTokensSource != filters.InputTokensMediaEstimate || live.limiter.acquired.Load() != int64(raced.InputTokens) {
				t.Errorf("race got %d tokens from %q, limiter %d", raced.InputTokens, raced.InputTokensSource, live.limiter.acquired.Load())
			}
			if count.known && raced.InputTokens != wantImageTokens+tokenizedText {
				t.Errorf("InputTokens = %d, want the image estimate and %d tokens of text", raced.InputTokens, tokenizedText)
			}
			for field, tokens := range map[string]uint64{"InputTokens": raced.InputTokens, "InputTokensFromBytes": raced.InputTokensFromBytes} {
				if tokens <= wantImageTokens || tokens > wantImageTokens+100 {
					t.Errorf("%s = %d, want the image estimate and a little text", field, tokens)
				}
			}
			if raced.Media.Images != 1 || raced.Media.Pixels == 0 || raced.Media.ImageTokens != wantImageTokens {
				t.Errorf("Media = %+v, want the one image with its pixels and estimate", raced.Media)
			}
			if raced.InputBytes < 1<<20 {
				t.Errorf("InputBytes = %d, want the whole body", raced.InputBytes)
			}
		})
	}
}

func manyImagesChatBody(t *testing.T, count, side, maxTokens int) string {
	t.Helper()
	var file bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.NoCompression}
	if err := encoder.Encode(&file, image.NewGray(image.Rect(0, 0, side, side))); err != nil {
		t.Fatalf("png.Encode(): %v", err)
	}
	part := `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(file.Bytes()) + `"}}`
	return fmt.Sprintf(`{"model":"%s","max_tokens":%d,"messages":[{"role":"user","content":[%s]}]}`,
		mediaChatModel, maxTokens, strings.TrimSuffix(strings.Repeat(part+",", count), ","))
}

// Test flow:
//  1. Pin a 4 000-token context, which leaves room for 2 images of at most 1 280 000 pixels, and turn images on.
//  2. Send requests exactly at each limit and one step past it: the count, the size of one image, and the images' tokens beside max_tokens, for large images and for ones under the estimate's floor.
//  3. Assert the first are served and the others are refused before the race, with the limit in the message.
func TestImagesAreHeldToTheContextWindow(t *testing.T) {
	const contextLength = 4_000
	for name, testCase := range map[string]struct {
		count, side, maxTokens int
		want                   string
	}{
		"as many as fit":            {count: 2, side: 28, maxTokens: 100},
		"one too many":              {count: 3, side: 28, maxTokens: 100, want: "at most 2 in its context of 4000 tokens"},
		"as large as fits":          {count: 1, side: 1131, maxTokens: 100},
		"too large":                 {count: 1, side: 1132, maxTokens: 100, want: "at most 1280000 in one image"},
		"beside the output":         {count: 2, side: 1120, maxTokens: 800},
		"no room beside the output": {count: 2, side: 1120, maxTokens: 801, want: "maximum context length is 4000 tokens"},
		"small beside the output":   {count: 2, side: 28, maxTokens: 3_998},
		"small without room":        {count: 2, side: 28, maxTokens: 3_999, want: "maximum context length is 4000 tokens"},
	} {
		t.Run(name, func(t *testing.T) {
			live := newHarness(t, pinContextLength(contextLength))
			patchFilters(t, live, mediaChatModel, `{"filters":{"images":"allow"}}`)

			recorder := live.request(t, http.MethodPost, "/v1/chat/completions", manyImagesChatBody(t, testCase.count, testCase.side, testCase.maxTokens), nil)

			if testCase.want == "" {
				if recorder.Code != http.StatusOK {
					t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
				}
				return
			}
			if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), testCase.want) || live.inference.raced.Load() != nil {
				t.Fatalf("status = %d, body %s, want a 400 naming %q before the race", recorder.Code, recorder.Body.String(), testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Pin a 4 000-token context, turn images on and send two small images beside a text whose tokenizer count leaves room for the images' area tokens, the template allowance and max_tokens to the token.
//  2. Send the same with one text token more.
//  3. Assert the first is served, so the floor and the markers of the estimate refuse nothing, and the second is refused.
func TestSmallImagesBesideATokenizedTextAreHeldToTheirAreaAlone(t *testing.T) {
	const (
		contextLength = 4_000
		maxTokens     = 100
		areaTokens    = 2
		fits          = contextLength - maxTokens - areaTokens - chatTemplateMinimumTokens
	)
	for name, step := range map[string]struct {
		textTokens uint64
		status     int
	}{
		"exact fit":      {fits, http.StatusOK},
		"one token over": {fits + 1, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			live := newHarness(t, pinContextLength(contextLength))
			live.server.promptTokens = &fakePromptTokens{tokens: step.textTokens, known: true}
			patchFilters(t, live, mediaChatModel, `{"filters":{"images":"allow"}}`)

			recorder := live.request(t, http.MethodPost, "/v1/chat/completions", manyImagesChatBody(t, 2, 28, maxTokens), nil)

			if recorder.Code != step.status {
				t.Fatalf("status = %d (%s), want %d", recorder.Code, recorder.Body.String(), step.status)
			}
		})
	}
}

// Test flow:
//  1. List the models, PATCH images and videos on for the chat model, and list them again.
//  2. Assert the model's modalities name text alone before, and text, image and video after.
func TestTheModelListReportsMediaInput(t *testing.T) {
	live := newHarness(t)
	architecture := func() modelArchitecture {
		listed := decodeInto[modelListResponse](t, live.request(t, http.MethodGet, "/v1/models", "", nil))
		return listed.Data[0].Architecture
	}

	if got := architecture(); got.Modality != "text->text" || !slices.Equal(got.InputModalities, []string{"text"}) {
		t.Errorf("before: %+v", got)
	}
	patchFilters(t, live, mediaChatModel, `{"filters":{"images":"allow","videos":"allow","audio":"allow","files":"allow"}}`)
	if got := architecture(); got.Modality != "text+image+video+audio+file->text" || !slices.Equal(got.InputModalities, []string{"text", "image", "video", "audio", "file"}) {
		t.Errorf("after: %+v", got)
	}
}

// Test flow:
//  1. Turn images on, leave room for one and a half image bodies, and send an image whose race stays open.
//  2. Send a second image and assert it is refused with 503, a Retry-After and the budget's own text, while a text request is served.
//  3. End the first race with its prompt still held for a vote and assert the budget still counts it; give the hold back and assert nothing is counted.
//  4. Send an image again and assert it is served.
func TestTheBytesOfImagesInFlightAreBounded(t *testing.T) {
	live := newHarness(t)
	patchFilters(t, live, mediaChatModel, `{"filters":{"images":"allow"}}`)
	images := []string{imageChatBody(t, 1<<16), imageChatBody(t, 1<<16+1), imageChatBody(t, 1<<16+2)}
	budget := NewBufferBudget(int64(len(images[0])) * 3 / 2)
	live.server.mediaBodies = budget
	live.inference.finishes = make(chan func(), 3)
	send := func(body string) *httptest.ResponseRecorder {
		return live.request(t, http.MethodPost, "/v1/chat/completions", body, nil)
	}

	if first := send(images[0]); first.Code != http.StatusOK {
		t.Fatalf("first image = %d: %s", first.Code, first.Body.String())
	}
	finishFirst, holdPrompt := <-live.inference.finishes, live.inference.raced.Load().HoldPrompt
	refused := send(images[1])
	if refused.Code != http.StatusServiceUnavailable || refused.Header().Get("Retry-After") == "" || !strings.Contains(refused.Body.String(), ErrMediaBodiesFull.Error()) {
		t.Errorf("second image = %d, Retry-After %q (%s), want 503 and %q", refused.Code, refused.Header().Get("Retry-After"), refused.Body.String(), ErrMediaBodiesFull)
	}
	if text := send(chatBody); text.Code != http.StatusOK {
		t.Errorf("text beside a full media budget = %d, want 200", text.Code)
	}

	releasePrompt := holdPrompt()
	finishFirst()
	if budget.Held() == 0 {
		t.Error("the budget forgot a body a vote still holds")
	}
	releasePrompt()
	if held := budget.Held(); held != 0 {
		t.Errorf("budget holds %d bytes once the race and its vote are over, want 0", held)
	}
	if again := send(images[2]); again.Code != http.StatusOK {
		t.Errorf("image after the budget emptied = %d, want 200", again.Code)
	}
}

// Test flow:
//  1. Turn images on, fill the media budget and send an image: it is refused, so an image is charged to the budget.
//  2. Empty the budget, make the limiter refuse, send the image again and assert the budget holds nothing after the refusal.
func TestARefusedImageGivesItsBytesBack(t *testing.T) {
	live := newHarness(t)
	patchFilters(t, live, mediaChatModel, `{"filters":{"images":"allow"}}`)
	live.server.mediaBodies = NewBufferBudget(filters.MaxBodyBytes)
	send := func() int {
		return live.request(t, http.MethodPost, "/v1/chat/completions", imageChatBody(t, 0), nil).Code
	}
	if !live.server.mediaBodies.reserve(filters.MaxBodyBytes) {
		t.Fatal("an empty budget refused its own size")
	}
	if got := send(); got != http.StatusServiceUnavailable {
		t.Fatalf("with the budget taken: status = %d, want 503", got)
	}
	live.server.mediaBodies.release(filters.MaxBodyBytes)
	live.limiter.err = limits.ErrQueuedBytesFull

	if got := send(); got != http.StatusServiceUnavailable {
		t.Fatalf("with the limiter full: status = %d, want 503", got)
	}

	if held := live.server.mediaBodies.Held(); held != 0 {
		t.Errorf("budget holds %d bytes after the refusal, want 0", held)
	}
}

// Test flow:
//  1. Give the media budget room for three of the largest bodies, and let one keyless caller hold one of them.
//  2. Assert its second is a 429 that names the caller's share, while a caller with a key and the admin are still served.
//  3. Give the first body back and assert the keyless caller is served again.
func TestOneCallerHoldsAtMostHalfTheMediaBudget(t *testing.T) {
	const largestBodies = 3 * filters.MaxBodyBytes
	live := newHarness(t, func(configuration *config.Config) { configuration.Limits.MaxMediaRequestBytes = largestBodies })
	live.server.mediaBodies = NewBufferBudget(largestBodies)
	largest := filters.Result{Body: make([]byte, filters.MaxBodyBytes), Media: modalities.Usage{Images: 1}}
	keyless, keyed, admin := credentials{}, credentials{apiKey: true, apiKeyID: "broker"}, credentials{admin: true}

	first, err := live.server.holdMediaBody(largest, keyless)
	if err != nil {
		t.Fatalf("first body: error = %v, want nil", err)
	}
	if _, err := live.server.holdMediaBody(largest, keyless); !errors.Is(err, ErrCallerMediaShareFull) || statusForError(err) != http.StatusTooManyRequests {
		t.Errorf("second body of one caller: error = %v, want ErrCallerMediaShareFull as a 429", err)
	}
	for name, identity := range map[string]credentials{"a caller with a key": keyed, "the admin": admin} {
		if _, err := live.server.holdMediaBody(largest, identity); err != nil {
			t.Errorf("%s: error = %v, want nil", name, err)
		}
	}
	first.done()
	if _, err := live.server.holdMediaBody(largest, keyless); err != nil {
		t.Errorf("after the first body is gone: error = %v, want nil", err)
	}
}

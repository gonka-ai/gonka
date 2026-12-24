package filters

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"slices"
	"strings"
	"testing"

	"devshard/cmd/gateway/modalities"
)

const (
	wantImageTokens = 66
	wantVideoTokens = 8192

	webmSample = "\x1a\x45\xdf\xa3\x84webm\x18\x53\x80\x67\x16\x54\xae\x6btracks\x1f\x43\xb6\x75frames"
)

func pngSample(t testing.TB) string {
	t.Helper()
	var file bytes.Buffer
	if err := png.Encode(&file, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatalf("png.Encode(): %v", err)
	}
	return file.String()
}

func mediaDataURL(mediaType, content string) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString([]byte(content))
}

func imagePartJSON(url string) string {
	return `{"type":"image_url","image_url":{"url":"` + url + `"}}`
}

func videoPartJSON(url string) string {
	return `{"type":"video_url","video_url":{"url":"` + url + `"}}`
}

func mediaKnobs(images, videos modalities.Policy) FilterKnobs {
	return FilterKnobs{Images: &images, Videos: &videos}
}

func knobsOfEveryKind(policy modalities.Policy) FilterKnobs {
	knobs := mediaKnobs(policy, policy)
	knobs.Audio, knobs.Files = &policy, &policy
	return knobs
}

func wavSample(samples string) string {
	return "RIFF\xff\xff\xff\xffWAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\xff\xff\xff\xff" + samples
}

func audioPartJSON(file string) string {
	return audioPart(base64.StdEncoding.EncodeToString([]byte(file)))
}

func filePartJSON(name, url string) string {
	return `{"type":"file","file":{"filename":"` + name + `","file_data":"` + url + `"}}`
}

func normalizeMessagesWithKnobs(t *testing.T, knobs FilterKnobs, messages string) (Result, error) {
	t.Helper()
	profile := composeForTest(t, presetsTestQwenModel, ModelSetting{Filters: knobs})
	body := `{"model":"` + presetsTestQwenModel + `","messages":[` + messages + `]}`
	return NormalizeRequest([]byte(body), Options{Profiles: NewProfileSet(map[string]*Profile{presetsTestQwenModel: profile})})
}

func userContentJSON(parts ...string) string {
	return `{"role":"user","content":[` + strings.Join(parts, ",") + `]}`
}

// Test flow:
//  1. Send an image and a video part to a model under each combination of the two switches.
//  2. Assert each kind passes exactly when its own switch allows it, and is otherwise a 400 naming the part type.
func TestMediaPartsFollowTheirOwnSwitch(t *testing.T) {
	parts := map[string]string{
		"image_url": imagePartJSON(mediaDataURL("image/png", pngSample(t))),
		"video_url": videoPartJSON(mediaDataURL("video/webm", webmSample)),
	}
	for _, images := range []modalities.Policy{modalities.Allow, modalities.Reject} {
		for _, videos := range []modalities.Policy{modalities.Allow, modalities.Reject} {
			for partType, policy := range map[string]modalities.Policy{"image_url": images, "video_url": videos} {
				_, err := normalizeMessagesWithKnobs(t, mediaKnobs(images, videos), userContentJSON(parts[partType]))
				if policy == modalities.Allow && err != nil {
					t.Errorf("images %s, videos %s: %s error = %v, want nil", images, videos, partType, err)
				}
				if policy == modalities.Reject && (ErrorStatus(err, 0) != 400 || !strings.Contains(err.Error(), partType)) {
					t.Errorf("images %s, videos %s: %s error = %v, want a 400 naming it", images, videos, partType, err)
				}
			}
		}
	}
}

// Test flow:
//  1. Send an audio part to a model that takes audio alone, to one that takes everything else, and in the messages of the other roles.
//  2. Assert only the user's part under its own switch passes, and every other is a 400 naming the part type.
//  3. Assert an audio_url part is refused with every switch on.
func TestAudioFollowsItsOwnSwitch(t *testing.T) {
	audio, allow, reject := audioPartJSON(wavSample("samples!")), modalities.Allow, modalities.Reject
	audioAlone, allButAudio := FilterKnobs{Audio: &allow}, knobsOfEveryKind(allow)
	allButAudio.Audio = &reject
	if result, err := normalizeMessagesWithKnobs(t, audioAlone, userContentJSON(audio)); err != nil || !modalities.CarriesFile(result.Body) {
		t.Errorf("audio on: error = %v, body %s; want the clip in it", err, result.Body)
	}
	for name, testCase := range map[string]struct {
		knobs         FilterKnobs
		message, want string
	}{
		"audio off":         {allButAudio, userContentJSON(audio), `messages[0].content[0].type has unsupported value "input_audio"`},
		"system message":    {audioAlone, `{"role":"system","content":[` + audio + `]}`, `messages[0].content[0].type has unsupported value "input_audio"`},
		"assistant message": {audioAlone, `{"role":"assistant","content":[` + audio + `]}`, `messages[0].content[0].type has unsupported value "input_audio"`},
		"audio by url":      {knobsOfEveryKind(allow), userContentJSON(`{"type":"audio_url","audio_url":{"url":"data:audio/wav;base64,UklG"}}`), `messages[0].content[0].type has unsupported value "audio_url"`},
	} {
		if _, err := normalizeMessagesWithKnobs(t, testCase.knobs, testCase.message); ErrorStatus(err, 0) != 400 || err.Error() != testCase.want {
			t.Errorf("%s: error = %v, want a 400 %q", name, err, testCase.want)
		}
	}
}

// Test flow:
//  1. Send a text file to a model that takes files alone, to one that takes everything else, and in the messages of the other roles.
//  2. Assert only the user's part under its own switch passes, and every other is a 400 naming the part type.
func TestFilesFollowTheirOwnSwitch(t *testing.T) {
	const want = `messages[0].content[0].type has unsupported value "file"`
	file, allow, reject := textFilePart("hello"), modalities.Allow, modalities.Reject
	filesAlone, allButFiles := FilterKnobs{Files: &allow}, knobsOfEveryKind(allow)
	allButFiles.Files = &reject
	if _, err := normalizeMessagesWithKnobs(t, filesAlone, userContentJSON(file)); err != nil {
		t.Errorf("files on: error = %v, want nil", err)
	}
	for name, testCase := range map[string]struct {
		knobs   FilterKnobs
		message string
	}{
		"files off":         {allButFiles, userContentJSON(file)},
		"system message":    {filesAlone, `{"role":"system","content":[` + file + `]}`},
		"assistant message": {filesAlone, `{"role":"assistant","content":[` + file + `]}`},
	} {
		if _, err := normalizeMessagesWithKnobs(t, testCase.knobs, testCase.message); ErrorStatus(err, 0) != 400 || err.Error() != want {
			t.Errorf("%s: error = %v, want a 400 %q", name, err, want)
		}
	}
}

// Test flow:
//  1. Send a file beside a question, alone, and beside a picture, and each time the same request with the file's text pasted in its place.
//  2. Assert both give the same Result: body, prompt text, estimates and media, and the same prompt hash.
func TestAFileIsWorthItsPastedText(t *testing.T) {
	content := "name,\"value\"\n<b>\t\u2028\x07\x7fконец " + strings.Repeat("0123456789", 2*mediaCutFloor)
	pasted, err := json.Marshal("File \"a.csv\":\n" + content)
	if err != nil {
		t.Fatalf("json.Marshal(): %v", err)
	}
	file, paste := filePartJSON("a.csv", mediaDataURL("text/csv", content)), `{"type":"text","text":`+string(pasted)+`}`
	question, picture := `{"type":"text","text":"sum it up"}`, imagePartJSON(mediaDataURL("image/png", pngSample(t)))
	for name, beside := range map[string][]string{"alone": nil, "beside a question": {question}, "beside a picture": {question, picture}} {
		got, gotErr := normalizeMessagesWithKnobs(t, knobsOfEveryKind(modalities.Allow), userContentJSON(append(beside, file)...))
		want, wantErr := normalizeMessagesWithKnobs(t, knobsOfEveryKind(modalities.Allow), userContentJSON(append(beside, paste)...))
		if gotErr != nil || wantErr != nil {
			t.Fatalf("%s: file error = %v, paste error = %v, want none", name, gotErr, wantErr)
		}
		gotHash, _ := got.PromptHash()
		wantHash, _ := want.PromptHash()
		if !bytes.Equal(got.Body, want.Body) || !bytes.Equal(got.TextBody(), want.TextBody()) || !bytes.Equal(gotHash, wantHash) ||
			got.EstimatedInputTokens() != want.EstimatedInputTokens() || got.Media != want.Media {
			t.Errorf("%s: a file gives %d bytes, %d tokens, %+v; its paste %d, %d, %+v", name, len(got.Body), got.EstimatedInputTokens(), got.Media, len(want.Body), want.EstimatedInputTokens(), want.Media)
		}
	}
}

// Test flow:
//  1. Measure each ASCII byte and some longer characters as encoded text, and assert the size is what the body's encoder writes.
//  2. Send files whose control bytes fit the request but grow past the body limit once encoded, in one file and in two, and assert a 413.
//  3. Assert a file as many bytes long whose text needs no escapes passes.
func TestFilesCannotOutgrowTheBodyLimit(t *testing.T) {
	characters := "я😀\u2028\u2029"
	for char := range 0x80 {
		characters += string(rune(char))
	}
	for _, char := range characters {
		character := string(char)
		encoded, err := (&Document{raw: map[string]any{"a": character}}).Marshal()
		if err != nil {
			t.Fatalf("Marshal(): %v", err)
		}
		if got, want := encodedTextBytes(character), len(encoded)-len(`{"a":""}`); got != want {
			t.Errorf("encodedTextBytes(%q) = %d, want %d", character, got, want)
		}
	}
	whole, half := strings.Repeat("\x01", MaxBodyBytes/6), strings.Repeat("\x01", MaxBodyBytes/12)
	for name, testCase := range map[string]struct {
		files  []string
		status int
	}{
		"one file":     {[]string{textFilePart(whole)}, 413},
		"two together": {[]string{textFilePart(half), textFilePart(half)}, 413},
		"half of it":   {[]string{textFilePart(half)}, 0},
		"plain text":   {[]string{textFilePart(strings.Repeat("a", MaxBodyBytes/6))}, 0},
	} {
		if _, err := normalizeMessagesWithKnobs(t, knobsOfEveryKind(modalities.Allow), userContentJSON(testCase.files...)); ErrorStatus(err, 0) != testCase.status {
			t.Errorf("%s: error = %v, want status %d", name, err, testCase.status)
		}
	}
}

// Test flow:
//  1. Compose every built-in preset with no knob over it.
//  2. Assert each takes text alone: media is off until an operator turns it on.
func TestMediaIsOffInEveryPreset(t *testing.T) {
	for _, preset := range PresetNames() {
		profile := composeForTest(t, presetsTestQwenModel, ModelSetting{Preset: preset})
		if got := profile.ModalitySettings().Input(); !slices.Equal(got, []string{modalities.Text}) {
			t.Errorf("%s: Input() = %v, want text alone", preset, got)
		}
	}
}

// Test flow:
//  1. Normalize text, image, text, video in one user message, with unknown fields beside the known ones.
//  2. Assert the host receives the parts in order, rebuilt from their known fields, and the media usage counts both files, the image's pixels, the URL bytes and the tokens the model's profile estimates.
func TestMediaPartsKeepTheirOrderAndLoseUnknownFields(t *testing.T) {
	imageURL, videoURL := mediaDataURL("image/png", pngSample(t)), mediaDataURL("video/webm", webmSample)
	content := userContentJSON(
		`{"type":"text","text":"first","cache_control":{"type":"ephemeral"}}`,
		`{"type":"image_url","uuid":"shared","image_url":{"url":"`+imageURL+`","detail":"high","uuid":"shared"}}`,
		`{"type":"text","text":"second"}`,
		videoPartJSON(videoURL),
	)

	result, err := normalizeMessagesWithKnobs(t, mediaKnobs(modalities.Allow, modalities.Allow), content)
	if err != nil {
		t.Fatalf("NormalizeRequest() error = %v", err)
	}

	want := `"content":[{"text":"first","type":"text"},{"image_url":{"detail":"high","url":"` + imageURL + `"},"type":"image_url"},` +
		`{"text":"second","type":"text"},{"type":"video_url","video_url":{"url":"` + videoURL + `"}}]`
	if !strings.Contains(string(result.Body), want) {
		t.Errorf("body = %s\nwant it to contain %s", result.Body, want)
	}
	if wantUsage := (modalities.Usage{Images: 1, Videos: 1, Pixels: 1, LargestImagePixels: 1, EncodedBytes: len(imageURL) + len(videoURL), ImageTokens: wantImageTokens, ImageAreaTokens: 1, VideoTokens: wantVideoTokens}); result.Media != wantUsage {
		t.Errorf("Media = %+v, want %+v", result.Media, wantUsage)
	}
}

// Test flow:
//  1. Send an allowed image in a system, an assistant and a tool message.
//  2. Assert each is a 400: only a user turn carries media.
func TestMediaOutsideAUserTurnIsRefused(t *testing.T) {
	picture := imagePartJSON(mediaDataURL("image/png", pngSample(t)))
	messages := map[string]string{
		"system":    `{"role":"system","content":[` + picture + `]}`,
		"assistant": `{"role":"assistant","content":[` + picture + `]}`,
		"tool": `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"look"}}]},` +
			`{"role":"tool","tool_call_id":"c1","content":[` + picture + `]}`,
	}
	for role, message := range messages {
		if _, err := normalizeMessagesWithKnobs(t, mediaKnobs(modalities.Allow, modalities.Allow), message); ErrorStatus(err, 0) != 400 {
			t.Errorf("%s: error = %v, want a 400", role, err)
		}
	}
}

// Test flow:
//  1. Send an image beside an empty text part, and beside an unsupported part type.
//  2. Assert both are a 400: media in a message does not loosen the rules for its other parts.
func TestMediaDoesNotLoosenTheOtherParts(t *testing.T) {
	picture := imagePartJSON(mediaDataURL("image/png", pngSample(t)))
	for _, beside := range []string{`{"type":"text","text":" "}`, `{"type":"input_audio","input_audio":{}}`, `7`} {
		if _, err := normalizeMessagesWithKnobs(t, mediaKnobs(modalities.Allow, modalities.Allow), userContentJSON(picture, beside)); ErrorStatus(err, 0) != 400 {
			t.Errorf("%s: error = %v, want a 400", beside, err)
		}
	}
}

// Test flow:
//  1. Normalize the same text parts with media off and on.
//  2. Assert the bodies are byte-identical, with the parts joined into one string.
func TestTextPartsStayFlattenedWithMediaOn(t *testing.T) {
	content := userContentJSON(`{"type":"text","text":"a"}`, `{"type":"text","text":"b"}`)
	off, offErr := normalizeMessagesWithKnobs(t, mediaKnobs(modalities.Reject, modalities.Reject), content)
	on, onErr := normalizeMessagesWithKnobs(t, mediaKnobs(modalities.Allow, modalities.Allow), content)
	if offErr != nil || onErr != nil {
		t.Fatalf("errors = %v, %v", offErr, onErr)
	}
	if string(off.Body) != string(on.Body) || !strings.Contains(string(on.Body), `"content":"a\nb"`) {
		t.Errorf("off = %s\non  = %s", off.Body, on.Body)
	}
}

// Test flow:
//  1. Normalize the same words twice around an image: one of a few bytes, one of a megabyte.
//  2. Assert both give the words as separate prompt texts, the same text estimate give or take a token, and the image's fixed estimate.
func TestMediaIsNotCountedAsText(t *testing.T) {
	tails := []string{"", strings.Repeat("x", 1<<20)}
	estimates := make([]uint64, 0, len(tails))
	for _, tail := range tails {
		picture := imagePartJSON(mediaDataURL("image/png", pngSample(t)+tail))
		content := userContentJSON(`{"type":"text","text":"what is it"}`, picture, `{"type":"text","text":"and where"}`)
		result, err := normalizeMessagesWithKnobs(t, mediaKnobs(modalities.Allow, modalities.Reject), content)
		if err != nil {
			t.Fatalf("NormalizeRequest() error = %v", err)
		}
		parts, err := PromptText(result.Body)
		if err != nil || !slices.Equal(parts, []string{"what is it", "and where"}) {
			t.Errorf("PromptText() = %d parts, error %v; want the words alone", len(parts), err)
		}
		if got := result.EstimatedMediaTokens(); got != wantImageTokens {
			t.Errorf("EstimatedMediaTokens() = %d, want %d", got, wantImageTokens)
		}
		estimates = append(estimates, result.EstimatedTextTokens())
	}
	if estimates[0] != estimates[1] || estimates[0] > 100 {
		t.Errorf("text estimates = %v, want the same few tokens whatever the image weighs", estimates)
	}
}

// Test flow:
//  1. Let a model take two images a request, and send two in one message and a third in the next.
//  2. Assert the third is a 400 naming its place: the limit counts the whole request, over every message.
func TestMediaLimitsCountTheWholeRequest(t *testing.T) {
	knobs, maxCount := mediaKnobs(modalities.Allow, modalities.Reject), 2
	knobs.ImagesMaxCount = &maxCount
	picture := imagePartJSON(mediaDataURL("image/png", pngSample(t)))
	atLimit := userContentJSON(picture, picture)
	if _, err := normalizeMessagesWithKnobs(t, knobs, atLimit); err != nil {
		t.Errorf("two images: error = %v, want nil", err)
	}
	_, err := normalizeMessagesWithKnobs(t, knobs, atLimit+","+userContentJSON(picture))
	if ErrorStatus(err, 0) != 400 || !strings.Contains(err.Error(), "messages[1].content[0]") {
		t.Errorf("a third image: error = %v, want a 400 naming messages[1].content[0]", err)
	}
}

// Test flow:
//  1. Send a text request with each of vLLM's own media options, which change how many pixels or frames a host decodes.
//  2. Assert each is refused by name: the limits of a model's settings would mean nothing beside them.
func TestVLLMsMediaOptionsAreRefused(t *testing.T) {
	for _, option := range []string{"mm_processor_kwargs", "media_io_kwargs"} {
		body := `{"model":"m","messages":[{"role":"user","content":"a"}],"` + option + `":{"num_frames":-1}}`
		if _, err := NormalizeRequest([]byte(body), Options{RoutedModel: "m"}); err == nil || !strings.Contains(err.Error(), option) {
			t.Errorf("%s: error = %v, want a refusal that names it", option, err)
		}
	}
}

package filters

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/cmd/gateway/modalities"
)

const cuttableBytes = 6000

func paddedImageURL(t testing.TB, bytes int) string {
	return mediaDataURL("image/png", pngSample(t)+strings.Repeat("\xfb\xff\x3e\x17", bytes/4))
}

func exactImageURL(t testing.TB, length int) string {
	prefix, payload, _ := strings.Cut(paddedImageURL(t, cuttableBytes), ",")
	return prefix + "," + payload[:length-len(prefix)-1]
}

func imagePart(url string) string {
	return `{"type":"image_url","image_url":{"url":"` + url + `","detail":"low"}}`
}

func paddedAudio(bytes int) string {
	return base64.StdEncoding.EncodeToString([]byte(wavSample(strings.Repeat("\xfb\xff\x3e\x17", bytes/4))))
}

func audioPart(data string) string {
	return `{"type":"input_audio","input_audio":{"data":"` + data + `","format":"wav"}}`
}

func textFilePart(text string) string {
	return filePartJSON("notes.txt", mediaDataURL("text/plain", text))
}

func askingAbout(role, content string) string {
	return `{"model":"qwen","temperature":0.70,"max_tokens":100,"seed":12345678901234567, "messages":[{"role":"system","content":"a <b> & \u2028 \u00e9 é"},{"role":"` + role + `","content":` + content + `}]}`
}

func mediaOptions(t testing.TB, policy modalities.Policy) Options {
	profile := composeForTest(t, presetsTestQwenModel, ModelSetting{Filters: knobsOfEveryKind(policy)})
	return Options{Profiles: NewProfileSet(map[string]*Profile{"qwen": profile}), DefaultMaxTokens: 100, MaxTokensCap: 1000}
}

func sameAsTheWholeBody(t *testing.T, body string, options Options) (answeredByTheCut bool) {
	t.Helper()
	want, wantErr := normalizeWhole([]byte(body), options)
	got, gotErr := NormalizeRequest([]byte(body), options)
	require.Equal(t, wantErr, gotErr)
	require.Equal(t, string(want.Body), string(got.Body))
	if gotErr == nil {
		wantHash, err := devshard.CanonicalPromptHash(want.Body)
		require.NoError(t, err)
		gotHash, err := got.PromptHash()
		require.NoError(t, err)
		require.Equal(t, wantHash, gotHash)
		wantText, wantTextErr := PromptText(want.Body)
		gotText, gotTextErr := PromptText(got.TextBody())
		require.Equal(t, wantTextErr, gotTextErr)
		require.Equal(t, wantText, gotText)
		require.True(t, !got.Media.IsEmpty() || got.textBody == nil, "a body of text alone is held once")
		require.True(t, got.Media.IsEmpty() || modalities.CarriesFile(got.Body), "a body with a file is seen as one")
	}
	answeredByTheCut = got.promptHash != nil
	got.promptHash, got.textBody = nil, nil
	require.Equal(t, want, got)
	return answeredByTheCut
}

// Test flow:
//  1. Normalise a body of each shape twice: as the gateway does, and with today's rules over the whole body.
//  2. Assert the body, the hash, the prompt text, the error and the counted fields are equal.
//  3. Assert which shapes the cut answered, so a row that silently took the other path is seen.
func TestACutBodyNormalisesAsTheWholeOne(t *testing.T) {
	url, other := paddedImageURL(t, cuttableBytes), paddedImageURL(t, 2*cuttableBytes)
	note := strings.Repeat("a line\twith \"quotes\"\n", cuttableBytes/20)
	audio, long := paddedAudio(cuttableBytes), strings.Repeat("a", 2*mediaCutFloor)
	text := `{"type":"text","text":"what <is> it \"q\" ABCDEFGHIJKLMNOPQRSTUVWXYZ0000"}`

	for name, testCase := range map[string]struct {
		body  string
		isCut bool
	}{
		"one file":                    {askingAbout("user", "["+text+","+imagePart(url)+"]"), true},
		"several files":               {askingAbout("user", "["+imagePart(url)+","+text+","+imagePart(other)+"]"), true},
		"the same file twice":         {askingAbout("user", "["+imagePart(url)+","+imagePart(url)+"]"), true},
		"a small file beside":         {askingAbout("user", "["+imagePart(paddedImageURL(t, 0))+","+imagePart(url)+"]"), true},
		"an unknown field beside":     {askingAbout("user", `[{"type":"image_url","x":1,"image_url":{"url":"`+url+`","y":2}}]`), true},
		"an upper case type":          {askingAbout("user", "["+imagePart(strings.Replace(url, "image/png", "IMAGE/PNG", 1))+"]"), true},
		"in extra_body":               {`{"model":"qwen","extra_body":` + askingAbout("user", "["+imagePart(url)+"]") + `}`, true},
		"trailing data":               {askingAbout("user", "["+imagePart(url)+"]") + ` {"a":1}`, true},
		"a file in the trailing data": {askingAbout("user", "["+imagePart(url)+"]") + `"` + url + `"`, false},
		"just over the threshold":     {askingAbout("user", "["+imagePart(exactImageURL(t, mediaCutFloor+2))+"]"), true},
		"just under the threshold":    {askingAbout("user", "["+imagePart(exactImageURL(t, mediaCutFloor-2))+"]"), false},
		"repeated url keys":           {askingAbout("user", `[{"type":"image_url","image_url":{"url":"`+url+`","url":"`+other+`"}}]`), false},
		"repeated messages keys":      {strings.Replace(askingAbout("user", "["+imagePart(url)+"]"), `"messages"`, `"messages":[{"role":"user","content":[`+imagePart(other)+`]}],"messages"`, 1), false},
		"as an object key":            {askingAbout("user", `[{"`+url+`":1,"type":"text","text":"a"}]`), false},
		"a whole text":                {askingAbout("user", `"`+url+`"`), false},
		"a text part":                 {askingAbout("user", `[{"type":"text","text":"`+url+`"},`+imagePart(url)+"]"), false},
		"quoted inside a text":        {askingAbout("user", `"see \"`+url+`\" and \"`+url+`"`), false},
		"in a system message":         {askingAbout("system", "["+imagePart(url)+"]"), false},
		"in an assistant message":     {askingAbout("assistant", "["+imagePart(url)+"]"), false},
		"in a tool result":            {askingAbout("tool", "["+imagePart(url)+"]"), false},
		"escaped slashes":             {askingAbout("user", "["+imagePart(strings.ReplaceAll(url, "/", `\/`))+"]"), false},
		"an unsupported file":         {askingAbout("user", "["+imagePart(strings.Replace(url, "image/png", "image/tiff", 1))+"]"), false},
		"another type than the file":  {askingAbout("user", "["+imagePart(strings.Replace(url, "image/png", "video/mp4", 1))+"]"), false},
		"broken base64":               {askingAbout("user", "["+imagePart(url[:len(url)-1]+"=A")+"]"), false},
		"no file in the base64":       {askingAbout("user", "["+imagePart("data:image/png;base64,"+strings.Repeat("QUJD", cuttableBytes))+"]"), false},
		"an unknown parameter":        {strings.Replace(askingAbout("user", "["+imagePart(url)+"]"), `"seed"`, `"sead"`, 1), false},
		"cut short":                   {askingAbout("user", "["+imagePart(url)+"]")[:len(url)+200], false},
		"cut inside the file":         {askingAbout("user", "["+imagePart(url)+"]")[:len(url)], false},
		"audio":                       {askingAbout("user", "["+text+","+audioPart(audio)+"]"), true},
		"audio beside a picture":      {askingAbout("user", "["+audioPart(audio)+","+imagePart(url)+"]"), true},
		"spaces around the colon":     {askingAbout("user", "["+strings.Replace(audioPart(audio), `"data":`, "\"data\" \n:\t ", 1)+"]"), true},
		"a data URL as audio":         {askingAbout("user", "["+audioPart("data:audio/wav;base64,"+audio)+"]"), false},
		"repeated data keys":          {askingAbout("user", "["+strings.Replace(audioPart(audio), `"data"`, `"data":"`+audio+`","data"`, 1)+"]"), false},
		"a long format":               {askingAbout("user", "["+strings.Replace(audioPart(audio), `"wav"`, `"data:`+long+`"`, 1)+"]"), false},
		"broken audio":                {askingAbout("user", "["+audioPart(audio[4:])+"]"), false},
		"audio off its padding":       {askingAbout("user", "["+audioPart(audio[:len(audio)-1])+"]"), false},
		"audio in a system message":   {askingAbout("system", "["+audioPart(audio)+"]"), false},
		"data without a value":        {askingAbout("user", `[{"type":"text","text":"a","data"}]`), false},
		"data as a value":             {askingAbout("user", `[{"type":"text","text":"a","x":["data","data"]},`+audioPart(audio)+"]"), true},
		"a data key in a tool schema": {strings.Replace(askingAbout("user", "["+audioPart(audio)+"]"), `"seed"`, `"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"a":{"type":"string","default":{"data":"`+long+`"}}}}}}],"seed"`, 1), false},
		"a data key inside a text":    {askingAbout("user", `"{\"data\":\"`+long+`\"}"`), false},
		"ending in the data key":      {`{"messages":"` + long + `","data"`, false},
		"a text file":                 {askingAbout("user", "["+text+","+textFilePart(note)+"]"), true},
		"a text file by a picture":    {askingAbout("user", "["+textFilePart(note)+","+imagePart(url)+"]"), true},
		"a small file by a picture":   {askingAbout("user", "["+textFilePart("a")+","+imagePart(url)+"]"), true},
		"a file name to cut":          {askingAbout("user", "["+filePartJSON("data:"+long, mediaDataURL("text/plain", note))+"]"), false},
		"a file that is no text":      {askingAbout("user", "["+textFilePart(note+"\x00")+"]"), false},
		"a file in a system message":  {askingAbout("system", "["+textFilePart(note)+"]"), false},
		"over the size limit":         {askingAbout("user", "["+imagePart(paddedImageURL(t, MaxBodyBytes))+"]"), false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, testCase.isCut, sameAsTheWholeBody(t, testCase.body, mediaOptions(t, modalities.Allow)))
			require.False(t, sameAsTheWholeBody(t, testCase.body, mediaOptions(t, modalities.Reject)), "a model that takes no files")
		})
	}
}

// Test flow:
//  1. Take the request of every corpus case and the normalised body of every golden, each as it is and with a message that holds a picture, audio or a text file put first.
//  2. Normalise each both ways, for a model with the case's own profile that also takes files.
//  3. Assert both ways answer alike, and that the cut answered every one that holds a file and is accepted.
func TestTheCorpusNormalisesAlikeWithAndWithoutTheCut(t *testing.T) {
	names, err := filepath.Glob("testdata/corpus/*.json")
	require.NoError(t, err)
	fileMessages := []string{
		`{"role":"user","content":[` + textFilePart(strings.Repeat("a line\n", cuttableBytes)) + `]},`,
		`{"role":"user","content":[` + imagePart(paddedImageURL(t, cuttableBytes)) + `]},`,
		`{"role":"user","content":[` + audioPart(paddedAudio(cuttableBytes)) + `]},`,
	}
	messages := regexp.MustCompile(`^(\s*\{(?s:.*?)"messages":\s*\[)`)
	bodies, cut := 0, 0
	for _, name := range names {
		var testCase parityCase
		var golden parityGolden
		readJSON(t, name, &testCase)
		readJSON(t, strings.Replace(name, "corpus", "goldens", 1), &golden)
		normalised, err := base64.StdEncoding.DecodeString(golden.BodyBase64)
		require.NoError(t, err)
		profile := composeForTest(t, testCase.RoutedModel, ModelSetting{Filters: knobsOfEveryKind(modalities.Allow)})
		options := Options{
			Admin: testCase.Admin, DefaultMaxTokens: testCase.DefaultMaxTokens, MaxTokensCap: testCase.MaxTokensCap, RoutedModel: testCase.RoutedModel,
			Profiles: NewProfileSet(map[string]*Profile{testCase.RoutedModel: profile}),
		}
		for _, body := range []string{string(testCase.Body), string(normalised)} {
			require.False(t, sameAsTheWholeBody(t, body, options), name)
			bodies++
			for _, fileMessage := range fileMessages {
				withFile := messages.ReplaceAllString(body, "${1}"+fileMessage)
				_, refused := normalizeWhole([]byte(withFile), options)
				answeredByTheCut := sameAsTheWholeBody(t, withFile, options)
				require.Equal(t, refused == nil && withFile != body, answeredByTheCut, name)
				bodies++
				if answeredByTheCut {
					cut++
				}
			}
		}
	}
	t.Logf("%d bodies, %d answered by the cut", bodies, cut)
	require.NotZero(t, cut)
}

func readJSON(t *testing.T, name string, target any) {
	t.Helper()
	raw, err := os.ReadFile(name)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, target))
}

// Test flow:
//  1. Take a request body with @ where a long picture stands # where long audio does and ~ where a long text file does, and let the fuzzer change everything around it.
//  2. Assert the gateway answers as it does for the whole body.
func FuzzACutBodyNormalisesAsTheWholeOne(f *testing.F) {
	for _, content := range []string{
		"[" + imagePart("@") + "]",
		`[{"type":"text","text":"a"},` + imagePart("@") + "," + imagePart("@") + "]",
		"[" + audioPart("#") + "," + imagePart("@") + "]", `[{"type":"input_audio","input_audio":{"data" : "#","data":"#","format":"wav"}}]`, `"\"data\":\"#\""`,
		"[" + filePartJSON("a.txt", "~") + "," + imagePart("@") + "]", `[{"type":"file","file":{"filename":"~","file_data":"~","file_data":"~"}}]`,
		`"@"`, `"\"@\""`, `[{"type":"image_url","image_url":{"url":"@","url":"@"}}]`,
	} {
		f.Add(askingAbout("user", content))
		f.Add(`{"model":"qwen","extra_body":` + askingAbout("assistant", content) + `}`)
	}
	files := strings.NewReplacer("@", paddedImageURL(f, cuttableBytes), "#", paddedAudio(cuttableBytes),
		"~", mediaDataURL("text/plain", strings.Repeat("a line\n", cuttableBytes)))
	options := mediaOptions(f, modalities.Allow)
	f.Fuzz(func(t *testing.T, template string) {
		sameAsTheWholeBody(t, files.Replace(template), options)
	})
}

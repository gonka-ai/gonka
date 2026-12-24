package modalities

import (
	"encoding/base64"
	"maps"
	"strings"
	"testing"
)

func openSettings() Settings {
	return Settings{
		Images: ImageSettings{Policy: Allow, MaxCount: 100, MaxPixels: MaxPixels, TokensCap: 4096},
		Videos: VideoSettings{Policy: Allow, MaxCount: 10, TokensEstimate: 8192},
		Audio:  AudioSettings{Policy: Allow, MaxCount: 10, TokensEstimate: 8192},
		Files:  FileSettings{Policy: Allow, MaxCount: 10},
	}
}

func dataURL(mediaType, content string) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString([]byte(content))
}

func imagePart(url any) map[string]any {
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}
}

func videoPart(url any) map[string]any {
	return map[string]any{"type": "video_url", "video_url": map[string]any{"url": url}}
}

// Test flow:
//  1. Accept an image with a detail and a video, each beside fields a client must not send on.
//  2. Assert each part is rebuilt from its known fields alone, and the usage counts both files, the image's pixels, the URL bytes and the tokens of both.
func TestAcceptedPartsAreRebuiltAndCounted(t *testing.T) {
	image, video := imagePart(dataURL("image/png", pngFile(t, 16, 8))), videoPart(dataURL("video/webm", webmFile()))
	image["uuid"], video["uuid"] = "shared", "shared"
	image["image_url"].(map[string]any)["uuid"], image["image_url"].(map[string]any)["detail"] = "shared", "high"
	var usage Usage
	for partType, testCase := range map[string]struct {
		part   map[string]any
		fields map[string]any
	}{
		"image_url": {image, map[string]any{"url": image["image_url"].(map[string]any)["url"], "detail": "high"}},
		"video_url": {video, map[string]any{"url": video["video_url"].(map[string]any)["url"]}},
	} {
		accepted, isMedia, err := openSettings().Accept(testCase.part, &usage, wholeURL)
		if err != nil || !isMedia {
			t.Fatalf("%s: Accept() = media %t, error %v; want an accepted part", partType, isMedia, err)
		}
		fields, _ := accepted[partType].(map[string]any)
		if len(accepted) != 2 || accepted["type"] != partType || !maps.Equal(fields, testCase.fields) {
			t.Errorf("%s: accepted fields = %d outside, %d inside; want type and the known fields alone", partType, len(accepted), len(fields))
		}
	}
	encodedBytes := len(dataURL("image/png", pngFile(t, 16, 8))) + len(dataURL("video/webm", webmFile()))
	if want := (Usage{Images: 1, Videos: 1, Pixels: 128, LargestImagePixels: 128, EncodedBytes: encodedBytes, ImageTokens: 66, ImageAreaTokens: 1, VideoTokens: 8192}); usage != want {
		t.Errorf("usage = %+v, want %+v", usage, want)
	}
}

// Test flow:
//  1. Offer an image, a video, an audio clip, a text part and a part without a type to a model that takes images alone.
//  2. Assert only the image is media: the text rules answer for the rest, and nothing of them is counted.
func TestAKindTheModelDoesNotTakeIsLeftAlone(t *testing.T) {
	settings := openSettings()
	settings.Videos.Policy, settings.Audio.Policy = Reject, Reject
	var usage Usage
	for name, testCase := range map[string]struct {
		part    map[string]any
		isMedia bool
	}{
		"image":   {imagePart(dataURL("image/png", pngFile(t, 1, 1))), true},
		"video":   {videoPart(dataURL("video/mp4", mp4File())), false},
		"audio":   {audioPart("wav", wavFile()), false},
		"text":    {map[string]any{"type": "text", "text": "hello"}, false},
		"no type": {nil, false},
	} {
		if _, isMedia, err := settings.Accept(testCase.part, &usage, wholeURL); isMedia != testCase.isMedia || err != nil {
			t.Errorf("%s: Accept() = media %t, error %v; want %t", name, isMedia, err, testCase.isMedia)
		}
	}
	if usage.Images != 1 || usage.Videos != 0 {
		t.Errorf("usage = %+v, want the image alone", usage)
	}
}

// Test flow:
//  1. Accept parts whose shape, URL, encoding or file type is wrong.
//  2. Assert each is refused with its reason, and the message never holds the payload.
func TestBrokenPartsAreRefused(t *testing.T) {
	picture := pngFile(t, 1, 1)
	withDetail := imagePart(dataURL("image/png", picture))
	withDetail["image_url"].(map[string]any)["detail"] = "max"
	for name, testCase := range map[string]struct {
		part map[string]any
		want string
	}{
		"remote url":        {imagePart("https://example.com/x.png"), "data: URL"},
		"file url":          {videoPart("file:///etc/passwd"), "data: URL"},
		"missing object":    {map[string]any{"type": "image_url"}, "image_url must be an object"},
		"url as string":     {map[string]any{"type": "image_url", "image_url": "data:image/png;base64,AAAA"}, "image_url must be an object"},
		"missing url":       {imagePart(nil), "url must be a string"},
		"not base64":        {imagePart("data:image/png,rawbytes"), "base64"},
		"broken base64":     {imagePart("data:image/png;base64,@@@@"), "not valid base64"},
		"base64 with break": {imagePart("data:image/png;base64,iVBO\nRw0KGgo="), "not valid base64"},
		"empty payload":     {imagePart("data:image/png;base64,"), "not a supported"},
		"wrong media type":  {imagePart(dataURL("video/mp4", mp4File())), "image/"},
		"unknown type":      {imagePart(dataURL("image/tiff", "II*\x00")), "image/png"},
		"unknown file":      {imagePart(dataURL("image/png", "II*\x00")), "not a supported"},
		"cut-off file":      {imagePart(dataURL("image/png", pngSignature)), "cut-off"},
		"video as an image": {imagePart(dataURL("image/png", mp4File())), "not a supported"},
		"unknown detail":    {withDetail, "detail"},
	} {
		var usage Usage
		_, isMedia, err := openSettings().Accept(testCase.part, &usage, wholeURL)
		if err == nil || !isMedia || !strings.Contains(err.Error(), testCase.want) || strings.Contains(err.Error(), "iVBO") {
			t.Errorf("%s: Accept() error = %v, want one containing %q", name, err, testCase.want)
		}
		if !usage.IsEmpty() {
			t.Errorf("%s: usage = %+v, want nothing counted", name, usage)
		}
	}
}

// Test flow:
//  1. Offer the same picture under media types a host reads differently: with a parameter, with a comma, as a JPEG frame list, in capitals.
//  2. Assert only a bare supported type passes, whatever its case.
func TestTheMediaTypeMustBeBareAndSupported(t *testing.T) {
	picture, movie := pngFile(t, 1, 1), mp4File()
	for name, testCase := range map[string]struct {
		part     map[string]any
		accepted bool
	}{
		"capitals":        {imagePart(dataURL("IMAGE/PNG", picture)), true},
		"common jpg":      {imagePart(dataURL("image/jpg", jpegFile(t, 1, 1))), true},
		"a parameter":     {imagePart(dataURL("image/png;charset=utf-8", picture)), false},
		"a comma":         {imagePart(dataURL("image/png,", picture)), false},
		"a jpeg sequence": {videoPart(dataURL("video/jpeg", movie)), false},
		"no type":         {imagePart(dataURL("", picture)), false},
	} {
		if _, _, err := openSettings().Accept(testCase.part, &Usage{}, wholeURL); (err == nil) != testCase.accepted {
			t.Errorf("%s: Accept() error = %v, want accepted %t", name, err, testCase.accepted)
		}
	}
}

// Test flow:
//  1. Let a model take two images, 512 pixels and one video a request, and offer one more of each than that.
//  2. Assert the request is refused at the part that passes a limit, and not before.
func TestARequestStaysWithinTheModelsLimits(t *testing.T) {
	settings := openSettings()
	settings.Images.MaxCount, settings.Images.MaxPixels, settings.Videos.MaxCount = 2, 512, 1
	small, large := imagePart(dataURL("image/png", pngFile(t, 16, 16))), imagePart(dataURL("image/png", pngFile(t, 16, 17)))
	video := videoPart(dataURL("video/mp4", mp4File()))
	for name, testCase := range map[string]struct {
		parts []map[string]any
		want  string
	}{
		"at every limit":     {[]map[string]any{small, video, small}, ""},
		"one image too many": {[]map[string]any{small, small, small}, "2 images"},
		"a row of pixels on": {[]map[string]any{small, large}, "528 pixels"},
		"one video too many": {[]map[string]any{video, video}, "1 videos"},
	} {
		var usage Usage
		for index, part := range testCase.parts {
			_, _, err := settings.Accept(part, &usage, wholeURL)
			isPastLimit := testCase.want != "" && index == len(testCase.parts)-1
			if (err != nil) != isPastLimit || (isPastLimit && !strings.Contains(err.Error(), testCase.want)) {
				t.Errorf("%s: part %d error = %v, want one at the last part containing %q", name, index, err, testCase.want)
			}
		}
	}
}

func wholeURL(url string) []byte { return []byte(url) }

// Test flow:
//  1. Ask of raw bodies whether they seem to carry a file: base64 written in every way a client writes it, and text that only looks dense.
//  2. Assert every file is seen and no text is taken for one.
func TestALongRunOfBase64IsTakenForAFile(t *testing.T) {
	const longRun = 2 * fileBase64Run
	for name, testCase := range map[string]struct {
		body   string
		isFile bool
	}{
		"base64":                      {strings.Repeat("QUJD", longRun/4), true},
		"one short of a run":          {strings.Repeat("a", fileBase64Run-1), false},
		"a run exactly":               {strings.Repeat("a", fileBase64Run), true},
		"escaped slashes":             {strings.Repeat(`QUJD\/`, longRun/6), true},
		"escaped plus signs":          {strings.Repeat(`QUJD\u002b`, longRun/10), true},
		"lines broken by escapes":     {strings.Repeat(strings.Repeat("QUJD", 19)+`\r\n`, 8), true},
		"lines broken for real":       {strings.Repeat(strings.Repeat("QUJD", 19)+"\r\n", 8), true},
		"a binary file":               {"RIFF\x24\x08\xff\xfbWAVE", true},
		"a silent recording":          {"RIFF\x24\x00\x00\x00WAVE", true},
		"the URL-safe alphabet":       {strings.Repeat("QU-_", longRun/4), true},
		"prose":                       {strings.Repeat("words of an ordinary length, and a stop. ", longRun), false},
		"Cyrillic without spaces":     {strings.Repeat("слово", longRun), false},
		"Cyrillic in JSON escapes":    {strings.Repeat(`\u0441\u043b\u043e\u0432\u043e`, longRun), false},
		"Chinese in JSON escapes":     {strings.Repeat(`\u4f60\u597d`, longRun), false},
		"a name of an audio part":     {`{"type": "input_audio"}`, true},
		"the data field of file part": {`{"file": {"file_data": ""}}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := MentionsMedia([]byte(testCase.body)); got != testCase.isFile {
				t.Errorf("MentionsMedia() = %t, want %t", got, testCase.isFile)
			}
		})
	}
}

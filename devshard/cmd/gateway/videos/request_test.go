package videos

import (
	"fmt"
	"strings"
	"testing"

	"devshard/cmd/gateway/modalities"
)

// Test flow:
//  1. Price videos at the sizes the host's own test prices, from the smallest that rounds up to the largest a host takes, which is also the most a model's setting may allow.
//  2. Assert every price is the host's: a lower one is refused by the host, a higher one overpays.
func TestAVideoCostsWhatTheHostCharges(t *testing.T) {
	largest := modalities.GeneralVideoLimits()
	for _, testCase := range []struct{ width, height, seconds, fps, want uint64 }{
		{1280, 720, 5, 24, 108_000},
		{832, 480, 4, 16, 24_960},
		{1920, 1080, 10, 24, 486_000},
		{100, 100, 1, 1, 10},
		{largest.Width.Highest, largest.Height.Highest, largest.Seconds.Highest, largest.FPS.Highest, modalities.MaxVideoTokens},
	} {
		request := Request{Width: testCase.width, Height: testCase.height, Seconds: testCase.seconds, FPS: testCase.fps}
		if got := request.Tokens(); got != testCase.want {
			t.Errorf("%dx%d, %d s at %d fps: Tokens() = %d, want %d", testCase.width, testCase.height, testCase.seconds, testCase.fps, got, testCase.want)
		}
	}
}

// Test flow:
//  1. Parse a request that names only a prompt, one in OpenAI's form with seconds as text, and one with every field.
//  2. Assert the body for the host: the defaults filled in, the size split, the price as max_tokens, and only the fields the client gave.
func TestTheHostGetsAWholeRequestInItsOwnFields(t *testing.T) {
	for _, testCase := range []struct{ body, want string }{
		{
			`{"model":"wan","prompt":"a cat"}`,
			`{"model":"wan","prompt":"a cat","width":1280,"height":720,"seconds":4,"fps":24,"max_tokens":86400}`,
		},
		{
			`{"model":"wan","prompt":"a cat","size":"720x1280","seconds":"8"}`,
			`{"model":"wan","prompt":"a cat","width":720,"height":1280,"seconds":8,"fps":24,"max_tokens":172800}`,
		},
		{
			`{"model":"wan","prompt":"a cat","negative_prompt":"rain","size":"832x480","seconds":4,"fps":16,"num_inference_steps":30,"guidance_scale":0,"seed":-9007199254740991}`,
			`{"model":"wan","prompt":"a cat","negative_prompt":"rain","width":832,"height":480,"seconds":4,"fps":16,"num_inference_steps":30,"guidance_scale":0,"seed":-9007199254740991,"max_tokens":24960}`,
		},
	} {
		request, err := ParseRequest([]byte(testCase.body))
		if err != nil {
			t.Errorf("%s: ParseRequest() = %v", testCase.body, err)
			continue
		}
		if got, err := request.hostBody(); err != nil || string(got) != testCase.want {
			t.Errorf("%s: host body = %s, %v; want %s", testCase.body, got, err, testCase.want)
		}
	}
}

// Test flow:
//  1. Parse requests with no prompt, a malformed or oversized size, a length, a frame rate, steps, a scale or a seed out of range, a link to a file, and bytes that are not JSON.
//  2. Assert each is refused and the refusal names what is wrong without repeating a long value.
func TestARequestNoHostWouldTakeIsRefused(t *testing.T) {
	const template = `{"model":"wan","prompt":"a cat",%s}`
	tooLong := strings.Repeat("m", 300)
	for body, want := range map[string]string{
		`{"model":"wan"}`:                                     "prompt",
		`{"model":"wan","prompt":"  "}`:                       "prompt",
		`{"prompt":"a cat"}`:                                  "model",
		`{"model":"` + tooLong + `","prompt":"a cat"}`:        "model",
		`{"model":"wan\nother","prompt":"a cat"}`:             "model",
		fmt.Sprintf(template, `"size":"1280"`):                "size",
		fmt.Sprintf(template, `"size":"-1x720"`):              "size",
		fmt.Sprintf(template, `"size":"`+tooLong+`"`):         "size",
		fmt.Sprintf(template, `"size":"5000x720"`):            "width",
		fmt.Sprintf(template, `"size":"1280x8"`):              "height",
		fmt.Sprintf(template, `"seconds":"four"`):             "whole number",
		fmt.Sprintf(template, `"seconds":0`):                  "seconds",
		fmt.Sprintf(template, `"seconds":121`):                "seconds",
		fmt.Sprintf(template, `"fps":0`):                      "fps",
		fmt.Sprintf(template, `"num_inference_steps":101`):    "num_inference_steps",
		fmt.Sprintf(template, `"num_inference_steps":2`):      "num_inference_steps",
		fmt.Sprintf(template, `"guidance_scale":20.5`):        "guidance_scale",
		fmt.Sprintf(template, `"seed":9007199254740992`):      "seed",
		fmt.Sprintf(template, `"seed":-9007199254740992`):     "seed",
		fmt.Sprintf(template, `"image_reference":"http://a"`): "image_reference",
		`{"model":"wan","prompt":`:                            "invalid JSON",
	} {
		if _, err := ParseRequest([]byte(body)); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), tooLong) {
			t.Errorf("%s: ParseRequest() = %v, want an error naming %s and no long value", body, err, want)
		}
	}
}

// Test flow:
//  1. Check videos on both sides of each end of a model's own limits, and one whose shape is none of its ratios.
//  2. Assert a video on a limit passes and one a step outside is refused, naming the field and the allowed range or list.
func TestAModelRefusesAVideoOutsideItsLimits(t *testing.T) {
	settings := modalities.VideoGenerationSettings{
		Limits: modalities.VideoLimits{
			Seconds: modalities.VideoRange{Lowest: 4, Highest: 15},
			FPS:     modalities.VideoRange{Lowest: 16, Highest: 24},
			Width:   modalities.VideoRange{Lowest: 480, Highest: 1920},
			Height:  modalities.VideoRange{Lowest: 360, Highest: 1080},
		},
		AspectRatios: []string{"16:9", "4:3"},
	}
	for _, testCase := range []struct {
		width, height, seconds, fps uint64
		refusal                     string
	}{
		{640, 360, 4, 16, ""},
		{1920, 1080, 15, 24, ""},
		{480, 360, 4, 24, ""},
		{479, 360, 4, 24, "width must be between 480 and 1920, got 479"},
		{1921, 1080, 4, 24, "width must be between 480 and 1920, got 1921"},
		{640, 359, 4, 24, "height must be between 360 and 1080, got 359"},
		{1920, 1081, 4, 24, "height must be between 360 and 1080, got 1081"},
		{1280, 720, 3, 24, "seconds must be between 4 and 15, got 3"},
		{1280, 720, 16, 24, "seconds must be between 4 and 15, got 16"},
		{1280, 720, 4, 15, "fps must be between 16 and 24, got 15"},
		{1280, 720, 4, 25, "fps must be between 16 and 24, got 25"},
		{720, 720, 4, 24, "size 720x720 must have one of the aspect ratios 16:9, 4:3"},
	} {
		request := Request{Width: testCase.width, Height: testCase.height, Seconds: testCase.seconds, FPS: testCase.fps}
		err := request.CheckAgainst(settings)
		if testCase.refusal == "" && err != nil {
			t.Errorf("%+v: CheckAgainst() = %v, want nil", request, err)
		}
		if testCase.refusal != "" && (err == nil || err.Error() != testCase.refusal) {
			t.Errorf("%+v: CheckAgainst() = %v, want %q", request, err, testCase.refusal)
		}
	}
}

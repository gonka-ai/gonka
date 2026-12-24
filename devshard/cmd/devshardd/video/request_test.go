package video

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const catVideo = `{"model":"m","prompt":"a cat","width":1280,"height":720,"seconds":5,"fps":24,"max_tokens":108000}`

// Test flow:
//  1. Compute the token count of common sizes. The gateway pins the same numbers.
//  2. Assert a fraction of a token is rounded up.
func TestAVideoCostsItsPixels(t *testing.T) {
	for name, testCase := range map[string]struct {
		request Request
		want    uint64
	}{
		"720p, 5 s":        {Request{Width: 1280, Height: 720, Seconds: 5, FPS: 24}, 108_000},
		"480p, 4 s":        {Request{Width: 832, Height: 480, Seconds: 4, FPS: 16}, 24_960},
		"1080p, 10 s":      {Request{Width: 1920, Height: 1080, Seconds: 10, FPS: 24}, 486_000},
		"rounded up":       {Request{Width: 100, Height: 100, Seconds: 1, FPS: 1}, 10},
		"the largest ever": {Request{Width: maxSide, Height: maxSide, Seconds: maxSeconds, FPS: maxFPS}, 235_929_600},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, testCase.want, testCase.request.Tokens())
		})
	}
}

// Test flow:
//  1. Parse a request with only the required fields, and one with every optional field at its limit.
//  2. Assert both are accepted.
//  3. Parse requests with a field the ML node would follow, a value out of range or too small a budget.
//  4. Assert each is refused and the message names the field.
func TestARequestOutsideTheAllowedFieldsIsRefused(t *testing.T) {
	accepted, err := ParseRequest([]byte(catVideo))
	require.NoError(t, err)
	require.Equal(t, "a cat", accepted.Prompt)
	_, err = ParseRequest([]byte(strings.Replace(catVideo, `"fps":24`,
		`"fps":24,"negative_prompt":"rain","num_inference_steps":100,"guidance_scale":20,"seed":-9007199254740991`, 1)))
	require.NoError(t, err)

	for name, testCase := range map[string]struct {
		old, new string
		want     string
	}{
		"image link":       {`"fps":24`, `"fps":24,"image_reference":{"image_url":"http://10.0.0.1/"}`, "image_reference"},
		"weights":          {`"fps":24`, `"fps":24,"lora":{"path":"/etc"}`, "lora"},
		"extra parameters": {`"fps":24`, `"fps":24,"extra_params":"{}"`, "extra_params"},
		"empty prompt":     {`"a cat"`, `""`, "prompt"},
		"no width":         {`"width":1280,`, ``, "width"},
		"huge height":      {`720`, `4097`, "height"},
		"negative seconds": {`"seconds":5`, `"seconds":-5`, "seconds"},
		"zero fps":         {`"fps":24`, `"fps":0`, "fps"},
		"budget too small": {`108000`, `107999`, "108000"},
		"second document":  {`108000}`, `108000}{}`, "data after"},
		"many steps":       {`"fps":24`, `"fps":24,"num_inference_steps":101`, "num_inference_steps"},
		"two steps":        {`"fps":24`, `"fps":24,"num_inference_steps":2`, "num_inference_steps"},
		"huge guidance":    {`"fps":24`, `"fps":24,"guidance_scale":21`, "guidance_scale"},
		"huge seed":        {`"fps":24`, `"fps":24,"seed":9007199254740992`, "seed"},
		"not an object":    {catVideo, `["prompt"]`, "object"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRequest([]byte(strings.Replace(catVideo, testCase.old, testCase.new, 1)))
			require.ErrorContains(t, err, testCase.want)
		})
	}
}

// Test flow:
//  1. Send a small max_tokens, which the escrow reserves, beside a second spelling or a second copy that covers a larger video.
//  2. Assert the request is refused, so the budget the host checks is the one the start message was checked against.
func TestABudgetNamedTwiceIsRefused(t *testing.T) {
	for name, testCase := range map[string]struct{ budget, want string }{
		"other spelling after":  {`"max_tokens":64,"Max_Tokens":108000`, `"Max_Tokens"`},
		"other spelling before": {`"MAX_TOKENS":108000,"max_tokens":64`, `"MAX_TOKENS"`},
		"a letter that folds":   {`"max_tokens":64,"max_token\u017f":108000`, "unknown field"},
		"the same key twice":    {`"max_tokens":64,"max_tokens":108000`, `"max_tokens" is given twice`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRequest([]byte(strings.Replace(catVideo, `"max_tokens":108000`, testCase.budget, 1)))
			require.ErrorContains(t, err, testCase.want)
		})
	}
}

// Test flow:
//  1. Build the ML node's form for landscape, portrait, square and in-between sizes.
//  2. Assert each names the closest ratio the engine has a name for, which some models require beside the size.
func TestTheFormNamesTheClosestAspectRatio(t *testing.T) {
	for size, want := range map[[2]uint64]string{
		{1344, 768}: "16:9", {768, 1344}: "9:16", {1280, 720}: "16:9", {1024, 1024}: "1:1",
		{1024, 768}: "4:3", {768, 1024}: "3:4", {2560, 1080}: "21:9", {4096, 16}: "21:9",
	} {
		request := Request{Width: size[0], Height: size[1]}
		require.Contains(t, request.formFields(), [2]string{"aspect_ratio", want}, "%dx%d", size[0], size[1])
	}
}

// Test flow:
//  1. Compare a full request with what a node says it made: the engine's own shape, with floats, text and the fields it adds, and one change at a time.
//  2. Assert only the engine's shape passes, and a refusal names the field and none of its values.
func TestAVideoIsMadeForTheRequestThatWasSigned(t *testing.T) {
	const (
		asked = `{"prompt":"a cat","negative_prompt":"dogs","width":1280,"height":720,"seconds":5,"fps":24,"num_inference_steps":40,"guidance_scale":3.5,"seed":7,"max_tokens":108000}`
		made  = `{"prompt":"a cat","model":"m","seconds":"5","size":"1280x720","fps":24.0,"aspect_ratio":"16:9","num_outputs_per_prompt":1,"num_inference_steps":40,"guidance_scale":3.5,"negative_prompt":"dogs","seed":7}`
	)
	withoutSeed := func(body string) string { return strings.Replace(body, `,"seed":7`, "", 1) }
	for name, testCase := range map[string]struct {
		asked, made string
		wantField   string
	}{
		"the same":                {asked, made, ""},
		"numbers in another form": {asked, strings.NewReplacer(`"seconds":"5"`, `"seconds":5.0`, `24.0`, `24`).Replace(made), ""},
		"a seed of the node":      {withoutSeed(asked), made, ""},
		"no word about outputs":   {asked, strings.Replace(made, `"num_outputs_per_prompt":1,`, "", 1), ""},
		"another prompt":          {asked, strings.Replace(made, "a cat", "a fox", 1), "prompt"},
		"another model":           {asked, strings.Replace(made, `"m"`, `"n"`, 1), "model"},
		"another size":            {asked, strings.Replace(made, "1280x720", "640x360", 1), "size"},
		"one step":                {asked, strings.Replace(made, `steps":40`, `steps":1`, 1), "num_inference_steps"},
		"steps left out":          {asked, strings.Replace(made, `"num_inference_steps":40,`, "", 1), "num_inference_steps"},
		"another seed":            {asked, strings.Replace(made, `"seed":7`, `"seed":8`, 1), "seed"},
		"no seed at all":          {withoutSeed(asked), withoutSeed(made), "seed"},
		"half a seed":             {withoutSeed(asked), strings.Replace(made, `"seed":7`, `"seed":7.5`, 1), "seed"},
		"two outputs":             {asked, strings.Replace(made, `prompt":1`, `prompt":2`, 1), "num_outputs_per_prompt"},
		"steps nobody asked for":  {strings.Replace(asked, `"num_inference_steps":40,`, "", 1), made, "num_inference_steps"},
		"nothing":                 {asked, `null`, "model"},
	} {
		t.Run(name, func(t *testing.T) {
			request, err := ParseRequest([]byte(testCase.asked))
			require.NoError(t, err)
			request.Model = "m"

			err = SameRequest(request, []byte(testCase.made))

			if testCase.wantField == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, `the video was made for another "`+testCase.wantField+`"`)
		})
	}
}

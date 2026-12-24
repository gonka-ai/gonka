// Package video generates videos on an ML node for a session's nonces and keeps the files for the escrow owner.
package video

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
)

const (
	pixelsPerToken = 1024

	minSide    = 16
	maxSide    = 4096
	maxSeconds = 120
	maxFPS     = 120

	maxInferenceSteps = 100
	maxGuidanceScale  = 20
	maxSeed           = 1<<53 - 1
)

var (
	promptKey     = []byte(`"prompt"`)
	requestFields = []string{
		"model", "prompt", "negative_prompt", "width", "height", "seconds", "fps",
		"num_inference_steps", "guidance_scale", "seed", "max_tokens",
	}
)

type aspectRatio struct{ width, height uint64 }

// aspectRatios are the only ones the engine has a name for.
var aspectRatios = []aspectRatio{{21, 9}, {16, 9}, {4, 3}, {1, 1}, {3, 4}, {9, 16}}

// Request is everything a client may ask of a video. The ML node gets only these fields: its own API also takes links, file paths and model weights, which a host must not accept from outside.
type Request struct {
	Model             string   `json:"model"`
	Prompt            string   `json:"prompt"`
	NegativePrompt    string   `json:"negative_prompt"`
	Width             uint64   `json:"width"`
	Height            uint64   `json:"height"`
	Seconds           uint64   `json:"seconds"`
	FPS               uint64   `json:"fps"`
	NumInferenceSteps *uint64  `json:"num_inference_steps"`
	GuidanceScale     *float64 `json:"guidance_scale"`
	Seed              *int64   `json:"seed"`
	MaxTokens         uint64   `json:"max_tokens"`
}

// IsRequest reports a body that asks for a video: a text prompt and no chat messages.
func IsRequest(body []byte) bool {
	if !bytes.Contains(body, promptKey) {
		return false
	}
	var request struct {
		Prompt   *string         `json:"prompt"`
		Messages json.RawMessage `json:"messages"`
	}
	return json.Unmarshal(body, &request) == nil && request.Prompt != nil && request.Messages == nil
}

// ParseRequest reads a video request and refuses an unknown field, a value out of range and a budget that does not cover the video.
func ParseRequest(body []byte) (Request, error) {
	if err := checkFieldNames(body); err != nil {
		return Request{}, fmt.Errorf("read video request: %w", err)
	}
	var request Request
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&request); err != nil {
		return Request{}, fmt.Errorf("read video request: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Request{}, errors.New("read video request: data after the request")
	}
	if request.Prompt == "" {
		return Request{}, errors.New("prompt is empty")
	}
	for _, field := range []struct {
		name                 string
		value, lowest, limit uint64
	}{
		{"width", request.Width, minSide, maxSide},
		{"height", request.Height, minSide, maxSide},
		{"seconds", request.Seconds, 1, maxSeconds},
		{"fps", request.FPS, 1, maxFPS},
	} {
		if field.value < field.lowest || field.value > field.limit {
			return Request{}, fmt.Errorf("%s must be between %d and %d, got %d", field.name, field.lowest, field.limit, field.value)
		}
	}
	if steps := request.NumInferenceSteps; steps != nil && (*steps < 1 || *steps > maxInferenceSteps) {
		return Request{}, fmt.Errorf("num_inference_steps must be between 1 and %d, got %d", maxInferenceSteps, *steps)
	}
	if scale := request.GuidanceScale; scale != nil && (*scale < 0 || *scale > maxGuidanceScale) {
		return Request{}, fmt.Errorf("guidance_scale must be between 0 and %d, got %g", maxGuidanceScale, *scale)
	}
	// A larger seed changes in the canonical prompt, whose numbers are floats, and that is the prompt a validator reads.
	if seed := request.Seed; seed != nil && (*seed < -maxSeed || *seed > maxSeed) {
		return Request{}, fmt.Errorf("seed must be between %d and %d, got %d", -maxSeed, maxSeed, *seed)
	}
	if tokens := request.Tokens(); tokens > request.MaxTokens {
		return Request{}, fmt.Errorf("the video costs %d tokens and max_tokens is %d", tokens, request.MaxTokens)
	}
	return request, nil
}

// checkFieldNames takes only the exact names, each once. encoding/json would read Max_Tokens as max_tokens, and the host checks the reserve against a parser that does not.
func checkFieldNames(body []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if opening, err := decoder.Token(); err != nil || opening != json.Delim('{') {
		return errors.New("the request is not a JSON object")
	}
	seen := make(map[string]bool, len(requestFields))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		name, _ := token.(string)
		if !slices.Contains(requestFields, name) {
			return fmt.Errorf("unknown field %q", name)
		}
		if seen[name] {
			return fmt.Errorf("field %q is given twice", name)
		}
		seen[name] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
	}
	return nil
}

func (r Request) closestAspectRatio() string {
	size := math.Log(float64(r.Width) / float64(r.Height))
	closest := slices.MinFunc(aspectRatios, func(left, right aspectRatio) int {
		return cmp.Compare(math.Abs(left.logarithm()-size), math.Abs(right.logarithm()-size))
	})
	return fmt.Sprintf("%d:%d", closest.width, closest.height)
}

func (a aspectRatio) logarithm() float64 {
	return math.Log(float64(a.width) / float64(a.height))
}

// Tokens is what the video costs, in the tokens the escrow's price is set for.
func (r Request) Tokens() uint64 {
	pixels := r.Width * r.Height * r.FPS * r.Seconds
	return (pixels + pixelsPerToken - 1) / pixelsPerToken
}

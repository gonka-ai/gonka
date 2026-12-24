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
	"strconv"
)

// maxRecordSize is the longest record a gateway reads. recordReserve is what a record holds besides the request.
const (
	maxRecordSize = 2 << 20
	recordReserve = 4 << 10

	outputsField = "num_outputs_per_prompt"
	seedField    = "seed"

	pixelsPerToken = 1024

	minSide    = 16
	maxSide    = 4096
	maxSeconds = 120
	maxFPS     = 120

	minInferenceSteps = 3
	maxInferenceSteps = 100
	maxGuidanceScale  = 20
	maxSeed           = 1<<53 - 1
)

var requestFields = []string{
	"model", "prompt", "negative_prompt", "width", "height", "seconds", "fps",
	"num_inference_steps", "guidance_scale", "seed", "max_tokens",
}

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
	if steps := request.NumInferenceSteps; steps != nil && (*steps < minInferenceSteps || *steps > maxInferenceSteps) {
		return Request{}, fmt.Errorf("num_inference_steps must be between %d and %d, got %d", minInferenceSteps, maxInferenceSteps, *steps)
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

// fitsRecord reports whether a gateway can read the record of this video, which repeats the request.
func (r Request) fitsRecord() bool {
	encoded, err := json.Marshal(r)
	return err == nil && len(encoded)+recordReserve <= maxRecordSize
}

// SameRequest reports as an error the first field in which the request a video was made for differs from the signed one. A node may add only one output per prompt, and a seed when none was asked.
func SameRequest(asked Request, made json.RawMessage) error {
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(made))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil {
		return fmt.Errorf("read the request a video was made for: %w", err)
	}
	for _, field := range asked.formFields() {
		if !isSameValue(fields[field[0]], field[1]) {
			return differentField(field[0])
		}
		delete(fields, field[0])
	}
	if outputs, isGiven := fields[outputsField]; isGiven && !isSameValue(outputs, "1") {
		return differentField(outputsField)
	}
	delete(fields, outputsField)
	if asked.Seed == nil {
		seed, _ := fields[seedField].(json.Number)
		if _, err := seed.Int64(); err != nil {
			return differentField(seedField)
		}
		delete(fields, seedField)
	}
	for name := range fields {
		return differentField(name)
	}
	return nil
}

func differentField(name string) error {
	return fmt.Errorf("the video was made for another %q", name)
}

// isSameValue holds a JSON value against a form field: the engine reads some of the numbers as floats and some as text.
func isSameValue(value any, formText string) bool {
	switch typed := value.(type) {
	case string:
		return typed == formText
	case json.Number:
		got, gotErr := typed.Float64()
		want, wantErr := strconv.ParseFloat(formText, 64)
		return gotErr == nil && wantErr == nil && got == want
	default:
		return false
	}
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

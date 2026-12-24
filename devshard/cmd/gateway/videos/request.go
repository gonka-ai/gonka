// Package videos has a host generate a video for a client's request and hands the file over. See README.md.
package videos

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/strictjson"
	"devshard/cmd/gateway/modalities"
)

// What a host accepts of a video and what it charges. See README.md, "What a client may ask".
const (
	pixelsPerToken = 1024

	minInferenceSteps = 3
	maxInferenceSteps = 100
	maxGuidanceScale  = 20
	maxSeed           = 1<<53 - 1
)

// What a request that leaves a field out asks for.
const (
	defaultWidth   = 1280
	defaultHeight  = 720
	defaultSeconds = 4
	defaultFPS     = 24
)

// Request is one video as a client asked for it.
type Request struct {
	Model             string
	Prompt            string
	NegativePrompt    string
	Width             uint64
	Height            uint64
	Seconds           uint64
	FPS               uint64
	NumInferenceSteps *uint64
	GuidanceScale     *float64
	Seed              *int64
}

type clientRequest struct {
	Model             string       `json:"model"`
	Prompt            string       `json:"prompt"`
	NegativePrompt    string       `json:"negative_prompt"`
	Size              *string      `json:"size"`
	Seconds           *wholeNumber `json:"seconds"`
	FPS               *uint64      `json:"fps"`
	NumInferenceSteps *uint64      `json:"num_inference_steps"`
	GuidanceScale     *float64     `json:"guidance_scale"`
	Seed              *int64       `json:"seed"`
}

type hostRequest struct {
	Model             string   `json:"model"`
	Prompt            string   `json:"prompt"`
	NegativePrompt    string   `json:"negative_prompt,omitempty"`
	Width             uint64   `json:"width"`
	Height            uint64   `json:"height"`
	Seconds           uint64   `json:"seconds"`
	FPS               uint64   `json:"fps"`
	NumInferenceSteps *uint64  `json:"num_inference_steps,omitempty"`
	GuidanceScale     *float64 `json:"guidance_scale,omitempty"`
	Seed              *int64   `json:"seed,omitempty"`
	MaxTokens         uint64   `json:"max_tokens"`
}

type wholeNumber uint64

func (n *wholeNumber) UnmarshalJSON(raw []byte) error {
	value, err := strconv.ParseUint(strings.Trim(string(raw), `"`), 10, 64)
	if err != nil {
		return fmt.Errorf("%s is not a whole number", raw)
	}
	*n = wholeNumber(value)
	return nil
}

// ParseRequest reads a client's body and refuses what no host would take, so a refusal costs no nonce.
func ParseRequest(body []byte) (Request, error) {
	var asked clientRequest
	if err := strictjson.DecodeKnownFields(body, &asked); err != nil {
		return Request{}, fmt.Errorf("reading the video request: %w", err)
	}
	request := Request{
		Model: asked.Model, Prompt: asked.Prompt, NegativePrompt: asked.NegativePrompt,
		Width: defaultWidth, Height: defaultHeight, Seconds: defaultSeconds, FPS: defaultFPS,
		NumInferenceSteps: asked.NumInferenceSteps, GuidanceScale: asked.GuidanceScale, Seed: asked.Seed,
	}
	if asked.Size != nil {
		var err error
		if request.Width, request.Height, err = parseSize(*asked.Size); err != nil {
			return Request{}, err
		}
	}
	if asked.Seconds != nil {
		request.Seconds = uint64(*asked.Seconds)
	}
	if asked.FPS != nil {
		request.FPS = *asked.FPS
	}
	return request, request.validate()
}

func parseSize(size string) (width, height uint64, err error) {
	widthText, heightText, _ := strings.Cut(size, "x")
	width, widthErr := strconv.ParseUint(widthText, 10, 64)
	height, heightErr := strconv.ParseUint(heightText, 10, 64)
	if widthErr != nil || heightErr != nil {
		return 0, 0, errors.New("size must look like 1280x720")
	}
	return width, height, nil
}

func (r Request) validate() error {
	if !filters.IsValidModelName(r.Model) {
		return errors.New("model is required: at most 256 letters, digits and ._-/")
	}
	if strings.TrimSpace(r.Prompt) == "" {
		return errors.New("prompt is required")
	}
	if err := r.checkLimits(modalities.GeneralVideoLimits()); err != nil {
		return err
	}
	if steps := r.NumInferenceSteps; steps != nil && (*steps < minInferenceSteps || *steps > maxInferenceSteps) {
		return fmt.Errorf("num_inference_steps must be between %d and %d, got %d", minInferenceSteps, maxInferenceSteps, *steps)
	}
	if scale := r.GuidanceScale; scale != nil && (*scale < 0 || *scale > maxGuidanceScale) {
		return fmt.Errorf("guidance_scale must be between 0 and %d, got %g", maxGuidanceScale, *scale)
	}
	if seed := r.Seed; seed != nil && (*seed < -maxSeed || *seed > maxSeed) {
		return fmt.Errorf("seed must be between %d and %d, got %d", -maxSeed, maxSeed, *seed)
	}
	return nil
}

// CheckAgainst refuses a video outside its model's own limits and aspect ratios.
func (r Request) CheckAgainst(settings modalities.VideoGenerationSettings) error {
	if err := r.checkLimits(settings.Limits); err != nil {
		return err
	}
	if !settings.HasAllowedShape(r.Width, r.Height) {
		return fmt.Errorf("size %dx%d must have one of the aspect ratios %s", r.Width, r.Height, strings.Join(settings.AspectRatios, ", "))
	}
	return nil
}

func (r Request) checkLimits(limits modalities.VideoLimits) error {
	for _, field := range []struct {
		name    string
		value   uint64
		allowed modalities.VideoRange
	}{
		{"width", r.Width, limits.Width},
		{"height", r.Height, limits.Height},
		{"seconds", r.Seconds, limits.Seconds},
		{"fps", r.FPS, limits.FPS},
	} {
		if field.value < field.allowed.Lowest || field.value > field.allowed.Highest {
			return fmt.Errorf("%s must be between %d and %d, got %d", field.name, field.allowed.Lowest, field.allowed.Highest, field.value)
		}
	}
	return nil
}

// Tokens is what the video costs, in the tokens an escrow's price is set for. The host counts the same way.
func (r Request) Tokens() uint64 {
	pixels := r.Width * r.Height * r.FPS * r.Seconds
	return (pixels + pixelsPerToken - 1) / pixelsPerToken
}

func (r Request) hostBody() ([]byte, error) {
	body, err := json.Marshal(hostRequest{
		Model: r.Model, Prompt: r.Prompt, NegativePrompt: r.NegativePrompt,
		Width: r.Width, Height: r.Height, Seconds: r.Seconds, FPS: r.FPS,
		NumInferenceSteps: r.NumInferenceSteps, GuidanceScale: r.GuidanceScale, Seed: r.Seed,
		MaxTokens: r.Tokens(),
	})
	if err != nil {
		return nil, fmt.Errorf("encoding the video request: %w", err)
	}
	return body, nil
}

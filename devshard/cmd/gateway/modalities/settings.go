// Package modalities says what a model takes beside text and checks the images, video, audio and text files a request carries. See README.md.
package modalities

import (
	"errors"
	"fmt"
)

// The bounds of a model's limits. MaxPixels and MaxFiles are vLLM's own, MaxVideoTokens the price of the largest video a host takes. See README.md, "Settings".
const (
	MaxPixels         = 178_956_970
	MaxFiles          = 999
	MaxTokensEstimate = 1 << 20
	MaxVideosPerHost  = 64
	MaxVideoTokens    = maxVideoSide * maxVideoSide * maxVideoSeconds * maxVideoFPS / 1024

	minVideoSide    = 16
	maxVideoSide    = 4096
	minVideoSeconds = 1
	maxVideoSeconds = 120
	minVideoFPS     = 1
	maxVideoFPS     = 120
)

// Settings is what one model takes beside text, and whether it makes videos. See README.md, "Settings".
type Settings struct {
	Images          ImageSettings
	Videos          VideoSettings
	Audio           AudioSettings
	Files           FileSettings
	VideoGeneration VideoGenerationSettings
}

// ImageSettings is a model's image switch, its limits over one whole request, and the most prompt tokens it spends on one image.
type ImageSettings struct {
	Policy    Policy
	MaxCount  int
	MaxPixels int
	TokensCap uint64
}

// VideoSettings is a model's video switch, its limit over one whole request, and the prompt tokens one video is estimated at.
type VideoSettings struct {
	Policy         Policy
	MaxCount       int
	TokensEstimate uint64
}

// AudioSettings is a model's audio switch, its limit over one whole request, and the prompt tokens one clip is estimated at.
type AudioSettings struct {
	Policy         Policy
	MaxCount       int
	TokensEstimate uint64
}

// FileSettings is a model's switch for text files and its limit over one whole request.
type FileSettings struct {
	Policy   Policy
	MaxCount int
}

// VideoGenerationSettings is a model's switch for making videos, how many one host makes at once, and what one video may cost and look like.
type VideoGenerationSettings struct {
	Policy       Policy
	MaxPerHost   int
	MaxTokens    uint64
	Limits       VideoLimits
	AspectRatios []string
}

// VideoRange is the lowest and highest value one property of a video may have.
type VideoRange struct {
	Lowest  uint64
	Highest uint64
}

// VideoLimits bounds the length, frame rate and size of a generated video.
type VideoLimits struct {
	Seconds VideoRange
	FPS     VideoRange
	Width   VideoRange
	Height  VideoRange
}

// GeneralVideoLimits is what any model's video stays within, and what a model without its own limits takes.
func GeneralVideoLimits() VideoLimits {
	return VideoLimits{
		Seconds: VideoRange{Lowest: minVideoSeconds, Highest: maxVideoSeconds},
		FPS:     VideoRange{Lowest: minVideoFPS, Highest: maxVideoFPS},
		Width:   VideoRange{Lowest: minVideoSide, Highest: maxVideoSide},
		Height:  VideoRange{Lowest: minVideoSide, Highest: maxVideoSide},
	}
}

// Output lists what a model answers with, text first.
func (settings Settings) Output() []string {
	given := []string{Text}
	if settings.VideoGeneration.Policy == Allow {
		given = append(given, Video)
	}
	return given
}

// Input lists what a request may carry, text first.
func (settings Settings) Input() []string {
	taken := []string{Text}
	if settings.Images.Policy == Allow {
		taken = append(taken, Image)
	}
	if settings.Videos.Policy == Allow {
		taken = append(taken, Video)
	}
	if settings.Audio.Policy == Allow {
		taken = append(taken, Audio)
	}
	if settings.Files.Policy == Allow {
		taken = append(taken, File)
	}
	return taken
}

// AllowsAny reports a model that takes something beside text parts.
func (settings Settings) AllowsAny() bool {
	return settings.Images.Policy == Allow || settings.Videos.Policy == Allow || settings.Audio.Policy == Allow || settings.Files.Policy == Allow
}

// Validate refuses an unknown switch and a limit outside its ceiling, naming the filter knob that set it.
func (settings Settings) Validate() error {
	images, videos, audio, files, generation := settings.Images, settings.Videos, settings.Audio, settings.Files, settings.VideoGeneration
	general := GeneralVideoLimits()
	return errors.Join(
		images.Policy.validate("images"),
		validateLimit("images_max_count", images.MaxCount, MaxFiles),
		validateLimit("images_max_pixels", images.MaxPixels, MaxPixels),
		validateLimit("image_tokens_cap", images.TokensCap, MaxTokensEstimate),
		videos.Policy.validate("videos"),
		validateLimit("videos_max_count", videos.MaxCount, MaxFiles),
		validateLimit("video_tokens_estimate", videos.TokensEstimate, MaxTokensEstimate),
		audio.Policy.validate("audio"),
		validateLimit("audio_max_count", audio.MaxCount, MaxFiles),
		validateLimit("audio_tokens_estimate", audio.TokensEstimate, MaxTokensEstimate),
		files.Policy.validate("files"),
		validateLimit("files_max_count", files.MaxCount, MaxFiles),
		generation.Policy.validate("video_generation"),
		validateLimit("video_generation_max_per_host", generation.MaxPerHost, MaxVideosPerHost),
		validateLimit("video_generation_max_tokens", generation.MaxTokens, MaxVideoTokens),
		validateRange("seconds", generation.Limits.Seconds, general.Seconds),
		validateRange("fps", generation.Limits.FPS, general.FPS),
		validateRange("width", generation.Limits.Width, general.Width),
		validateRange("height", generation.Limits.Height, general.Height),
		validateAspectRatios(generation.AspectRatios),
	)
}

func validateRange(property string, set, general VideoRange) error {
	if general.Lowest <= set.Lowest && set.Lowest <= set.Highest && set.Highest <= general.Highest {
		return nil
	}
	return fmt.Errorf("video_generation_min_%s %d and video_generation_max_%s %d must be between %d and %d, the minimum not above the maximum", property, set.Lowest, property, set.Highest, general.Lowest, general.Highest)
}

func (policy Policy) validate(knob string) error {
	if policy != Allow && policy != Reject {
		return fmt.Errorf("%s %q is not %s or %s", knob, policy, Allow, Reject)
	}
	return nil
}

func validateLimit[Limit int | uint64](knob string, limit, ceiling Limit) error {
	if limit < 1 || limit > ceiling {
		return fmt.Errorf("%s %d must be between 1 and %d", knob, limit, ceiling)
	}
	return nil
}

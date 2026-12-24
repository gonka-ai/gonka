package modalities

import (
	"slices"
	"strings"
	"testing"
)

// Test flow:
//  1. Validate settings with every limit at its ceiling, then each field one step outside its range.
//  2. Assert the first passes and every other names the knob that is wrong.
func TestSettingsStayInsideTheirCeilings(t *testing.T) {
	atCeilings := Settings{
		Images: ImageSettings{Policy: Allow, MaxCount: MaxFiles, MaxPixels: MaxPixels, TokensCap: MaxTokensEstimate},
		Videos: VideoSettings{Policy: Reject, MaxCount: MaxFiles, TokensEstimate: MaxTokensEstimate},
		Audio:  AudioSettings{Policy: Reject, MaxCount: MaxFiles, TokensEstimate: MaxTokensEstimate},
		Files:  FileSettings{Policy: Allow, MaxCount: MaxFiles},

		VideoGeneration: VideoGenerationSettings{Policy: Allow, MaxPerHost: MaxVideosPerHost, MaxTokens: MaxVideoTokens, Limits: GeneralVideoLimits()},
	}
	if err := atCeilings.Validate(); err != nil {
		t.Errorf("at the ceilings: Validate() = %v, want nil", err)
	}
	for knob, spoil := range map[string]func(*Settings){
		"images \"maybe\"":      func(settings *Settings) { settings.Images.Policy = "maybe" },
		"images_max_count":      func(settings *Settings) { settings.Images.MaxCount = 0 },
		"images_max_pixels":     func(settings *Settings) { settings.Images.MaxPixels = MaxPixels + 1 },
		"image_tokens_cap":      func(settings *Settings) { settings.Images.TokensCap = 0 },
		"videos \"\"":           func(settings *Settings) { settings.Videos.Policy = "" },
		"videos_max_count":      func(settings *Settings) { settings.Videos.MaxCount = MaxFiles + 1 },
		"video_tokens_estimate": func(settings *Settings) { settings.Videos.TokensEstimate = MaxTokensEstimate + 1 },
		"audio \"on\"":          func(settings *Settings) { settings.Audio.Policy = "on" },
		"audio_max_count":       func(settings *Settings) { settings.Audio.MaxCount = MaxFiles + 1 },
		"audio_tokens_estimate": func(settings *Settings) { settings.Audio.TokensEstimate = 0 },
		"files \"yes\"":         func(settings *Settings) { settings.Files.Policy = "yes" },
		"files_max_count":       func(settings *Settings) { settings.Files.MaxCount = 0 },

		"video_generation \"on\"":          func(settings *Settings) { settings.VideoGeneration.Policy = "on" },
		"video_generation_max_per_host":    func(settings *Settings) { settings.VideoGeneration.MaxPerHost = 0 },
		"video_generation_max_tokens":      func(settings *Settings) { settings.VideoGeneration.MaxTokens = MaxVideoTokens + 1 },
		"video_generation_min_seconds 0":   func(settings *Settings) { settings.VideoGeneration.Limits.Seconds.Lowest = 0 },
		"video_generation_max_seconds 121": func(settings *Settings) { settings.VideoGeneration.Limits.Seconds.Highest = 121 },
		"video_generation_min_fps 0":       func(settings *Settings) { settings.VideoGeneration.Limits.FPS.Lowest = 0 },
		"video_generation_max_fps 121":     func(settings *Settings) { settings.VideoGeneration.Limits.FPS.Highest = 121 },
		"video_generation_min_width 15":    func(settings *Settings) { settings.VideoGeneration.Limits.Width.Lowest = 15 },
		"video_generation_max_width 4097":  func(settings *Settings) { settings.VideoGeneration.Limits.Width.Highest = 4097 },
		"video_generation_min_height 15":   func(settings *Settings) { settings.VideoGeneration.Limits.Height.Lowest = 15 },
		"video_generation_max_height 4097": func(settings *Settings) { settings.VideoGeneration.Limits.Height.Highest = 4097 },

		"video_generation_min_seconds 16 and video_generation_max_seconds 15": func(settings *Settings) {
			settings.VideoGeneration.Limits.Seconds = VideoRange{Lowest: 16, Highest: 15}
		},
		"video_generation_min_fps 25 and video_generation_max_fps 24": func(settings *Settings) {
			settings.VideoGeneration.Limits.FPS = VideoRange{Lowest: 25, Highest: 24}
		},
		"video_generation_min_width 65 and video_generation_max_width 64": func(settings *Settings) {
			settings.VideoGeneration.Limits.Width = VideoRange{Lowest: 65, Highest: 64}
		},
		"video_generation_min_height 65 and video_generation_max_height 64": func(settings *Settings) {
			settings.VideoGeneration.Limits.Height = VideoRange{Lowest: 65, Highest: 64}
		},
		"video_generation_aspect_ratios \"16x9\"": func(settings *Settings) { settings.VideoGeneration.AspectRatios = []string{"16x9"} },
		"video_generation_aspect_ratios \"0:1\"":  func(settings *Settings) { settings.VideoGeneration.AspectRatios = []string{"0:1"} },
		"video_generation_aspect_ratios \"4097:1\"": func(settings *Settings) {
			settings.VideoGeneration.AspectRatios = []string{"4097:1"}
		},
	} {
		spoiled := atCeilings
		spoil(&spoiled)
		if err := spoiled.Validate(); err == nil || !strings.Contains(err.Error(), knob) {
			t.Errorf("%s: Validate() = %v, want an error naming it", knob, err)
		}
	}
}

// Test flow:
//  1. List what a model takes under combinations of the switches.
//  2. Assert text always comes first and each kind is named exactly when its switch allows it.
func TestInputNamesWhatTheSwitchesAllow(t *testing.T) {
	for _, testCase := range []struct {
		images, videos, audio, files Policy
		want                         []string
	}{
		{Reject, Reject, Reject, Reject, []string{"text"}},
		{Allow, Reject, Reject, Reject, []string{"text", "image"}},
		{Reject, Allow, Reject, Reject, []string{"text", "video"}},
		{Reject, Reject, Allow, Reject, []string{"text", "audio"}},
		{Reject, Reject, Reject, Allow, []string{"text", "file"}},
		{Allow, Allow, Allow, Allow, []string{"text", "image", "video", "audio", "file"}},
	} {
		settings := Settings{Images: ImageSettings{Policy: testCase.images}, Videos: VideoSettings{Policy: testCase.videos}, Audio: AudioSettings{Policy: testCase.audio}, Files: FileSettings{Policy: testCase.files}}
		if got := settings.Input(); !slices.Equal(got, testCase.want) || settings.AllowsAny() != (len(testCase.want) > 1) {
			t.Errorf("images %s, videos %s, audio %s, files %s: Input() = %v, AllowsAny() = %t; want %v", testCase.images, testCase.videos, testCase.audio, testCase.files, got, settings.AllowsAny(), testCase.want)
		}
	}
}

// Test flow:
//  1. List what a model answers with while it makes videos and while it does not.
//  2. Assert text always comes first and video is named only while the switch allows it.
func TestOutputNamesVideoOnlyWhileTheModelMakesThem(t *testing.T) {
	for policy, want := range map[Policy][]string{Reject: {Text}, Allow: {Text, Video}} {
		settings := Settings{VideoGeneration: VideoGenerationSettings{Policy: policy}}
		if got := settings.Output(); !slices.Equal(got, want) {
			t.Errorf("video generation %s: Output() = %v, want %v", policy, got, want)
		}
	}
}

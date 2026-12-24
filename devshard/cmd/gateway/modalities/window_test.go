package modalities

import "testing"

// Test flow:
//  1. Scale the image limits to context windows from a tiny one to a million tokens.
//  2. Assert 100 images and 8000x8000 pixels at 200 000 tokens, in proportion below it, and a picture that stops growing above it.
func TestImageLimitsFollowTheContextWindow(t *testing.T) {
	for contextLength, want := range map[uint64]WindowLimits{
		1:         {MaxImages: 1, MaxImagePixels: 320},
		32_768:    {MaxImages: 16, MaxImagePixels: 10_485_760},
		200_000:   {MaxImages: 100, MaxImagePixels: 64_000_000},
		262_144:   {MaxImages: 131, MaxImagePixels: 64_000_000},
		1_000_000: {MaxImages: 500, MaxImagePixels: 64_000_000},
	} {
		if got := LimitsInWindow(contextLength); got != want {
			t.Errorf("LimitsInWindow(%d) = %+v, want %+v", contextLength, got, want)
		}
	}
}

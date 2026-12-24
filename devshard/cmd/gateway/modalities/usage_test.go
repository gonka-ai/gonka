package modalities

import "testing"

// Test flow:
//  1. Count images of several sizes against a model that spends at most 4096 tokens on one.
//  2. Assert each is one token per 28x28 pixels, rounded up, at least 64 and never past the model's cap, with 2 marker tokens on top.
//  3. Assert the images of one request add up, each held to the floor and the cap on its own.
func TestAnImageIsEstimatedByItsPixels(t *testing.T) {
	settings := openSettings().Images
	var together Usage
	var wantTogether uint64
	for name, testCase := range map[string]struct {
		width, height int
		want          uint64
	}{
		"one pixel":              {1, 1, 66},
		"one patch":              {28, 28, 66},
		"exactly the floor":      {224, 224, 66},
		"a pixel past the floor": {50_177, 1, 67},
		"a thumbnail":            {448, 448, 258},
		"a screenshot":           {1920, 1080, 2647},
		"exactly the cap":        {1792, 1792, 4098},
		"a photo is scaled down": {4000, 3000, 4098},
	} {
		alone, err := Usage{}.withImage(settings, testCase.width*testCase.height, 0)
		if err != nil || alone.EstimatedTokens() != testCase.want {
			t.Errorf("%s: estimated %d tokens, error %v; want %d", name, alone.EstimatedTokens(), err, testCase.want)
		}
		if together, err = together.withImage(settings, testCase.width*testCase.height, 0); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wantTogether += testCase.want
	}
	if together.EstimatedTokens() != wantTogether {
		t.Errorf("together: estimated %d tokens, want %d", together.EstimatedTokens(), wantTogether)
	}
}

// Test flow:
//  1. Estimate pictures for a model that spends at most 16384 tokens on one.
//  2. Assert no estimate is below the prompt tokens Qwen3-VL-4B counted for a picture of that size.
//  3. Assert the tokens of the area alone stay one per 28x28 pixels up to the cap, which is what the context check reads.
func TestAnImageIsNotEstimatedBelowWhatAModelCounts(t *testing.T) {
	settings := ImageSettings{Policy: Allow, MaxCount: 1, MaxPixels: MaxPixels, TokensCap: 16_384}
	for name, testCase := range map[string]struct {
		width, height  int
		measured, area uint64
	}{
		"64x64":     {64, 64, 66, 6},
		"448x448":   {448, 448, 198, 256},
		"512x512":   {512, 512, 258, 335},
		"3000x300":  {3000, 300, 848, 1148},
		"2048x2048": {2048, 2048, 4098, 5350},
		"4096x4096": {4096, 4096, 16_386, 16_384},
	} {
		usage, err := Usage{}.withImage(settings, testCase.width*testCase.height, 0)
		if err != nil || usage.ImageTokens < testCase.measured {
			t.Errorf("%s: estimated %d tokens, error %v; want at least the %d measured", name, usage.ImageTokens, err, testCase.measured)
		}
		if usage.ImageAreaTokens != testCase.area {
			t.Errorf("%s: ImageAreaTokens = %d, want %d", name, usage.ImageAreaTokens, testCase.area)
		}
	}
}

// Test flow:
//  1. Estimate one small and one large picture for a model whose cap is below the floor.
//  2. Assert each costs the cap and the 2 marker tokens: the operator's cap wins over the floor.
func TestACapBelowTheFloorWins(t *testing.T) {
	settings := ImageSettings{Policy: Allow, MaxCount: 1, MaxPixels: MaxPixels, TokensCap: 10}
	for _, pixels := range []int{1, 1_000_000} {
		if usage, err := (Usage{}).withImage(settings, pixels, 0); err != nil || usage.ImageTokens != 12 {
			t.Errorf("%d pixels: estimated %d tokens, error %v; want 12", pixels, usage.ImageTokens, err)
		}
	}
}

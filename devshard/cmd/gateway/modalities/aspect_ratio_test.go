package modalities

import "testing"

// Test flow:
//  1. Ask whether usual sizes, a shape far from every ratio and sizes on both sides of the tolerance have an allowed ratio.
//  2. Assert a size within five percent of an allowed ratio has it, landscape and portrait alike, and no ratios allow any size.
func TestASizeHasARatioWithinTheTolerance(t *testing.T) {
	six := []string{"21:9", "16:9", "4:3", "1:1", "3:4", "9:16"}
	for _, testCase := range []struct {
		ratios        []string
		width, height uint64
		want          bool
	}{
		{six, 1280, 720, true},
		{six, 1920, 1080, true},
		{six, 1024, 1024, true},
		{six, 1344, 768, true},
		{six, 832, 480, true},
		{six, 480, 832, true},
		{six, 1280, 768, false},
		{six, 4096, 16, false},
		{[]string{"1:1"}, 1000, 950, true},
		{[]string{"1:1"}, 950, 1000, true},
		{[]string{"1:1"}, 1000, 949, false},
		{[]string{"1:1"}, 949, 1000, false},
		{[]string{"16:9"}, 480, 832, false},
		{nil, 4096, 16, true},
		{[]string{}, 4096, 16, true},
	} {
		settings := VideoGenerationSettings{AspectRatios: testCase.ratios}
		if got := settings.HasAllowedShape(testCase.width, testCase.height); got != testCase.want {
			t.Errorf("%dx%d with %v: HasAllowedShape() = %t, want %t", testCase.width, testCase.height, testCase.ratios, got, testCase.want)
		}
	}
}

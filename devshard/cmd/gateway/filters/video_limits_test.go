package filters

import (
	"reflect"
	"testing"

	"devshard/cmd/gateway/modalities"
)

// Test flow:
//  1. Compose a setting with all nine video knobs, each a value of its own.
//  2. Assert each reaches its own field of the profile and reads back the same from Knobs.
func TestEveryVideoKnobReachesTheProfile(t *testing.T) {
	var setting ModelSetting
	setting, err := setting.Merged([]byte(`{"filters":{"video_generation_min_seconds":2,"video_generation_max_seconds":3,"video_generation_min_fps":4,"video_generation_max_fps":5,"video_generation_min_width":160,"video_generation_max_width":170,"video_generation_min_height":180,"video_generation_max_height":190,"video_generation_aspect_ratios":["16:9"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	profile := composeForTest(t, presetsTestQwenModel, setting)

	want := modalities.VideoLimits{
		Seconds: modalities.VideoRange{Lowest: 2, Highest: 3},
		FPS:     modalities.VideoRange{Lowest: 4, Highest: 5},
		Width:   modalities.VideoRange{Lowest: 160, Highest: 170},
		Height:  modalities.VideoRange{Lowest: 180, Highest: 190},
	}
	if got := profile.ModalitySettings().VideoGeneration; got.Limits != want || !reflect.DeepEqual(got.AspectRatios, []string{"16:9"}) {
		t.Errorf("settings = %+v, want limits %+v and 16:9", got, want)
	}
	knobs := profile.Knobs()
	encoded := composeForTest(t, presetsTestQwenModel, ModelSetting{Filters: knobs})
	if got := encoded.ModalitySettings().VideoGeneration; got.Limits != want || !reflect.DeepEqual(got.AspectRatios, []string{"16:9"}) {
		t.Errorf("after Knobs: settings = %+v, want limits %+v and 16:9", got, want)
	}
}

// Test flow:
//  1. Patch a stored ratio list with another, with an empty one and with null.
//  2. Assert the list is replaced whole, an empty one is kept over the preset's and null returns to the preset's.
func TestAPatchReplacesTheRatioList(t *testing.T) {
	var setting ModelSetting
	for _, step := range []struct {
		patch string
		want  []string
	}{
		{`{"filters":{"video_generation_aspect_ratios":["1:1","4:3"]}}`, []string{"1:1", "4:3"}},
		{`{"filters":{"video_generation_aspect_ratios":["16:9"]}}`, []string{"16:9"}},
		{`{"filters":{"video_generation_aspect_ratios":[]}}`, []string{}},
		{`{"filters":{"video_generation_aspect_ratios":null}}`, []string{"21:9", "16:9", "4:3", "1:1", "3:4", "9:16"}},
	} {
		var err error
		if setting, err = setting.Merged([]byte(step.patch)); err != nil {
			t.Fatalf("%s: %v", step.patch, err)
		}
		got := composeForTest(t, minimaxH3ModelID, setting).ModalitySettings().VideoGeneration.AspectRatios
		if !reflect.DeepEqual(got, step.want) {
			t.Errorf("%s: ratios = %v, want %v", step.patch, got, step.want)
		}
	}
}

// Test flow:
//  1. Overwrite a ratio in the list the preset catalog gave out.
//  2. Assert the catalog still gives the preset's own list.
func TestTheCatalogsRatioListIsACopy(t *testing.T) {
	(*PresetCatalog()[presetMinimaxH3ForTest].VideoGenerationAspectRatios)[0] = "1:9"
	if got := (*PresetCatalog()[presetMinimaxH3ForTest].VideoGenerationAspectRatios)[0]; got != "21:9" {
		t.Errorf("catalog's first ratio = %q, want 21:9", got)
	}
}

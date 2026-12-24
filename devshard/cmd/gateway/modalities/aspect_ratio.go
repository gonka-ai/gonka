package modalities

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	aspectRatioTolerancePercent = 5
	wholePercent                = 100
)

// HasAllowedShape reports a size close to one of the allowed aspect ratios; no ratios allow any size.
func (settings VideoGenerationSettings) HasAllowedShape(width, height uint64) bool {
	return len(settings.AspectRatios) == 0 || slices.ContainsFunc(settings.AspectRatios, func(text string) bool {
		ratioWidth, ratioHeight, ok := parseAspectRatio(text)
		scaledWidth, scaledHeight := width*ratioHeight, height*ratioWidth
		return ok && min(scaledWidth, scaledHeight)*wholePercent >= max(scaledWidth, scaledHeight)*(wholePercent-aspectRatioTolerancePercent)
	})
}

func parseAspectRatio(text string) (width, height uint64, ok bool) {
	widthText, heightText, _ := strings.Cut(text, ":")
	width, widthErr := strconv.ParseUint(widthText, 10, 64)
	height, heightErr := strconv.ParseUint(heightText, 10, 64)
	return width, height, widthErr == nil && heightErr == nil && min(width, height) >= 1 && max(width, height) <= maxVideoSide
}

func validateAspectRatios(texts []string) error {
	for _, text := range texts {
		if _, _, ok := parseAspectRatio(text); !ok {
			return fmt.Errorf("video_generation_aspect_ratios %q must look like 16:9, each side from 1 to %d", text, maxVideoSide)
		}
	}
	return nil
}

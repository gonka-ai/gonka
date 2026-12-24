package modalities

import "fmt"

// Anthropic's published image limits for a 200 000-token context, which WindowLimits scales. See README.md, "The context window".
const (
	referenceContextTokens = 200_000
	referenceImageCount    = 100
	referenceImagePixels   = 8000 * 8000
	leastImageCount        = 1
)

// WindowLimits is what a model's context window leaves to the images of one request.
type WindowLimits struct {
	MaxImages      int
	MaxImagePixels int
}

// LimitsInWindow scales the image limits to a context length. A picture's size stops growing at 8000 × 8000.
func LimitsInWindow(contextLength uint64) WindowLimits {
	return WindowLimits{
		MaxImages:      max(leastImageCount, int(contextLength*referenceImageCount/referenceContextTokens)),
		MaxImagePixels: int(min(contextLength, referenceContextTokens) * (referenceImagePixels / referenceContextTokens)),
	}
}

// FitsWindow refuses more images, or a larger one, than the model's context length allows.
func (usage Usage) FitsWindow(contextLength uint64) error {
	limits := LimitsInWindow(contextLength)
	if usage.Images > limits.MaxImages {
		return fmt.Errorf("the request carries %d images; this model takes at most %d in its context of %d tokens", usage.Images, limits.MaxImages, contextLength)
	}
	if usage.LargestImagePixels > limits.MaxImagePixels {
		return fmt.Errorf("an image has %d pixels; this model takes at most %d in one image with its context of %d tokens", usage.LargestImagePixels, limits.MaxImagePixels, contextLength)
	}
	return nil
}

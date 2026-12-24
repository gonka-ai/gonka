package modalities

import "fmt"

// NoTokens is the estimate of a request without media.
const NoTokens uint64 = 0

// Usage is the media one request carries: how many files of each kind, the pixels of its images, the bytes its files take in the body and the prompt tokens each kind is estimated at; ImageAreaTokens leaves out the floor and the markers. See README.md, "Tokens".
type Usage struct {
	Images             int
	Videos             int
	AudioClips         int
	Pixels             int
	LargestImagePixels int
	EncodedBytes       int
	ImageTokens        uint64
	ImageAreaTokens    uint64
	VideoTokens        uint64
	AudioTokens        uint64
}

// EstimatedTokens is the estimate of all the media together, NoTokens without any.
func (usage Usage) EstimatedTokens() uint64 {
	return usage.ImageTokens + usage.VideoTokens + usage.AudioTokens
}

// IsEmpty reports a request that carries text alone.
func (usage Usage) IsEmpty() bool { return usage == Usage{} }

func (usage Usage) withImage(settings ImageSettings, pixels, encodedBytes int) (Usage, error) {
	usage.Images++
	usage.Pixels += pixels
	usage.LargestImagePixels = max(usage.LargestImagePixels, pixels)
	usage.EncodedBytes += encodedBytes
	areaTokens := tokensOf(pixels)
	usage.ImageTokens += min(max(areaTokens, leastTokensPerImage), settings.TokensCap) + markerTokensPerImage
	usage.ImageAreaTokens += min(areaTokens, settings.TokensCap)
	if usage.Images > settings.MaxCount {
		return usage, fmt.Errorf("%s is past the %d images this model takes in one request", partTypeImage, settings.MaxCount)
	}
	if usage.Pixels > settings.MaxPixels {
		return usage, fmt.Errorf("%s brings the images to %d pixels together; this model takes at most %d in one request", partTypeImage, usage.Pixels, settings.MaxPixels)
	}
	return usage, nil
}

func tokensOf(pixels int) uint64 {
	return uint64((pixels + pixelsPerToken - 1) / pixelsPerToken)
}

func (usage Usage) withVideo(settings VideoSettings, encodedBytes int) (Usage, error) {
	usage.Videos++
	usage.EncodedBytes += encodedBytes
	usage.VideoTokens += settings.TokensEstimate
	if usage.Videos > settings.MaxCount {
		return usage, fmt.Errorf("%s is past the %d videos this model takes in one request", partTypeVideo, settings.MaxCount)
	}
	return usage, nil
}

func (usage Usage) withAudio(settings AudioSettings, encodedBytes int) (Usage, error) {
	usage.AudioClips++
	usage.EncodedBytes += encodedBytes
	usage.AudioTokens += settings.TokensEstimate
	if usage.AudioClips > settings.MaxCount {
		return usage, fmt.Errorf("%s is past the %d audio clips this model takes in one request", partTypeAudio, settings.MaxCount)
	}
	return usage, nil
}

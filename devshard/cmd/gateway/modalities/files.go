package modalities

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"slices"
)

// What a picture costs, what it must weigh and how far its sides may differ. See README.md, "Tokens" and "Files".
const (
	pixelsPerToken       = 28 * 28
	leastTokensPerImage  = 64
	markerTokensPerImage = 2
	maxPixelsPerByte     = pixelsPerToken
	maxAspectRatio       = 200
	noPixels             = 0
)

var (
	errUnsupportedFile = errors.New("is not a supported file")
	errBrokenFile      = errors.New("is a broken or cut-off file")

	imageFormats = []imageFormat{
		{opensAs: startsWith(pngSignature), readSize: readPNGSize},
		{opensAs: startsWith(jpegSignature), readSize: readJPEGSize},
		{opensAs: startsWith(gif87Opening, gif89Opening), readSize: readGIFSize},
		{opensAs: opensAsWebP, readSize: readWebPSize},
	}
)

type imageFormat struct {
	opensAs  func(file []byte) bool
	readSize func(file []byte) (image.Config, error)
}

func checkImageFile(file []byte) (pixels int, err error) {
	for _, format := range imageFormats {
		if !format.opensAs(file) {
			continue
		}
		size, err := format.readSize(file)
		if err != nil || size.Width <= 0 || size.Height <= 0 {
			return noPixels, errBrokenFile
		}
		return size.Width * size.Height, checkImageSize(size.Width, size.Height, len(file))
	}
	return noPixels, errUnsupportedFile
}

func checkImageSize(width, height, fileBytes int) error {
	if height > MaxPixels/width || max(width, height) > maxAspectRatio*min(width, height) {
		return fmt.Errorf("is a %dx%d picture; it may have at most %d pixels and one side at most %d times the other",
			width, height, MaxPixels, maxAspectRatio)
	}
	if width*height/maxPixelsPerByte > fileBytes {
		return fmt.Errorf("is a %dx%d picture in %d bytes; a picture may have at most %d pixels for each byte of its file, so send a smaller one",
			width, height, fileBytes, maxPixelsPerByte)
	}
	return nil
}

func checkVideoFile(file []byte) (pixels int, err error) {
	for _, format := range []struct{ opensAs, isWhole func(file []byte) bool }{
		{opensAsMP4, isWholeMP4},
		{startsWith(webmSignature), isWholeWebM},
	} {
		if !format.opensAs(file) {
			continue
		}
		if !format.isWhole(file) {
			return noPixels, errBrokenFile
		}
		return noPixels, nil
	}
	return noPixels, errUnsupportedFile
}

func hasAt(file []byte, offset int, marker string) bool {
	return len(file) >= offset && bytes.HasPrefix(file[offset:], []byte(marker))
}

func startsWith(signatures ...string) func(file []byte) bool {
	return func(file []byte) bool {
		return slices.ContainsFunc(signatures, func(signature string) bool { return hasAt(file, 0, signature) })
	}
}

func containsAll(file []byte, markers ...string) bool {
	return !slices.ContainsFunc(markers, func(marker string) bool { return !bytes.Contains(file, []byte(marker)) })
}

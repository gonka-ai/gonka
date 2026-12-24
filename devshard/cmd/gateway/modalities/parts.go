package modalities

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	base64LineBreaks   = "\r\n"
	mediaTypeSeparator = ", "

	fileBase64Run = 256
)

var (
	errNotBase64 = errors.New("is not valid base64")

	imageFiles = fileKind{supported: "PNG, JPEG, WebP or GIF", check: checkImageFile, mediaTypes: imageMediaTypes}
	videoFiles = fileKind{supported: "MP4 or WebM", check: checkVideoFile, mediaTypes: videoMediaTypes}

	base64RunBytes = func() (counted [256]bool) {
		for _, char := range []byte(`ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=-_\` + base64LineBreaks) {
			counted[char] = true
		}
		return counted
	}()
)

// Part is a checked image, video or audio content part, rebuilt from its known fields alone.
type Part map[string]any

type fileKind struct {
	mediaTypes []string
	supported  string
	check      func(file []byte) (pixels int, err error)
}

// CarriesFile reports a body the gateway encoded itself that holds a file: a quote inside a text is escaped there, so only a part's own field matches.
func CarriesFile(encoded []byte) bool {
	return bytes.Contains(encoded, []byte(encodedFileURL)) || bytes.Contains(encoded, []byte(encodedAudio))
}

// MentionsMedia reports a raw request body that seems to carry a file, by a known name, by a long run of base64 or by bytes no text has, for a caller that must not keep one.
func MentionsMedia(body []byte) bool {
	return !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 || hasBase64Run(body) || slices.ContainsFunc([]string{partTypeImage, partTypeVideo, partTypeAudio, fileDataField, dataURLBase64Marker}, func(marker string) bool {
		return bytes.Contains(body, []byte(marker))
	})
}

func hasBase64Run(body []byte) bool {
	run := 0
	for index, char := range body {
		rest := body[index:]
		if !base64RunBytes[char] || bytes.HasPrefix(rest, []byte(`\u`)) && !bytes.HasPrefix(rest, []byte(`\u00`)) {
			run = 0
			continue
		}
		if run++; run == fileBase64Run {
			return true
		}
	}
	return false
}

// Accept checks one content part of a user message and counts its file into the request's usage; fileOf gives the bytes a part's url or data stands for. A part of another type, or of a kind the model does not take, is left for the text rules.
func (settings Settings) Accept(part map[string]any, usage *Usage, fileOf func(url string) []byte) (accepted Part, isMedia bool, err error) {
	switch {
	case part["type"] == partTypeImage && settings.Images.Policy == Allow:
		accepted, err = settings.acceptImage(part, usage, fileOf)
	case part["type"] == partTypeVideo && settings.Videos.Policy == Allow:
		accepted, err = settings.acceptVideo(part, usage, fileOf)
	case part["type"] == partTypeAudio && settings.Audio.Policy == Allow:
		accepted, err = settings.acceptAudio(part, usage, fileOf)
	default:
		return nil, false, nil
	}
	return accepted, true, err
}

func (settings Settings) acceptImage(part map[string]any, usage *Usage, fileOf func(string) []byte) (Part, error) {
	source, checked, err := imageFiles.read(part, partTypeImage, fileOf)
	if err != nil {
		return nil, err
	}
	accepted := map[string]any{"url": checked.url}
	if detail := source["detail"]; detail != nil {
		name, _ := detail.(string)
		if _, known := imageDetails[name]; !known {
			return nil, fmt.Errorf("%s.detail must be auto, low or high", partTypeImage)
		}
		accepted["detail"] = name
	}
	*usage, err = usage.withImage(settings.Images, checked.pixels, checked.bytes)
	return Part{"type": partTypeImage, partTypeImage: accepted}, err
}

func (settings Settings) acceptVideo(part map[string]any, usage *Usage, fileOf func(string) []byte) (Part, error) {
	_, checked, err := videoFiles.read(part, partTypeVideo, fileOf)
	if err != nil {
		return nil, err
	}
	*usage, err = usage.withVideo(settings.Videos, checked.bytes)
	return Part{"type": partTypeVideo, partTypeVideo: map[string]any{"url": checked.url}}, err
}

func (settings Settings) acceptAudio(part map[string]any, usage *Usage, fileOf func(string) []byte) (Part, error) {
	source, isObject := part[partTypeAudio].(map[string]any)
	if !isObject {
		return nil, fmt.Errorf("%s must be an object with data and format", partTypeAudio)
	}
	data, isText := source["data"].(string)
	if !isText {
		return nil, fmt.Errorf("%s.data must be a string", partTypeAudio)
	}
	format, _ := source["format"].(string)
	check, isKnown := audioFormats[format]
	if !isKnown {
		return nil, fmt.Errorf("%s.format must be wav or mp3", partTypeAudio)
	}
	encoded := fileOf(data)
	file, err := decodeBase64(encoded)
	if err == nil {
		err = check(file)
	}
	if errors.Is(err, errUnsupportedFile) {
		err = fmt.Errorf("does not hold the %s file its format names", format)
	}
	if err != nil {
		return nil, fmt.Errorf("%s.data %w", partTypeAudio, err)
	}
	*usage, err = usage.withAudio(settings.Audio, len(encoded))
	return Part{"type": partTypeAudio, partTypeAudio: map[string]any{"data": data, "format": format}}, err
}

type checkedFile struct {
	url    string
	bytes  int
	pixels int
}

func (kind fileKind) read(part map[string]any, partType string, fileOf func(string) []byte) (source map[string]any, checked checkedFile, err error) {
	source, isObject := part[partType].(map[string]any)
	if !isObject {
		return nil, checkedFile{}, fmt.Errorf("%s must be an object with a url", partType)
	}
	url, isText := source["url"].(string)
	if !isText {
		return nil, checkedFile{}, fmt.Errorf("%s.url must be a string", partType)
	}
	file := fileOf(url)
	pixels, err := kind.checkURL(file)
	if err != nil {
		return nil, checkedFile{}, fmt.Errorf("%s.url %w", partType, err)
	}
	return source, checkedFile{url: url, bytes: len(file), pixels: pixels}, nil
}

func (kind fileKind) checkURL(url []byte) (pixels int, err error) {
	described, isDataURL := bytes.CutPrefix(url, []byte(dataURLScheme))
	if !isDataURL {
		return noPixels, errors.New("must be a base64 data: URL; remote URLs are not supported")
	}
	mediaType, payload, isBase64 := bytes.Cut(described, []byte(dataURLBase64Marker))
	if !isBase64 || !slices.Contains(kind.mediaTypes, strings.ToLower(string(mediaType))) {
		return noPixels, fmt.Errorf("must start with data:<type>;base64, where <type> is one of %s", strings.Join(kind.mediaTypes, mediaTypeSeparator))
	}
	file, err := decodeBase64(payload)
	if err != nil {
		return noPixels, err
	}
	pixels, err = kind.check(file)
	if errors.Is(err, errUnsupportedFile) {
		return noPixels, fmt.Errorf("%w: send %s", err, kind.supported)
	}
	return pixels, err
}

func decodeBase64(payload []byte) ([]byte, error) {
	if bytes.ContainsAny(payload, base64LineBreaks) {
		return nil, errNotBase64
	}
	file := make([]byte, base64.StdEncoding.DecodedLen(len(payload)))
	size, err := base64.StdEncoding.Decode(file, payload)
	if err != nil {
		return nil, errNotBase64
	}
	return file[:size], nil
}

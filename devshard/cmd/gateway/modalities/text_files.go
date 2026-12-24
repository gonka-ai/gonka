package modalities

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"
)

const (
	maxFileNameBytes = 255
	pdfSignature     = "%PDF-"
)

var (
	errNotADataURL = errors.New("must start with data:<type>;base64,")
	errNotText     = errors.New("is not a text file; only text files are supported, UTF-8 without NUL bytes")
	errEmptyFile   = errors.New("is an empty file")
)

// ReadTextFile gives the text that takes the place of a file part, its quoted name first, and counts the file into files; fileOf gives the data URL the part's file_data stands for. A part of another type, or for a model that takes no files, is left for the text rules.
func (settings Settings) ReadTextFile(part map[string]any, files *int, fileOf func(url string) []byte) (text string, isFile bool, err error) {
	if part["type"] != partTypeFile || settings.Files.Policy != Allow {
		return "", false, nil
	}
	source, isObject := part[partTypeFile].(map[string]any)
	if !isObject {
		return "", true, fmt.Errorf("%s must be an object with filename and file_data", partTypeFile)
	}
	if source["file_id"] != nil {
		return "", true, fmt.Errorf("%s.file_id is not supported; send the file itself in file_data", partTypeFile)
	}
	name, _ := source["filename"].(string)
	if name == "" || len(name) > maxFileNameBytes {
		return "", true, fmt.Errorf("%s.filename must be a string of 1 to %d bytes", partTypeFile, maxFileNameBytes)
	}
	url, isText := source[fileDataField].(string)
	if !isText {
		return "", true, fmt.Errorf("%s.%s must be a string", partTypeFile, fileDataField)
	}
	content, err := decodeText(fileOf(url))
	if err != nil {
		return "", true, fmt.Errorf("%s.%s %w", partTypeFile, fileDataField, err)
	}
	*files++
	if *files > settings.Files.MaxCount {
		return "", true, fmt.Errorf("%s is past the %d files this model takes in one request", partTypeFile, settings.Files.MaxCount)
	}
	return "File " + strconv.Quote(name) + ":\n" + string(content), true, nil
}

func decodeText(url []byte) ([]byte, error) {
	described, isDataURL := bytes.CutPrefix(url, []byte(dataURLScheme))
	_, payload, isBase64 := bytes.Cut(described, []byte(dataURLBase64Marker))
	if !isDataURL || !isBase64 {
		return nil, errNotADataURL
	}
	content, err := decodeBase64(payload)
	if err != nil {
		return nil, err
	}
	if hasAt(content, 0, pdfSignature) || bytes.IndexByte(content, 0) >= 0 || !utf8.Valid(content) {
		return nil, errNotText
	}
	if len(bytes.TrimSpace(content)) == 0 {
		return nil, errEmptyFile
	}
	return content, nil
}

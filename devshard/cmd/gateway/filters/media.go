package filters

import (
	"fmt"
	"net/http"

	"devshard/cmd/gateway/modalities"
)

func acceptMedia(document *Document, settings modalities.Settings) (modalities.Usage, error) {
	var usage modalities.Usage
	if !settings.AllowsAny() {
		return usage, nil
	}
	files, encodedFileBytes := 0, 0
	messages, _ := document.Array("messages")
	for messageIndex, rawMessage := range messages {
		message, isObject := rawMessage.(map[string]any)
		if !isObject || message["role"] != roleUser {
			continue
		}
		parts, _ := message["content"].([]any)
		for partIndex, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			text, isFile, err := settings.ReadTextFile(part, &files, document.cut.file)
			if err != nil {
				return usage, Reject("messages[%d].content[%d].%v", messageIndex, partIndex, err)
			}
			if isFile {
				if encodedFileBytes += encodedTextBytes(text); encodedFileBytes > MaxBodyBytes {
					return usage, filesTooLarge()
				}
				parts[partIndex] = map[string]any{"type": partTypeText, "text": text}
				continue
			}
			accepted, isMedia, err := settings.Accept(part, &usage, document.cut.file)
			if err != nil {
				return usage, Reject("messages[%d].content[%d].%v", messageIndex, partIndex, err)
			}
			if isMedia {
				parts[partIndex] = accepted
			}
		}
	}
	return usage, nil
}

func filesTooLarge() error {
	return &RejectError{
		Status:  http.StatusRequestEntityTooLarge,
		Message: fmt.Sprintf("the text of the request's files exceeds the %d-byte limit of a request body", MaxBodyBytes),
	}
}

func encodedTextBytes(text string) int {
	size := len(text)
	for _, char := range text {
		switch {
		case char == '"', char == '\\', char == '\n', char == '\r', char == '\t':
			size += len(`\n`) - 1
		case char < firstNonControlByte:
			size += len(`\u0000`) - 1
		case char == '\u2028', char == '\u2029':
			size += len(`\u2028`) - len("\u2028")
		}
	}
	return size
}

func isMediaPart(part any) bool {
	_, isMedia := part.(modalities.Part)
	return isMedia
}

func rebuildTextBesideMedia(parts []any) error {
	for partIndex, rawPart := range parts {
		if isMediaPart(rawPart) {
			continue
		}
		text, err := requiredTextContentPart(rawPart, partIndex)
		if err != nil {
			return err
		}
		parts[partIndex] = map[string]any{"type": partTypeText, "text": text}
	}
	return nil
}

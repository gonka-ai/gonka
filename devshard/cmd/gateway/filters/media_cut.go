package filters

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"fmt"

	"devshard"
)

const (
	mediaCutFloor = 4 << 10
	markDigits    = 4
)

var plainURLBytes = func() (plain [256]bool) {
	for _, char := range []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=:;,.-") {
		plain[char] = true
	}
	return plain
}()

type mediaCut struct {
	body     []byte
	secret   []byte
	files    map[string][]byte
	accepted int
}

func cutMedia(body []byte) *mediaCut {
	if len(body) > MaxBodyBytes {
		return nil
	}
	var pieces [][]byte
	secret, files := rand.Text(), map[string][]byte{}
	kept, at := 0, 0
	for {
		found := bytes.Index(body[at:], []byte(quotedData))
		if found < 0 {
			break
		}
		at += found
		start, mayBeFile := fileStart(body, at)
		if !mayBeFile {
			at += len(quotedData)
			continue
		}
		at = start
		for at < len(body) && plainURLBytes[body[at]] {
			at++
		}
		if at-start < mediaCutFloor || at == len(body) || body[at] != '"' {
			continue
		}
		mark := fmt.Sprintf("%s%0*d", secret, markDigits, len(files))
		files[mark] = body[start:at]
		pieces = append(pieces, body[kept:start], []byte(mark))
		kept = at
	}
	if len(files) == 0 {
		return nil
	}
	return &mediaCut{body: bytes.Join(append(pieces, body[kept:]), nil), secret: []byte(secret), files: files}
}

func fileStart(body []byte, quote int) (start int, mayBeFile bool) {
	if bytes.HasPrefix(body[quote:], []byte(quotedDataURL)) {
		return quote + 1, true
	}
	afterKey, isKey := bytes.CutPrefix(body[quote:], []byte(quotedDataKey))
	value, hasValue := bytes.CutPrefix(bytes.TrimLeft(afterKey, jsonWhitespace), []byte(":"))
	text, isText := bytes.CutPrefix(bytes.TrimLeft(value, jsonWhitespace), []byte(`"`))
	return len(body) - len(text), isKey && hasValue && isText
}

func (cut *mediaCut) normalize(options Options) (Result, bool) {
	document, _, err := parseDocument(cut.body)
	if err != nil {
		return Result{}, false
	}
	document.cut = cut
	result, err := runPipeline(document, options)
	if err != nil || cut.accepted != len(cut.files) {
		return Result{}, false
	}
	canonical, err := devshard.CanonicalizeJSON(result.Body)
	if err != nil {
		return Result{}, false
	}
	hash := sha256.New()
	for _, piece := range cut.restored(canonical) {
		hash.Write(piece)
	}
	result.promptHash = hash.Sum(nil)
	if pieces := cut.restored(result.Body); len(pieces) > 1 {
		result.textBody, result.Body = result.Body, bytes.Join(pieces, nil)
	}
	result.Shape = document.shape
	return result, true
}

func (cut *mediaCut) restored(encoded []byte) [][]byte {
	var pieces [][]byte
	for {
		at := bytes.Index(encoded, cut.secret)
		if at < 0 {
			return append(pieces, encoded)
		}
		end := at + len(cut.secret) + markDigits
		pieces = append(pieces, encoded[:at], cut.files[string(encoded[at:end])])
		encoded = encoded[end:]
	}
}

func (cut *mediaCut) file(url string) []byte {
	if cut != nil {
		if file, isCut := cut.files[url]; isCut {
			cut.accepted++
			return file
		}
	}
	return []byte(url)
}

// TextBody is Body without its long files, for a reader of the text alone.
func (result Result) TextBody() []byte {
	if result.textBody == nil {
		return result.Body
	}
	return result.textBody
}

// PromptHash is devshard.CanonicalPromptHash of Body.
func (result Result) PromptHash() ([]byte, error) {
	if result.promptHash == nil {
		return devshard.CanonicalPromptHash(result.Body)
	}
	return result.promptHash, nil
}

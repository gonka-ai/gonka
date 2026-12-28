package completionapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"hash"
)

type envelopeHasher struct {
	digest    hash.Hash
	lineCount int
	sum       *[32]byte
	encoded   bytes.Buffer
	encoder   *json.Encoder
}

type ReceivedResponseHasher struct {
	envelope      *envelopeHasher
	bodyLineCount int
	firstBody     string
	isBareBody    bool
	isComplete    bool
}

type servedEnvelope struct {
	Events []json.RawMessage `json:"events"`
}

func newEnvelopeHasher() *envelopeHasher {
	hasher := &envelopeHasher{digest: sha256.New()}
	hasher.encoder = json.NewEncoder(&hasher.encoded)
	hasher.digest.Write([]byte(`{"events":[`))
	return hasher
}

func (hasher *envelopeHasher) add(line string) {
	if hasher.lineCount > 0 {
		hasher.digest.Write([]byte(","))
	}
	// Encode is json.Marshal plus a trailing newline, written into a buffer reused across lines.
	hasher.encoded.Reset()
	_ = hasher.encoder.Encode(line)
	hasher.digest.Write(bytes.TrimSuffix(hasher.encoded.Bytes(), []byte("\n")))
	hasher.lineCount++
}

func (hasher *envelopeHasher) finish() [32]byte {
	if hasher.sum == nil {
		hasher.digest.Write([]byte("]}"))
		var sum [32]byte
		copy(sum[:], hasher.digest.Sum(nil))
		hasher.sum = &sum
	}
	return *hasher.sum
}

func NewReceivedResponseHasher() *ReceivedResponseHasher {
	return &ReceivedResponseHasher{envelope: newEnvelopeHasher()}
}

func (hasher *ReceivedResponseHasher) Add(line string) {
	if line == "" {
		return
	}
	payload, isData := CutDataPayload(line)
	if hasher.envelope.lineCount == 0 {
		hasher.isBareBody = isData && !IsExactDonePayload(payload)
		hasher.firstBody = payload
	}
	if isData && IsExactDonePayload(payload) {
		hasher.isComplete = true
	} else {
		hasher.bodyLineCount++
	}
	hasher.envelope.add(line)
}

func (hasher *ReceivedResponseHasher) MarkComplete() {
	hasher.isComplete = true
}

func (hasher *ReceivedResponseHasher) Sums() [][32]byte {
	if !hasher.isComplete || hasher.envelope.lineCount == 0 {
		return nil
	}
	sums := [][32]byte{hasher.envelope.finish()}
	if hasher.isBareBody && hasher.bodyLineCount == 1 {
		sums = append(sums, sha256.Sum256([]byte(hasher.firstBody)))
	}
	return sums
}

// CutLogprobs cuts the logprobs members out of the text of a stored stream without decoding its frames.
// A member spelled in any way the executor does not write, with a space before the colon for one, stays in the text.
// It reports false for a record that is not a stream and for a member it cannot cut whole, and StripForGateway decides.
// Only { and , may stand before a member name: after any other byte the quote may be escaped, inside a longer name.
func CutLogprobs(stored []byte) ([]byte, bool) {
	const key = `\"logprobs\":`
	if !bytes.HasPrefix(stored, []byte(`{"events":[`)) {
		return nil, false
	}
	served := make([]byte, 0, len(stored)/2)
	for rest := stored; ; {
		prefix, value, found := bytes.Cut(rest, []byte(key))
		served = append(served, prefix...)
		if !found {
			return served, true
		}
		if served[len(served)-1] != '{' && served[len(served)-1] != ',' {
			return nil, false
		}
		size := cutValueSize(value)
		if size == 0 || size == len(value) || value[size] != ',' && value[size] != '}' {
			return nil, false
		}
		rest = value[size:]
		if served[len(served)-1] == ',' {
			served = served[:len(served)-1]
		} else if rest[0] == ',' {
			rest = rest[1:]
		}
	}
}

func cutValueSize(text []byte) int {
	if bytes.HasPrefix(text, []byte("null")) {
		return len("null")
	}
	if len(text) == 0 || text[0] != '{' {
		return 0
	}
	depth, quoted, escaped := 0, false, false
	for i := 0; i < len(text); i++ {
		b := text[i]
		switch b {
		case '"':
			return 0
		case '\\':
			i++
			if i == len(text) || text[i] != '\\' && text[i] != '"' {
				return 0
			}
			b = text[i]
		}
		switch {
		case escaped:
			escaped = false
		case b == '\\':
			if !quoted {
				return 0
			}
			escaped = true
		case b == '"':
			quoted = !quoted
		case !quoted && b == '{':
			depth++
		case !quoted && b == '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}

func StripForGateway(stored []byte) ([]byte, error) {
	if events, isEnvelope := envelopeEvents(stored); isEnvelope {
		served := make([]json.RawMessage, 0, len(events))
		for _, event := range events {
			var line string
			if err := json.Unmarshal(event, &line); err != nil {
				return nil, err
			}
			stripped := stripStreamedLine(line)
			if stripped == line {
				served = append(served, event)
				continue
			}
			encoded, err := json.Marshal(stripped)
			if err != nil {
				return nil, err
			}
			served = append(served, encoded)
		}
		return json.Marshal(servedEnvelope{Events: served})
	}
	document, err := decodeJSONDocument(stored)
	if err != nil {
		return nil, err
	}
	if _, isObject := document.(map[string]any); !isObject {
		return nil, errors.New("strip for gateway: stored payload is not a JSON object")
	}
	dropFields(document, fieldsOnlyAskingCallersSee)
	return json.Marshal(document)
}

func envelopeEvents(stored []byte) ([]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(stored, &fields); err != nil || len(fields) != 1 {
		return nil, false
	}
	var events []json.RawMessage
	if err := json.Unmarshal(fields["events"], &events); err != nil || events == nil {
		return nil, false
	}
	for _, event := range events {
		if !bytes.HasPrefix(bytes.TrimSpace(event), []byte(`"`)) {
			return nil, false
		}
	}
	return events, true
}

func stripStreamedLine(line string) string {
	body, isData := streamedLineBody(line)
	if !isData {
		return line
	}
	document, err := decodeJSONDocument([]byte(body))
	if err != nil {
		return line
	}
	if _, isObject := document.(map[string]any); !isObject {
		return line
	}
	if !dropFields(document, fieldsOnlyAskingCallersSee) {
		return line
	}
	stripped, err := json.Marshal(document)
	if err != nil {
		return line
	}
	return DataPrefix + string(stripped)
}

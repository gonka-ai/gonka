package devshard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
)

const (
	maxPromptDepth      = 32
	maxPromptContainers = 4096
	legacyPromptDepth   = 10000
)

var (
	ErrPromptShape = errors.New("prompt JSON shape limit exceeded")
	errPromptJSON  = errors.New("invalid prompt JSON")
)

type promptObject struct {
	values map[string]int
	end    int
}

type promptJSON struct {
	data          []byte
	start         int
	objects       map[int]promptObject
	containers    int
	maxDepth      int
	maxContainers int
}

func readPromptJSON(data []byte, maxDepth, maxContainers int) (promptJSON, error) {
	prompt := promptJSON{data: data, maxDepth: maxDepth, maxContainers: maxContainers}
	prompt.start = prompt.skipSpace(0)
	end, err := prompt.walk(prompt.start, 0)
	if err != nil {
		return promptJSON{}, fmt.Errorf("canonicalize json: %w", err)
	}
	if prompt.skipSpace(end) != len(data) {
		return promptJSON{}, fmt.Errorf("canonicalize json: %w", errPromptJSON)
	}
	return prompt, nil
}

func (p *promptJSON) writeCanonical(out io.Writer) error {
	emitter := promptEmitter{out: out}
	emitter.encoder = json.NewEncoder(&emitter.scalar)
	emitter.encoder.SetEscapeHTML(false)
	_, err := p.emit(&emitter, p.start)
	return err
}

func (p *promptJSON) tokenLimit() *uint64 {
	object := p.objects[p.start]
	for _, field := range [...]string{"max_tokens", "max_completion_tokens"} {
		pos, ok := object.values[field]
		if !ok {
			continue
		}
		switch token := p.data[pos]; {
		case token == '-' || token >= '0' && token <= '9':
			var value float64
			if json.Unmarshal(p.data[pos:p.literalEnd(pos)], &value) == nil {
				limit := uint64(int(value))
				return &limit
			}
		}
	}
	return nil
}

func (p *promptJSON) skipSpace(pos int) int {
	for pos < len(p.data) {
		switch p.data[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func (p *promptJSON) take(pos int, token byte) (int, bool) {
	pos = p.skipSpace(pos)
	if pos == len(p.data) || p.data[pos] != token {
		return pos, false
	}
	return pos + 1, true
}

func (p *promptJSON) walk(pos, depth int) (int, error) {
	if pos == len(p.data) {
		return 0, errPromptJSON
	}
	switch token := p.data[pos]; token {
	case '{', '[':
		depth++
		if depth > p.maxDepth {
			return 0, fmt.Errorf("%w: depth exceeds %d", ErrPromptShape, p.maxDepth)
		}
		p.containers++
		if p.containers > p.maxContainers {
			return 0, fmt.Errorf("%w: object and array count exceeds %d", ErrPromptShape, p.maxContainers)
		}
		if token == '{' {
			return p.walkObject(pos, depth)
		}
		return p.walkArray(pos, depth)
	case '"':
		end, err := p.stringEnd(pos)
		if err != nil {
			return 0, err
		}
		if !json.Valid(p.data[pos:end]) {
			return 0, errPromptJSON
		}
		return end, nil
	default:
		end := p.literalEnd(pos)
		literal := p.data[pos:end]
		switch string(literal) {
		case "null", "true", "false":
			return end, nil
		}
		var number float64
		if err := json.Unmarshal(literal, &number); err != nil {
			return 0, err
		}
		return end, nil
	}
}

func (p *promptJSON) walkObject(start, depth int) (int, error) {
	pos, done := p.take(start+1, '}')
	if done {
		return pos, nil
	}
	values := make(map[string]int)
	for {
		if pos == len(p.data) || p.data[pos] != '"' {
			return 0, errPromptJSON
		}
		end, err := p.stringEnd(pos)
		if err != nil {
			return 0, err
		}
		var key string
		if err := json.Unmarshal(p.data[pos:end], &key); err != nil {
			return 0, err
		}
		var colon bool
		pos, colon = p.take(end, ':')
		if !colon {
			return 0, errPromptJSON
		}
		pos = p.skipSpace(pos)
		values[key] = pos
		pos, err = p.walk(pos, depth)
		if err != nil {
			return 0, err
		}
		if end, done := p.take(pos, '}'); done {
			if p.objects == nil {
				p.objects = make(map[int]promptObject)
			}
			p.objects[start] = promptObject{values: values, end: end}
			return end, nil
		}
		var comma bool
		pos, comma = p.take(pos, ',')
		if !comma {
			return 0, errPromptJSON
		}
		pos = p.skipSpace(pos)
	}
}

func (p *promptJSON) walkArray(start, depth int) (int, error) {
	pos, done := p.take(start+1, ']')
	if done {
		return pos, nil
	}
	for {
		end, err := p.walk(pos, depth)
		if err != nil {
			return 0, err
		}
		if end, done := p.take(end, ']'); done {
			return end, nil
		}
		var comma bool
		pos, comma = p.take(end, ',')
		if !comma {
			return 0, errPromptJSON
		}
		pos = p.skipSpace(pos)
	}
}

func (p *promptJSON) stringEnd(pos int) (int, error) {
	for pos++; pos < len(p.data); pos++ {
		switch p.data[pos] {
		case '\\':
			pos++
		case '"':
			return pos + 1, nil
		}
	}
	return 0, errPromptJSON
}

func (p *promptJSON) literalEnd(pos int) int {
	for ; pos < len(p.data); pos++ {
		switch p.data[pos] {
		case ' ', '\t', '\r', '\n', ',', '}', ']':
			return pos
		}
	}
	return pos
}

type promptEmitter struct {
	out     io.Writer
	scalar  bytes.Buffer
	encoder *json.Encoder
}

func (e *promptEmitter) write(token string) error {
	_, err := io.WriteString(e.out, token)
	return err
}

func (e *promptEmitter) encode(value any) error {
	e.scalar.Reset()
	if err := e.encoder.Encode(value); err != nil {
		return err
	}
	_, err := e.out.Write(e.scalar.Bytes()[:e.scalar.Len()-1])
	return err
}

func (p *promptJSON) emit(e *promptEmitter, pos int) (int, error) {
	switch p.data[pos] {
	case '{':
		object, ok := p.objects[pos]
		if !ok {
			end, _ := p.take(pos+1, '}')
			return end, e.write("{}")
		}
		return object.end, p.emitObject(e, object)
	case '[':
		return p.emitArray(e, pos)
	case '"':
		end, _ := p.stringEnd(pos)
		var value string
		if err := json.Unmarshal(p.data[pos:end], &value); err != nil {
			return 0, err
		}
		return end, e.encode(value)
	default:
		end := p.literalEnd(pos)
		literal := p.data[pos:end]
		switch string(literal) {
		case "null", "true", "false":
			_, err := e.out.Write(literal)
			return end, err
		default:
			var value float64
			if err := json.Unmarshal(literal, &value); err != nil {
				return 0, err
			}
			return end, e.encode(value)
		}
	}
}

func (p *promptJSON) emitObject(e *promptEmitter, object promptObject) error {
	keys := make([]string, 0, len(object.values))
	for key := range object.values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if err := e.write("{"); err != nil {
		return err
	}
	for i, key := range keys {
		if i != 0 {
			if err := e.write(","); err != nil {
				return err
			}
		}
		if err := e.encode(key); err != nil {
			return err
		}
		if err := e.write(":"); err != nil {
			return err
		}
		if _, err := p.emit(e, object.values[key]); err != nil {
			return err
		}
	}
	return e.write("}")
}

func (p *promptJSON) emitArray(e *promptEmitter, start int) (int, error) {
	if err := e.write("["); err != nil {
		return 0, err
	}
	pos, done := p.take(start+1, ']')
	for !done {
		end, err := p.emit(e, pos)
		if err != nil {
			return 0, err
		}
		pos, done = p.take(end, ']')
		if !done {
			if err := e.write(","); err != nil {
				return 0, err
			}
			pos = p.skipSpace(pos + 1)
		}
	}
	return pos, e.write("]")
}

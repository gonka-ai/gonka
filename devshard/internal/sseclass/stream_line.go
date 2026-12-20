package sseclass

import (
	"bytes"
	"unicode/utf8"
)

// streamStringKeep is how many raw bytes of a JSON string are copied into the
// stand-in. Classification only cares that a string is empty or not, and the
// keys and short values that decide the class are shorter than this.
const streamStringKeep = 64

// streamStructCap bounds the reduced line, counting bytes outside string
// values. Past this Fold classifies the stand-in "data: x", which is not a
// content token. The full line can still be one when its structure alone
// exceeds the cap (many small keys, no long string). A role-only line with
// one long string stays small. The residual is in
// docs/sse-event-token-classification.md.
const streamStructCap = 64 << 10

const (
	stPrefix byte = iota
	stPayload
	stDone
	stJSON
	stCopyStr
	stSkipStr
	stDrop
)

// StreamLine reduces one SSE line as its bytes arrive, then classifies the
// stand-in with FoldLine. The stand-in keeps the line's structure and drops
// the tail of long strings, so a newline-free line past the scan cap matches
// the verifier without retaining the line. Fold combines the line with the
// class of earlier lines in the same event.
type StreamLine struct {
	out     []byte
	structN int
	state   byte
	force   bool

	pre   int
	sawWS bool
	doneN int

	strBody int
	strGot  int
	escape  bool
	uLeft   int
	lastWS  bool
}

// Reset clears the reducer for another line and keeps its buffer.
func (s *StreamLine) Reset() {
	out := s.out[:0]
	*s = StreamLine{}
	s.out = out
}

// Write consumes the next bytes of the line, without its terminator.
func (s *StreamLine) Write(p []byte) {
	for len(p) > 0 && s.state != stDrop {
		switch s.state {
		case stPrefix:
			p = s.feedPrefix(p)
		case stPayload:
			p = s.feedPayload(p)
		case stDone:
			p = s.feedDone(p)
		case stJSON:
			p = s.feedJSON(p)
		case stCopyStr:
			p = s.copyString(p)
		case stSkipStr:
			p = s.skipString(p)
		default:
			return
		}
	}
}

// Fold classifies the bytes written so far, folded into prev.
func (s *StreamLine) Fold(prev LineFold) LineFold {
	if s.force {
		return FoldLine(prev, []byte("data: x"))
	}
	switch s.state {
	case stPrefix, stDrop:
		return prev
	case stPayload:
		if s.sawWS {
			return FoldLine(prev, []byte("data: x"))
		}
		return FoldLine(prev, DataPrefix)
	case stDone:
		if s.doneN == len(doneToken) {
			return FoldLine(prev, []byte("data: [DONE]"))
		}
		return FoldLine(prev, []byte("data: x"))
	default:
		return FoldLine(prev, s.out)
	}
}

func (s *StreamLine) feedPrefix(p []byte) []byte {
	for len(p) > 0 {
		if s.pre < len(DataPrefix) && p[0] == DataPrefix[s.pre] {
			s.pre++
			p = p[1:]
			if s.pre == len(DataPrefix) {
				s.state = stPayload
				return p
			}
			continue
		}
		s.state = stDrop
		return nil
	}
	return nil
}

func (s *StreamLine) feedPayload(p []byte) []byte {
	for len(p) > 0 {
		b := p[0]
		if b == ' ' || b == '\t' || b == '\n' || b == '\r' {
			s.sawWS = true
			p = p[1:]
			continue
		}
		if b == '{' {
			if !s.appendStruct([]byte("data: {")) {
				return nil
			}
			s.state = stJSON
			return p[1:]
		}
		if !s.sawWS && b == '[' {
			s.state = stDone
			return p
		}
		s.forceContent()
		return nil
	}
	return nil
}

func (s *StreamLine) feedDone(p []byte) []byte {
	for len(p) > 0 {
		if s.doneN < len(doneToken) {
			if p[0] != doneToken[s.doneN] {
				s.forceContent()
				return nil
			}
			s.doneN++
			p = p[1:]
			continue
		}
		s.forceContent()
		return nil
	}
	return nil
}

func (s *StreamLine) feedJSON(p []byte) []byte {
	for len(p) > 0 {
		b := p[0]
		if b == '"' {
			if !s.appendStruct([]byte{'"'}) {
				return nil
			}
			s.strBody = len(s.out)
			s.strGot = 0
			s.escape = false
			s.uLeft = 0
			s.lastWS = false
			s.state = stCopyStr
			return p[1:]
		}
		if b == ' ' || b == '\t' || b == '\n' || b == '\r' {
			if !s.lastWS {
				if !s.appendStruct([]byte{' '}) {
					return nil
				}
				s.lastWS = true
			}
			p = p[1:]
			continue
		}
		s.lastWS = false
		if !s.appendStruct([]byte{b}) {
			return nil
		}
		p = p[1:]
	}
	return nil
}

func (s *StreamLine) copyString(p []byte) []byte {
	for len(p) > 0 {
		b := p[0]
		if s.uLeft > 0 {
			s.out = append(s.out, b)
			s.strGot++
			s.uLeft--
			p = p[1:]
			if s.uLeft == 0 && s.strGot >= streamStringKeep {
				s.beginSkip()
				return p
			}
			continue
		}
		if s.escape {
			s.escape = false
			s.out = append(s.out, b)
			s.strGot++
			p = p[1:]
			if b == 'u' {
				s.uLeft = 4
				continue
			}
			if s.strGot >= streamStringKeep {
				s.beginSkip()
				return p
			}
			continue
		}
		if b == '"' {
			if !s.appendStruct([]byte{'"'}) {
				return nil
			}
			s.state = stJSON
			return p[1:]
		}
		if b == '\\' {
			if s.strGot >= streamStringKeep {
				s.beginSkip()
				return p
			}
			s.escape = true
			s.out = append(s.out, b)
			s.strGot++
			p = p[1:]
			continue
		}
		if s.strGot >= streamStringKeep {
			s.beginSkip()
			return p
		}
		s.out = append(s.out, b)
		s.strGot++
		p = p[1:]
	}
	return nil
}

func (s *StreamLine) beginSkip() {
	b := s.out[s.strBody:]
	for len(b) > 0 && !utf8.FullRune(b) {
		b = b[:len(b)-1]
	}
	s.out = s.out[:s.strBody+len(b)]
	s.escape = false
	s.uLeft = 0
	s.state = stSkipStr
}

func (s *StreamLine) skipString(p []byte) []byte {
	for len(p) > 0 {
		if s.uLeft > 0 {
			p = p[1:]
			s.uLeft--
			continue
		}
		if s.escape {
			b := p[0]
			p = p[1:]
			s.escape = false
			if b == 'u' {
				s.uLeft = 4
			}
			continue
		}
		q := bytes.IndexByte(p, '"')
		bs := bytes.IndexByte(p, '\\')
		cut := len(p)
		if q >= 0 {
			cut = q
		}
		if bs >= 0 && bs < cut {
			cut = bs
		}
		if cut == len(p) {
			return nil
		}
		if p[cut] == '\\' {
			s.escape = true
			p = p[cut+1:]
			continue
		}
		if !s.appendStruct([]byte{'"'}) {
			return nil
		}
		s.state = stJSON
		return p[cut+1:]
	}
	return nil
}

func (s *StreamLine) appendStruct(b []byte) bool {
	if s.structN+len(b) > streamStructCap {
		s.forceContent()
		return false
	}
	s.out = append(s.out, b...)
	s.structN += len(b)
	return true
}

func (s *StreamLine) forceContent() {
	s.force = true
	s.state = stDrop
}

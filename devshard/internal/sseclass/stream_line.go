package sseclass

import (
	"bytes"
	"unicode/utf8"
)

type lineState byte

const (
	streamStringKeep    = 64
	streamStructCap     = 64 << 10
	unicodeEscapeDigits = 4
	streamIgnoreLine    = "data: x"
	streamDoneLine      = "data: [DONE]"
	streamObjectStart   = "data: {"

	lineStatePrefix        lineState = 0
	lineStateOptionalSpace lineState = 1
	lineStatePayload       lineState = 2
	lineStateDone          lineState = 3
	lineStateJSON          lineState = 4
	lineStateCopyString    lineState = 5
	lineStateSkipString    lineState = 6
	lineStateDropped       lineState = 7
)

// StreamLine reduces one SSE line as its bytes arrive, then classifies the stand-in with FoldLine.
type StreamLine struct {
	standIn        []byte
	structureBytes int
	state          lineState
	forcedIgnore   bool

	prefixMatched int
	sawWhitespace bool
	doneMatched   int

	stringStart       int
	stringBytesCopied int
	inEscape          bool
	unicodeDigitsLeft int
	lastWasWhitespace bool
}

// Reset clears the reducer for another line and keeps its buffer.
func (s *StreamLine) Reset() {
	standIn := s.standIn[:0]
	*s = StreamLine{}
	s.standIn = standIn
}

// Write consumes the next bytes of the line, without its terminator.
func (s *StreamLine) Write(chunk []byte) {
	for len(chunk) > 0 && s.state != lineStateDropped {
		switch s.state {
		case lineStatePrefix:
			chunk = s.feedPrefix(chunk)
		case lineStateOptionalSpace:
			chunk = s.feedOptionalSpace(chunk)
		case lineStatePayload:
			chunk = s.feedPayload(chunk)
		case lineStateDone:
			chunk = s.feedDone(chunk)
		case lineStateJSON:
			chunk = s.feedJSON(chunk)
		case lineStateCopyString:
			chunk = s.copyString(chunk)
		case lineStateSkipString:
			chunk = s.skipString(chunk)
		default:
			return
		}
	}
}

// Fold classifies the bytes written so far, folded into prev.
func (s *StreamLine) Fold(prev LineFold) LineFold {
	if s.forcedIgnore {
		return FoldLine(prev, []byte(streamIgnoreLine))
	}
	switch s.state {
	case lineStatePrefix, lineStateDropped:
		return prev
	case lineStateOptionalSpace:
		return FoldLine(prev, DataPrefix)
	case lineStatePayload:
		if s.sawWhitespace {
			return FoldLine(prev, []byte(streamIgnoreLine))
		}
		return FoldLine(prev, DataPrefix)
	case lineStateDone:
		if s.doneMatched == len(DoneToken) {
			return FoldLine(prev, []byte(streamDoneLine))
		}
		return FoldLine(prev, []byte(streamIgnoreLine))
	default:
		return FoldLine(prev, s.standIn)
	}
}

func (s *StreamLine) feedPrefix(chunk []byte) []byte {
	for len(chunk) > 0 {
		if s.prefixMatched < len(DataField) && chunk[0] == DataField[s.prefixMatched] {
			s.prefixMatched++
			chunk = chunk[1:]
			if s.prefixMatched == len(DataField) {
				s.state = lineStateOptionalSpace
				return chunk
			}
			continue
		}
		s.state = lineStateDropped
		return nil
	}
	return nil
}

func (s *StreamLine) feedOptionalSpace(chunk []byte) []byte {
	if len(chunk) == 0 {
		return nil
	}
	if chunk[0] == ' ' {
		chunk = chunk[1:]
	}
	s.state = lineStatePayload
	return chunk
}

func (s *StreamLine) feedPayload(chunk []byte) []byte {
	for len(chunk) > 0 {
		next := chunk[0]
		if next == ' ' || next == '\t' || next == '\n' || next == '\r' {
			s.sawWhitespace = true
			chunk = chunk[1:]
			continue
		}
		if next == '{' {
			if !s.appendStructure([]byte(streamObjectStart)) {
				return nil
			}
			s.state = lineStateJSON
			return chunk[1:]
		}
		if !s.sawWhitespace && next == '[' {
			s.state = lineStateDone
			return chunk
		}
		s.forceIgnore()
		return nil
	}
	return nil
}

func (s *StreamLine) feedDone(chunk []byte) []byte {
	for len(chunk) > 0 {
		if s.doneMatched < len(DoneToken) {
			if chunk[0] != DoneToken[s.doneMatched] {
				s.forceIgnore()
				return nil
			}
			s.doneMatched++
			chunk = chunk[1:]
			continue
		}
		s.forceIgnore()
		return nil
	}
	return nil
}

func (s *StreamLine) feedJSON(chunk []byte) []byte {
	for len(chunk) > 0 {
		next := chunk[0]
		if next == '"' {
			if !s.appendStructure([]byte{'"'}) {
				return nil
			}
			s.stringStart = len(s.standIn)
			s.stringBytesCopied = 0
			s.inEscape = false
			s.unicodeDigitsLeft = 0
			s.lastWasWhitespace = false
			s.state = lineStateCopyString
			return chunk[1:]
		}
		if next == ' ' || next == '\t' || next == '\n' || next == '\r' {
			if !s.lastWasWhitespace {
				if !s.appendStructure([]byte{' '}) {
					return nil
				}
				s.lastWasWhitespace = true
			}
			chunk = chunk[1:]
			continue
		}
		s.lastWasWhitespace = false
		if !s.appendStructure([]byte{next}) {
			return nil
		}
		chunk = chunk[1:]
	}
	return nil
}

func (s *StreamLine) copyString(chunk []byte) []byte {
	for len(chunk) > 0 {
		next := chunk[0]
		if s.unicodeDigitsLeft > 0 {
			s.standIn = append(s.standIn, next)
			s.stringBytesCopied++
			s.unicodeDigitsLeft--
			chunk = chunk[1:]
			if s.unicodeDigitsLeft == 0 && s.stringBytesCopied >= streamStringKeep {
				s.beginSkip()
				return chunk
			}
			continue
		}
		if s.inEscape {
			s.inEscape = false
			s.standIn = append(s.standIn, next)
			s.stringBytesCopied++
			chunk = chunk[1:]
			if next == 'u' {
				s.unicodeDigitsLeft = unicodeEscapeDigits
				continue
			}
			if s.stringBytesCopied >= streamStringKeep {
				s.beginSkip()
				return chunk
			}
			continue
		}
		if next == '"' {
			if !s.appendStructure([]byte{'"'}) {
				return nil
			}
			s.state = lineStateJSON
			return chunk[1:]
		}
		if next == '\\' {
			if s.stringBytesCopied >= streamStringKeep {
				s.beginSkip()
				return chunk
			}
			s.inEscape = true
			s.standIn = append(s.standIn, next)
			s.stringBytesCopied++
			chunk = chunk[1:]
			continue
		}
		if s.stringBytesCopied >= streamStringKeep {
			s.beginSkip()
			return chunk
		}
		s.standIn = append(s.standIn, next)
		s.stringBytesCopied++
		chunk = chunk[1:]
	}
	return nil
}

func (s *StreamLine) beginSkip() {
	tail := s.standIn[s.stringStart:]
	for len(tail) > 0 && !utf8.FullRune(tail) {
		tail = tail[:len(tail)-1]
	}
	s.standIn = s.standIn[:s.stringStart+len(tail)]
	s.inEscape = false
	s.unicodeDigitsLeft = 0
	s.state = lineStateSkipString
}

func (s *StreamLine) skipString(chunk []byte) []byte {
	for len(chunk) > 0 {
		if s.unicodeDigitsLeft > 0 {
			chunk = chunk[1:]
			s.unicodeDigitsLeft--
			continue
		}
		if s.inEscape {
			next := chunk[0]
			chunk = chunk[1:]
			s.inEscape = false
			if next == 'u' {
				s.unicodeDigitsLeft = unicodeEscapeDigits
			}
			continue
		}
		quoteAt := bytes.IndexByte(chunk, '"')
		backslashAt := bytes.IndexByte(chunk, '\\')
		cutAt := len(chunk)
		if quoteAt >= 0 {
			cutAt = quoteAt
		}
		if backslashAt >= 0 && backslashAt < cutAt {
			cutAt = backslashAt
		}
		if cutAt == len(chunk) {
			return nil
		}
		if chunk[cutAt] == '\\' {
			s.inEscape = true
			chunk = chunk[cutAt+1:]
			continue
		}
		if !s.appendStructure([]byte{'"'}) {
			return nil
		}
		s.state = lineStateJSON
		return chunk[cutAt+1:]
	}
	return nil
}

func (s *StreamLine) appendStructure(part []byte) bool {
	if s.structureBytes+len(part) > streamStructCap {
		s.forceIgnore()
		return false
	}
	s.standIn = append(s.standIn, part...)
	s.structureBytes += len(part)
	return true
}

func (s *StreamLine) forceIgnore() {
	s.forcedIgnore = true
	s.state = lineStateDropped
}

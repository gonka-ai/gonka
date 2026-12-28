package sseclass

import "common/ssedata"

// Kind is the schedule class of one finished SSE event.
type Kind int

// Ignore, Content, Terminal, Protocol, and Finish are the classes Classify assigns to a finished event.
const (
	Ignore Kind = iota
	Content
	Terminal
	Protocol
	Finish
)

// DataPrefix is the "data: " form this stack writes; DataField, EventField, IDField, RetryField, CommentPrefix, and DoneToken are the SSE field names and the exact terminator payload. Classify accepts a data line with or without one space after the colon.
var (
	DataPrefix    = []byte(ssedata.DataPrefix)
	DataField     = []byte(ssedata.DataField)
	EventField    = []byte(ssedata.EventField)
	IDField       = []byte(ssedata.IDField)
	RetryField    = []byte(ssedata.RetryField)
	CommentPrefix = []byte(ssedata.CommentPrefix)
	DoneToken     = []byte(ssedata.DoneMarker)

	devshardPrefix    = []byte("devshard_")
	unicodeEscape     = []byte(`\u`)
	jsonNullBytes     = []byte("null")
	jsonEmptyStrBytes = []byte(`""`)
	jsonFalseBytes    = []byte("false")
	receiptField      = "devshard_receipt"
	metaField         = "devshard_meta"
	errorObject       = "error"

	nonFiniteJSONLiterals = [][]byte{[]byte("-Infinity"), []byte("Infinity"), []byte("NaN")}
)

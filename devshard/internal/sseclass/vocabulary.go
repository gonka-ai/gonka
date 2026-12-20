package sseclass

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

// DataPrefix is the "data: " form this stack writes; Classify accepts a data line with or without one space after the colon.
var (
	DataPrefix = []byte("data: ")
	dataField  = []byte("data:")

	doneToken         = []byte("[DONE]")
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

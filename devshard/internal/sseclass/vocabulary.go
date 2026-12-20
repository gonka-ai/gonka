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

// DataPrefix is the "data: " prefix FoldLine requires; the other strings are the tokens and JSON spellings Classify matches.
var (
	DataPrefix = []byte("data: ")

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

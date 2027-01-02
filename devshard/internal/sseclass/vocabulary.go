package sseclass

import "common/ssedata"

type Kind int

const (
	Ignore Kind = iota
	Content
	Terminal
	Protocol
	Finish
)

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

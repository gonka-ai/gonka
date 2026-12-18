// Package timeoutclaim holds the choice between an error-miss claim and a timeout vote, the Finish a claim carries, and the timeout vote's payload. See README.md.
package timeoutclaim

import (
	"common/completionapi"

	"devshard/host"
)

// NoSibling is host.NoSibling, the sibling a claim that needs none names.
const NoSibling = host.NoSibling

// SiblingSource reports whether another nonce served the prompt a nonce's host refused; *user.Session satisfies it.
type SiblingSource interface {
	ServedSibling(inferenceID, siblingID uint64) bool
}

// FinishSource yields the Finish transaction a session has queued for a nonce; *user.Session satisfies it.
type FinishSource interface {
	FinishTxFor(inferenceID uint64) []byte
}

// FinishTx is the Finish an error-miss claim carries: the one the host's reply carried when there is one, otherwise the one queued in the session.
func FinishTx(replyFinishTx []byte, nonce uint64, queued FinishSource) []byte {
	if len(replyFinishTx) > 0 || queued == nil {
		return replyFinishTx
	}
	return queued.FinishTxFor(nonce)
}

// ClaimsMiss reports whether finishTx makes the nonce an error-miss claim rather than a timeout vote: a non-empty Finish does.
func ClaimsMiss(finishTx []byte) bool {
	return len(finishTx) > 0
}

// ClaimSibling returns the sibling an error-miss claim names and whether the claim may be made: a claim over an unbilled client fault needs a sibling that served the prompt. See README.md.
func ClaimSibling(nonce uint64, finishTx, responsePayload []byte, siblings []uint64, served SiblingSource) (uint64, bool) {
	finish := host.DecodeFinishTx(finishTx)
	if finish == nil || !completionapi.IsUnbilledClientFault(responsePayload, finish.InputTokens, finish.OutputTokens) {
		return NoSibling, true
	}
	for _, sibling := range siblings {
		if sibling != nonce && served.ServedSibling(nonce, sibling) {
			return sibling, true
		}
	}
	return NoSibling, false
}

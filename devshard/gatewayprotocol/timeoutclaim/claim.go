// Package timeoutclaim holds the choice between an error-miss claim and a timeout vote, the Finish a claim carries, and the timeout vote's payload. See README.md.
package timeoutclaim

type FinishSource interface {
	FinishTxFor(inferenceID uint64) []byte
}

func FinishTx(replyFinishTx []byte, nonce uint64, queued FinishSource) []byte {
	if len(replyFinishTx) > 0 || queued == nil {
		return replyFinishTx
	}
	return queued.FinishTxFor(nonce)
}

// See devshard/docs/gateway-protocol-library.md, "Miss claim or timeout vote".
func ClaimsMiss(finishTx []byte) bool {
	return len(finishTx) > 0
}

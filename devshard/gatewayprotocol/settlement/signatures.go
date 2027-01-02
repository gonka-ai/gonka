package settlement

import "fmt"

const (
	quorumNumerator   = 2
	quorumDenominator = 3
)

type SignatureSource interface {
	SettlementSignatures(nonce uint64) (map[uint32][]byte, error)
	SignaturesAt(nonce uint64) map[uint32][]byte
}

type Signatures struct {
	BySlot    map[uint32][]byte
	Shortfall error
}

func quorum(slotCount int) int {
	return quorumNumerator*slotCount/quorumDenominator + 1
}

// ChooseSignatures: see README.md, "What it owns".
// See devshard/docs/gateway-protocol-library.md, "Choosing signatures".
func ChooseSignatures(source SignatureSource, nonce uint64, slotCount int) (Signatures, error) {
	checked, shortfall := source.SettlementSignatures(nonce)
	if shortfall == nil {
		return Signatures{BySlot: checked}, nil
	}
	held := source.SignaturesAt(nonce)
	if len(held) < quorum(slotCount) {
		return Signatures{}, fmt.Errorf("%d of %d slots signed, %d needed: %w", len(held), slotCount, quorum(slotCount), shortfall)
	}
	return Signatures{BySlot: held, Shortfall: shortfall}, nil
}

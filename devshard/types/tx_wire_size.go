package types

const (
	PeerRequestWireLimit   = 10 << 20
	PeerWireFramingReserve = 64 << 10
)

func TxListEntryWireBytes(size int) int {
	return max(5, (size+2)/3*4+3)
}

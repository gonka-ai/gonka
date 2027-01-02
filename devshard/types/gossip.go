package types

type GossipSig struct {
	Nonce     uint64
	StateHash []byte
	Sig       []byte
	SlotID    uint32
}

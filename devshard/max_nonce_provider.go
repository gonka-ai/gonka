package devshard

// See docs/engine-contract.md, "Chain limits and availability".
type MaxNonceProvider interface {
	MaxNonce() uint32
}

type StaticMaxNonce uint32

func (s StaticMaxNonce) MaxNonce() uint32 { return uint32(s) }

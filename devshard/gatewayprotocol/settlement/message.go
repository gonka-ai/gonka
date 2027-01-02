// Package settlement holds the settle message the gateway posts, the slot order of its lists, the signatures it posts and the settlement root. See README.md.
package settlement

// See devshard/docs/gateway-protocol-library.md, "Settlement message and file".
type Message struct {
	EscrowID       uint64
	StateRoot      []byte
	Nonce          uint64
	RestHash       []byte
	HostStats      []HostStat
	SlotSignatures []SlotSignature
	Fees           uint64
	Version        string
}

type HostStat struct {
	SlotID               uint32
	Missed               uint32
	Invalid              uint32
	Cost                 uint64
	RequiredValidations  uint32
	CompletedValidations uint32
	Validated            uint32
	Finished             uint32
	Assigned             uint64
}

type SlotSignature struct {
	SlotID    uint32
	Signature []byte
}

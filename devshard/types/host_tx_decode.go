package types

import "google.golang.org/protobuf/proto"

const MaxHostTxBytes = 2 << 10

func UnmarshalHostTx(b []byte, tx *DevshardTx) error {
	return proto.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(b, tx)
}

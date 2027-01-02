package types

import (
	"encoding/binary"
	"math/bits"
)

// See README.md, "Session group".
const MaxGroupSize = 128

type Bitmap128 [2]uint64

func (b *Bitmap128) Set(bit uint32) {
	if bit >= MaxGroupSize {
		return
	}
	b[bit/64] |= 1 << (bit % 64)
}

func (b Bitmap128) IsSet(bit uint32) bool {
	if bit >= MaxGroupSize {
		return false
	}
	return (b[bit/64]>>(bit%64))&1 == 1
}

func (b Bitmap128) Bytes() []byte {
	buf := make([]byte, 16)
	binary.LittleEndian.PutUint64(buf[:8], b[0])
	binary.LittleEndian.PutUint64(buf[8:], b[1])
	return buf
}

func (b Bitmap128) Count() uint32 {
	return uint32(bits.OnesCount64(b[0]) + bits.OnesCount64(b[1]))
}

func (b Bitmap128) SetBits() []uint32 {
	var out []uint32
	for w := 0; w < 2; w++ {
		word := b[w]
		base := uint32(w * 64)
		for word != 0 {
			tz := bits.TrailingZeros64(word)
			out = append(out, base+uint32(tz))
			word &= word - 1
		}
	}
	return out
}

func Bitmap128FromBytes(data []byte) Bitmap128 {
	var b Bitmap128
	if len(data) >= 16 {
		b[0] = binary.LittleEndian.Uint64(data[:8])
		b[1] = binary.LittleEndian.Uint64(data[8:])
	}
	return b
}

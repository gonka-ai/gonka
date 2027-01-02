package transport

import (
	"errors"
	"strconv"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"devshard/types"
)

// See devshard/docs/transport-streams.md, "Size caps".
const MaxHostRequestBytes = types.PeerRequestWireLimit

const envelopeBytes = 2 << 10

const promptField protowire.Number = 4

var ErrHostRequestTooLarge = errors.New("host request too large")

func base64Bytes(n int) int {
	return (n + 2) / 3 * 4
}

func PromptWireBytes(promptBytes int) int {
	return protowire.SizeTag(promptField) + protowire.SizeBytes(promptBytes) + envelopeBytes
}

func DiffContentWireBudget(nonce uint64, promptBytes int) int {
	room := MaxHostRequestBytes - types.PeerWireFramingReserve - PromptWireBytes(promptBytes)
	if room <= 0 {
		return 0
	}
	return max(0, room/4*3-protowire.SizeTag(1)-protowire.SizeVarint(nonce))
}

func DiffsExceedWireBytes(diffs []types.Diff, limit int) bool {
	total := 0
	for _, diff := range diffs {
		if total += diffWireBytes(diff); total > limit {
			return true
		}
	}
	return false
}

func diffWireBytes(diff types.Diff) int {
	content := proto.Size(&types.DiffContent{Nonce: diff.Nonce, Txs: diff.Txs})
	size := len(`{"nonce":,"txs":,"user_sig":},`) + len(strconv.FormatUint(diff.Nonce, 10)) +
		jsonBytesField(content) + jsonBytesField(len(diff.UserSig))
	if len(diff.PostStateRoot) > 0 {
		size += len(`,"post_state_root":`) + jsonBytesField(len(diff.PostStateRoot))
	}
	return size
}

func jsonBytesField(n int) int {
	if n == 0 {
		return len("null")
	}
	return base64Bytes(n) + len(`""`)
}

func DiffsWithinWireBytes(diffs []types.Diff, limit int) int {
	total := 0
	for index, diff := range diffs {
		if total += diffWireBytes(diff); total > limit {
			return max(index, 1)
		}
	}
	return len(diffs)
}

func InferenceRequestFits(promptBytes int, diffs []types.Diff) bool {
	room := MaxHostRequestBytes - PromptWireBytes(promptBytes)
	if room < 0 {
		return false
	}
	return !DiffsExceedWireBytes(diffs, room)
}

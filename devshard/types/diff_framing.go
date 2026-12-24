package types

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// maxDiffContentDepth sits above DiffContent, DevshardTx, the tx message,
// and one nested vote. A deeper blob fails the check.
const maxDiffContentDepth = 8

const (
	MaxTxListSize  = 128
	maxDiffTxs     = 1 << 16
	maxDiffEntries = 1 << 20
)

var (
	diffContentDesc         protoreflect.MessageDescriptor
	devshardTxDesc          protoreflect.MessageDescriptor
	timeoutInferenceDesc    protoreflect.MessageDescriptor
	errorMissDesc           protoreflect.MessageDescriptor
	heartbeatDesc           protoreflect.MessageDescriptor
	usageChallengeVoteDesc  protoreflect.MessageDescriptor
	usageChallengeVotesDesc protoreflect.MessageDescriptor

	errDiffContentUTF8  = errors.New("diff content string field")
	errDiffContentDepth = errors.New("diff content nesting")
)

func init() {
	diffContentDesc = new(DiffContent).ProtoReflect().Descriptor()
	devshardTxDesc = new(DevshardTx).ProtoReflect().Descriptor()
	timeoutInferenceDesc = new(MsgTimeoutInference).ProtoReflect().Descriptor()
	errorMissDesc = new(MsgErrorMiss).ProtoReflect().Descriptor()
	heartbeatDesc = new(MsgHeartbeat).ProtoReflect().Descriptor()
	usageChallengeVoteDesc = new(MsgUsageChallengeVote).ProtoReflect().Descriptor()
	usageChallengeVotesDesc = new(MsgUsageChallengeVotes).ProtoReflect().Descriptor()
}

// CheckDiffContentFraming reports whether b is a well-framed DiffContent.
// It walks protowire tags and message fields. It does not allocate the
// transactions DecodeDiffWire builds. Empty b is valid.
func CheckDiffContentFraming(b []byte) error {
	var budget diffDecodeBudget
	return budget.walk(diffContentDesc, b, 0, nil)
}

func CheckDevshardTx(b []byte) error {
	var budget diffDecodeBudget
	return budget.walk(devshardTxDesc, b, 0, nil)
}

type diffDecodeBudget struct {
	txs     int
	entries int
}

type DiffTxBudget struct {
	used     diffDecodeBudget
	scratch  []byte
	wireLeft int
}

func NewDiffTxBudget(wireBytes int) DiffTxBudget {
	return DiffTxBudget{wireLeft: wireBytes}
}

func DiffTxWireBytes(tx *DevshardTx) int {
	return protowire.SizeTag(2) + protowire.SizeBytes(proto.Size(tx))
}

func (b *DiffTxBudget) TryAdd(tx *DevshardTx) (bool, error) {
	if b.used.txs >= maxDiffTxs {
		return false, nil
	}
	wireBytes := DiffTxWireBytes(tx)
	if wireBytes > b.wireLeft {
		return false, nil
	}
	data, err := proto.MarshalOptions{}.MarshalAppend(b.scratch[:0], tx)
	if err != nil {
		return false, err
	}
	b.scratch = data
	var cost diffDecodeBudget
	if err := cost.walk(devshardTxDesc, data, 1, nil); err != nil {
		return false, err
	}
	if b.used.entries+cost.entries > maxDiffEntries {
		return false, nil
	}
	b.used.txs += cost.txs
	b.used.entries += cost.entries
	b.wireLeft -= wireBytes
	return true, nil
}

type txDecodeBudget struct {
	votes       int
	syncEntries int
	usageVotes  int
	rpcFailures int
}

func (budget *diffDecodeBudget) walk(md protoreflect.MessageDescriptor, b []byte, depth int, tx *txDecodeBudget) error {
	if depth > maxDiffContentDepth {
		return errDiffContentDepth
	}
	if md == devshardTxDesc {
		budget.txs++
		if budget.txs > maxDiffTxs {
			return fmt.Errorf("%w: more than %d transactions in a diff", ErrDecodeLimit, maxDiffTxs)
		}
		tx = &txDecodeBudget{}
	}
	fields := md.Fields()
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		fd := fields.ByNumber(num)
		// proto.Unmarshal keeps a known field whose wire type does not match
		// as an unknown field. Consume it the same way, without walking it
		// as the declared message.
		if fd == nil || !diffFieldWireOK(fd, typ) {
			n = protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			b = b[n:]
			continue
		}
		switch fd.Kind() {
		case protoreflect.MessageKind:
			if tx != nil {
				if err := budget.countEntry(md, fd, tx); err != nil {
					return err
				}
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			if err := budget.walk(fd.Message(), v, depth+1, tx); err != nil {
				return err
			}
			b = b[m:]
		case protoreflect.StringKind:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			if !utf8.Valid(v) {
				return errDiffContentUTF8
			}
			b = b[m:]
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			b = b[n:]
		}
	}
	return nil
}

func (budget *diffDecodeBudget) countEntry(md protoreflect.MessageDescriptor, fd protoreflect.FieldDescriptor, tx *txDecodeBudget) error {
	switch {
	case (md == timeoutInferenceDesc || md == errorMissDesc) && fd.Name() == "votes":
		tx.votes++
		if tx.votes > MaxGroupSize {
			return fmt.Errorf("%w: more than %d votes in a transaction", ErrDecodeLimit, MaxGroupSize)
		}
	case md == heartbeatDesc && fd.Name() == "sync_vector":
		tx.syncEntries++
		if tx.syncEntries > MaxGroupSize {
			return fmt.Errorf("%w: more than %d sync entries in a transaction", ErrDecodeLimit, MaxGroupSize)
		}
	case md == usageChallengeVotesDesc && fd.Name() == "votes":
		tx.usageVotes++
		if tx.usageVotes > MaxGroupSize {
			return fmt.Errorf("%w: more than %d usage challenge votes in a transaction", ErrDecodeLimit, MaxGroupSize)
		}
	case (md == usageChallengeVoteDesc || md == usageChallengeVotesDesc) && fd.Name() == "rpc_failures":
		tx.rpcFailures++
		if tx.rpcFailures > MaxGroupSize {
			return fmt.Errorf("%w: more than %d RPC failures in a transaction", ErrDecodeLimit, MaxGroupSize)
		}
	default:
		return nil
	}
	budget.entries++
	if budget.entries > maxDiffEntries {
		return fmt.Errorf("%w: more than %d vote and sync entries in a diff", ErrDecodeLimit, maxDiffEntries)
	}
	return nil
}

func diffFieldWireOK(fd protoreflect.FieldDescriptor, typ protowire.Type) bool {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind, protoreflect.BytesKind, protoreflect.StringKind:
		return typ == protowire.BytesType
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return typ == protowire.Fixed32Type
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return typ == protowire.Fixed64Type
	default:
		if typ == protowire.VarintType {
			return true
		}
		return fd.IsList() && typ == protowire.BytesType
	}
}

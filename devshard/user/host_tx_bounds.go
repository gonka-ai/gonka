package user

import (
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"devshard/host"
	"devshard/types"
)

const maxHostTxBytes = types.MaxHostTxBytes

const maxDiffTxBytes = 3 << 20

func canonicalHostTx(tx *types.DevshardTx) *types.DevshardTx {
	if tx == nil || !hasUnknownFields(tx.ProtoReflect()) {
		return tx
	}
	clean := proto.Clone(tx).(*types.DevshardTx)
	clearUnknownFields(clean.ProtoReflect())
	return clean
}

func hasUnknownFields(m protoreflect.Message) bool {
	if len(m.GetUnknown()) > 0 {
		return true
	}
	found := false
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			list := v.List()
			for i := 0; i < list.Len(); i++ {
				if hasUnknownFields(list.Get(i).Message()) {
					found = true
					return false
				}
			}
		case fd.IsMap() && fd.MapValue().Message() != nil:
			v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
				if hasUnknownFields(mv.Message()) {
					found = true
				}
				return !found
			})
		case !fd.IsList() && !fd.IsMap() && fd.Message() != nil:
			found = hasUnknownFields(v.Message())
		}
		return !found
	})
	return found
}

func clearUnknownFields(m protoreflect.Message) {
	if len(m.GetUnknown()) > 0 {
		m.SetUnknown(nil)
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			list := v.List()
			for i := 0; i < list.Len(); i++ {
				clearUnknownFields(list.Get(i).Message())
			}
		case fd.IsMap() && fd.MapValue().Message() != nil:
			v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
				clearUnknownFields(mv.Message())
				return true
			})
		case !fd.IsList() && !fd.IsMap() && fd.Message() != nil:
			clearUnknownFields(v.Message())
		}
		return true
	})
}

func admissibleHostMempool(resp *host.HostResponse) *host.HostResponse {
	changed := false
	mempool := make([]*types.DevshardTx, 0, len(resp.Mempool))
	for _, tx := range resp.Mempool {
		clean := canonicalHostTx(tx)
		if clean != tx {
			changed = true
		}
		if clean != nil && proto.Size(clean) > maxHostTxBytes {
			changed = true
			continue
		}
		mempool = append(mempool, clean)
	}
	if !changed {
		return resp
	}
	out := *resp
	out.Mempool = mempool
	return &out
}

func (s *Session) boundPendingToDiffBudgetLocked(pending, extraTxs []*types.DevshardTx, includePinned []uint64, limit int) (kept, held []*types.DevshardTx, err error) {
	budget := limit
	for _, tx := range extraTxs {
		budget -= proto.Size(tx)
	}
	mandatory := requiredDiffTxs(pending, nil, includePinned, limit)
	total := 0
	for _, tx := range pending {
		size := proto.Size(tx)
		if _, required := mandatory[tx]; required {
			budget -= size
		} else {
			total += size
		}
	}
	if budget < 0 {
		return nil, nil, fmt.Errorf("mandatory diff transactions exceed %d bytes", limit)
	}
	if total <= budget {
		return pending, nil, nil
	}

	cut := false
	for _, tx := range pending {
		if _, ok := mandatory[tx]; ok {
			kept = append(kept, tx)
			continue
		}
		if s.invalidPendingValidation(tx) {
			continue
		}
		size := proto.Size(tx)
		if cut || size > budget {
			cut = true
			held = append(held, tx)
			continue
		}
		budget -= size
		kept = append(kept, tx)
	}
	return kept, held, nil
}

func deferTimeoutsForHeldEvidence(pending, extraTxs, held []*types.DevshardTx) ([]*types.DevshardTx, []*types.DevshardTx, []*types.DevshardTx) {
	if len(held) == 0 {
		return pending, extraTxs, held
	}
	heldEvidence := held
	deferTimeout := func(tx *types.DevshardTx) bool {
		timeout := tx.GetTimeoutInference()
		if timeout == nil || !slices.ContainsFunc(heldEvidence, func(tx *types.DevshardTx) bool {
			return isCompletionEvidenceFor(tx, timeout.InferenceId)
		}) {
			return false
		}
		held = append(held, tx)
		return true
	}
	pending = slices.DeleteFunc(pending, deferTimeout)
	extraTxs = slices.DeleteFunc(slices.Clone(extraTxs), deferTimeout)
	return pending, extraTxs, held
}

func requiredDiffTxs(pending, extraTxs []*types.DevshardTx, includePinned []uint64, budget int) map[*types.DevshardTx]struct{} {
	if len(extraTxs) == 0 && len(includePinned) == 0 {
		return nil
	}
	required := make(map[*types.DevshardTx]struct{}, len(extraTxs)+len(includePinned))
	for _, tx := range extraTxs {
		if tx.GetTimeoutInference() == nil {
			required[tx] = struct{}{}
		}
	}
	if len(includePinned) != 0 {
		include := make(map[uint64]struct{}, len(includePinned))
		for _, id := range includePinned {
			include[id] = struct{}{}
		}
		for _, tx := range pending {
			if id, ok := errorMissPendingID(tx); ok {
				if _, pinned := include[id]; pinned {
					required[tx] = struct{}{}
				}
			}
		}
	}
	if len(extraTxs) == 0 {
		return required
	}
	remaining := budget
	for tx := range required {
		remaining -= proto.Size(tx)
	}
	for _, tx := range extraTxs {
		timeout := tx.GetTimeoutInference()
		if timeout == nil {
			continue
		}
		size := proto.Size(tx)
		var evidence []*types.DevshardTx
		for _, candidate := range pending {
			if isCompletionEvidenceFor(candidate, timeout.InferenceId) {
				evidence = append(evidence, candidate)
				if _, alreadyRequired := required[candidate]; !alreadyRequired {
					size += proto.Size(candidate)
				}
			}
		}
		if len(evidence) != 0 && size > remaining {
			continue
		}
		remaining -= size
		required[tx] = struct{}{}
		for _, candidate := range evidence {
			required[candidate] = struct{}{}
		}
	}
	return required
}

func isCompletionEvidenceFor(tx *types.DevshardTx, inferenceID uint64) bool {
	if confirm := tx.GetConfirmStart(); confirm != nil {
		return confirm.InferenceId == inferenceID
	}
	finish := tx.GetFinishInference()
	return finish != nil && finish.InferenceId == inferenceID
}

func (s *Session) invalidPendingValidation(tx *types.DevshardTx) bool {
	var slot uint32
	var escrow string
	var sig []byte
	if msg := tx.GetValidation(); msg != nil {
		slot, escrow, sig = msg.ValidatorSlot, msg.EscrowId, msg.ProposerSig
	} else if msg := tx.GetValidationVote(); msg != nil {
		slot, escrow, sig = msg.VoterSlot, msg.EscrowId, msg.ProposerSig
	} else {
		return false
	}
	address := s.sm.SlotAddress(slot)
	if address == "" || escrow != s.escrowID || len(sig) != 65 {
		return true
	}
	id, _ := hostTxInferenceID(tx)
	executor, ok := s.sm.InferenceExecutorSlot(id)
	return ok && address == s.sm.SlotAddress(executor)
}

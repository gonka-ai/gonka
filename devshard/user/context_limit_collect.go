package user

import (
	"context"
	"sort"

	"devshard"
	"devshard/state"
	"devshard/types"
)

// contextLimitGrader is a host that signs ContextLimitGradeContent.
type contextLimitGrader interface {
	GradeContextLimit(ctx context.Context, inferenceID uint64, evidence *types.VerifyChallengeEvidence, diffs []types.Diff, finishTx []byte) (*types.ContextLimitSig, uint64, uint64, types.ContextLimitBranch, string, error)
}

type contextLimitKey struct {
	branch   types.ContextLimitBranch
	rendered uint64
	limit    uint64
}

// contextErrorEvidence is the Branch B attachment. The request is the
// canonical JSON whose sha256 is the record prompt hash.
func (s *Session) contextErrorEvidence(inferenceID uint64, request []byte, span *types.ChatFrameSpanEvidence) *types.VerifyChallengeEvidence {
	if s == nil || s.sm == nil || inferenceID == 0 || len(request) == 0 || span == nil {
		return nil
	}
	rec, ok := s.sm.GetInference(inferenceID)
	if !ok {
		return nil
	}
	canon, err := devshard.CanonicalizeJSON(request)
	if err != nil {
		return nil
	}
	input := rec.InputTokens
	if fi := s.pendingFinishMsg(inferenceID); fi != nil {
		input = fi.InputTokens
	}
	return &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_ContextError{ContextError: &types.ContextErrorEvidence{
		Span:        span,
		InputTokens: input,
		MaxTokens:   rec.MaxTokens,
		Model:       rec.Model,
		Request:     canon,
		Epoch:       0,
	}}}
}

func (s *Session) pendingFinishMsg(inferenceID uint64) *types.MsgFinishInference {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tx := range s.pendingTxs {
		if fi := tx.GetFinishInference(); fi != nil && fi.GetInferenceId() == inferenceID {
			return fi
		}
	}
	return nil
}

// queueContextLimitStrike asks the other hosts to render the request and
// queues MsgContextLimit when their signatures are a strike. A legal refusal
// and a missing grade queue nothing.
func (s *Session) queueContextLimitStrike(ctx context.Context, inferenceID uint64, ev *types.VerifyChallengeEvidence) bool {
	if s == nil || s.sm == nil || ev == nil {
		return false
	}
	rec, ok := s.sm.GetInference(inferenceID)
	if !ok {
		return false
	}
	finishTx := s.FinishTxFor(inferenceID)
	executorIdx := int(inferenceID % uint64(len(s.group)))
	executorAddr := s.group[executorIdx].ValidatorAddress
	seen := map[string]bool{executorAddr: true}
	var order []challengeAsk
	idxs := make([]int, 0, len(s.clients))
	for idx, client := range s.clients {
		if _, ok := client.(contextLimitGrader); ok {
			idxs = append(idxs, idx)
		}
	}
	sort.Ints(idxs)
	for _, idx := range idxs {
		if idx < 0 || idx >= len(s.group) {
			continue
		}
		addr := s.group[idx].ValidatorAddress
		if seen[addr] {
			continue
		}
		seen[addr] = true
		verifier, isVerifier := s.clients[idx].(ChallengeVerifier)
		if !isVerifier {
			continue
		}
		order = append(order, challengeAsk{idx: idx, addr: addr, v: verifier})
	}
	sigs := map[contextLimitKey][]*types.ContextLimitSig{}
	weight := map[contextLimitKey]uint32{}
	for _, ask := range order {
		grader, ok := s.clients[ask.idx].(contextLimitGrader)
		if !ok {
			continue
		}
		catchUp, catchErr := s.catchUpDiffsForVerifier(ctx, ask.idx)
		if catchErr != nil {
			continue
		}
		sig, rendered, limit, branch, _, err := grader.GradeContextLimit(ctx, inferenceID, ev, catchUp, finishTx)
		if err != nil || sig == nil {
			continue
		}
		addr := s.group[ask.idx].ValidatorAddress
		if !s.contextLimitSigOK(inferenceID, &rec, branch, rendered, limit, sig, addr) {
			continue
		}
		key := contextLimitKey{branch: branch, rendered: rendered, limit: limit}
		sigs[key] = append(sigs[key], sig)
		weight[key] += s.sm.AddressSlotCount(addr)
	}
	input := rec.InputTokens
	if fi := s.pendingFinishMsg(inferenceID); fi != nil {
		input = fi.InputTokens
	}
	threshold := s.sm.VoteThreshold()
	var chosen contextLimitKey
	var chosenWeight uint32
	for key, w := range weight {
		if w <= threshold || w <= chosenWeight {
			continue
		}
		fault, err := state.ContextLimitFault(key.branch, key.rendered, input, rec.MaxTokens, key.limit, rec.Model)
		if err != nil || fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			continue
		}
		chosen = key
		chosenWeight = w
	}
	if chosenWeight == 0 {
		return false
	}
	msg := &types.MsgContextLimit{
		InferenceId: inferenceID,
		EscrowId:    s.escrowID,
		Branch:      chosen.branch,
		Rendered:    chosen.rendered,
		MaxModelLen: chosen.limit,
		MaxTokens:   rec.MaxTokens,
		PromptHash:  append([]byte(nil), rec.PromptHash...),
		Sigs:        sigs[chosen],
	}
	return s.QueueContextLimit(msg)
}

func (s *Session) contextLimitSigOK(inferenceID uint64, rec *types.InferenceRecord, branch types.ContextLimitBranch, rendered, limit uint64, sig *types.ContextLimitSig, addr string) bool {
	if s == nil || s.verifier == nil || rec == nil || sig == nil || sig.GetVoterSlot() >= uint32(len(s.group)) {
		return false
	}
	if s.group[sig.GetVoterSlot()].ValidatorAddress != addr {
		return false
	}
	content := &types.ContextLimitGradeContent{
		EscrowId:    s.escrowID,
		InferenceId: inferenceID,
		Branch:      branch,
		Rendered:    rendered,
		MaxModelLen: limit,
		MaxTokens:   rec.MaxTokens,
		PromptHash:  append([]byte(nil), rec.PromptHash...),
	}
	data, err := types.CanonicalSignedBytes(content)
	if err != nil {
		return false
	}
	recovered, err := s.verifier.RecoverAddress(data, sig.GetSignature())
	if err != nil || recovered != addr {
		return false
	}
	return true
}

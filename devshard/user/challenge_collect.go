package user

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	"devshard/observability"
	"devshard/types"
)

// ChallengeOutcome is the gateway result of one RunChallenge.
type ChallengeOutcome string

const (
	ChallengeCancelled           ChallengeOutcome = "cancelled"
	ChallengeNone                ChallengeOutcome = "none"
	ChallengeIncomplete          ChallengeOutcome = "incomplete"
	ChallengeSealed              ChallengeOutcome = "sealed"
	ChallengeNoVotes             ChallengeOutcome = "no_votes"
	ChallengeNonceCap            ChallengeOutcome = "nonce_cap"
	ChallengeFailed              ChallengeOutcome = "failed"
	ChallengeUnsupportedProtocol ChallengeOutcome = "unsupported_protocol"
)

// ChallengeVerifier is the host ask used by strike collection. Status is
// pending, reject, or vote. pending / 429 / 503 are retried once.
type ChallengeVerifier interface {
	VerifyChallenge(ctx context.Context, inferenceID uint64, kind types.ChallengeKind, evidence *types.VerifyChallengeEvidence, diffs []types.Diff, finishTx []byte) (status string, vote *types.ChallengeVote, rejectCause string, err error)
}

// ChallengeCollectionActive reports whether any RunChallenge owns the settle barrier.
func (s *Session) ChallengeCollectionActive() bool {
	if s == nil {
		return false
	}
	s.challengeSettle.Lock()
	defer s.challengeSettle.Unlock()
	return len(s.challengeInFlight) > 0
}

// beginChallenge records id as collecting. The settle lock also covers Finalize,
// so a challenge cannot start after finalizing is chosen, and Finalize cannot
// start while any id is in the set. The phase is read under that lock.
func (s *Session) beginChallenge(inferenceID uint64) (ChallengeOutcome, error, bool) {
	s.challengeSettle.Lock()
	defer s.challengeSettle.Unlock()
	if s.finalizeInFlight.Load() {
		return ChallengeFailed, fmt.Errorf("finalize already in progress"), false
	}
	phase := s.sm.Phase()
	if phase == types.PhaseSettlement || phase == types.PhaseFinalizing {
		return ChallengeFailed, fmt.Errorf("escrow phase %d", phase), false
	}
	if s.sm.InferenceSealed(inferenceID) {
		return ChallengeSealed, nil, false
	}
	if _, ok := s.challengeInFlight[inferenceID]; ok {
		return ChallengeFailed, fmt.Errorf("challenge collection already in progress"), false
	}
	if s.challengeInFlight == nil {
		s.challengeInFlight = make(map[uint64]struct{})
	}
	s.challengeInFlight[inferenceID] = struct{}{}
	return "", nil, true
}

func (s *Session) endChallenge(inferenceID uint64) {
	if s == nil {
		return
	}
	s.challengeSettle.Lock()
	defer s.challengeSettle.Unlock()
	delete(s.challengeInFlight, inferenceID)
}

// beginFinalize claims Finalize only when no strike collection is in progress.
func (s *Session) beginFinalize() error {
	s.challengeSettle.Lock()
	defer s.challengeSettle.Unlock()
	if len(s.challengeInFlight) > 0 {
		return fmt.Errorf("challenge collection in progress")
	}
	if !s.finalizeInFlight.CompareAndSwap(false, true) {
		return fmt.Errorf("finalize already in progress")
	}
	return nil
}

// RunChallenge collects strike votes and, above threshold, sends MsgChallenge.
// strikeEligible false is the soft path: no RPC and no diff. Detectors do not
// call this yet.
func (s *Session) RunChallenge(ctx context.Context, inferenceID uint64, kind types.ChallengeKind, evidence *types.VerifyChallengeEvidence, strikeEligible bool) (outcome ChallengeOutcome, err error) {
	if s == nil || s.sm == nil {
		return ChallengeFailed, fmt.Errorf("no session")
	}
	if !strikeEligible {
		return ChallengeNone, nil
	}
	defer func() {
		if outcome != "" {
			observability.IncGatewayChallenge(types.StructuralStrikeKindLabel(kind), string(outcome))
		}
	}()
	if !types.StructuralChallengeKind(kind) {
		return ChallengeUnsupportedProtocol, nil
	}
	if s.NonceCapReached() {
		return ChallengeNonceCap, nil
	}
	if outcome, err, ok := s.beginChallenge(inferenceID); !ok {
		return outcome, err
	}
	defer s.endChallenge(inferenceID)

	// Apply a pending Finish before anyone is asked. The vote binds the hash
	// on the Finished record, and MsgChallenge is a later diff. A Finish that
	// is not pending leaves the record as it is.
	if err := s.applyPendingFinish(ctx, inferenceID); err != nil {
		return ChallengeFailed, err
	}
	votes, asked, err := s.CollectChallengeVotes(ctx, inferenceID, kind, evidence, s.ChallengeVerifiers(), nil, nil)
	if err != nil {
		return ChallengeFailed, err
	}
	if s.sm.InferenceSealed(inferenceID) {
		return ChallengeSealed, nil
	}
	if s.NonceCapReached() {
		return ChallengeNonceCap, nil
	}
	if s.sm.Phase() == types.PhaseSettlement || s.sm.Phase() == types.PhaseFinalizing {
		return ChallengeFailed, fmt.Errorf("escrow phase %d", s.sm.Phase())
	}
	weight := s.challengeStrikeWeight(votes)
	switch {
	case weight > s.sm.VoteThreshold():
		_, sendErr := s.sendPendingDiff(ctx, []*types.DevshardTx{challengeTx(inferenceID, kind, strikeVotes(votes))}, nil)
		rec, ok := s.sm.GetInference(inferenceID)
		if ok && rec.Status == types.StatusCancelled {
			return ChallengeCancelled, sendErr
		}
		if s.sm.InferenceSealed(inferenceID) {
			return ChallengeSealed, nil
		}
		if sendErr != nil {
			return ChallengeFailed, sendErr
		}
		return ChallengeIncomplete, nil
	case len(votes) == 0 && asked == 0:
		return ChallengeNoVotes, nil
	case len(votes) == 0:
		return ChallengeNoVotes, nil
	case s.challengeAllNone(votes):
		return ChallengeNone, nil
	default:
		return ChallengeIncomplete, nil
	}
}

// applyPendingFinish sends a queued Finish and waits until that inference is
// Finished. Two collections serialize on the settle lock so they do not
// compose the same nonce. A record that is already Finished is left alone.
func (s *Session) applyPendingFinish(ctx context.Context, inferenceID uint64) error {
	s.challengeSettle.Lock()
	defer s.challengeSettle.Unlock()
	if s.pendingFinish(inferenceID) == nil {
		return nil
	}
	if _, err := s.sendPendingDiff(ctx, nil, nil); err != nil {
		return err
	}
	rec, ok := s.sm.GetInference(inferenceID)
	if !ok || rec.Status != types.StatusFinished {
		return fmt.Errorf("finish for inference %d did not apply", inferenceID)
	}
	return nil
}

func (s *Session) ChallengeVerifiers() map[int]ChallengeVerifier {
	result := make(map[int]ChallengeVerifier, len(s.clients))
	for i, c := range s.clients {
		if v, ok := c.(ChallengeVerifier); ok {
			result[i] = v
		}
	}
	return result
}

type challengeAsk struct {
	idx  int
	addr string
	v    ChallengeVerifier
}

// CollectChallengeVotes asks non-executor hosts in slot order. It stops when
// strike weight is above VoteThreshold or the unasked weight cannot reach it.
// A bad signature is dropped and does not count. pending, 429, and 503 retry once.
func (s *Session) CollectChallengeVotes(ctx context.Context, inferenceID uint64, kind types.ChallengeKind, evidence *types.VerifyChallengeEvidence, verifiers map[int]ChallengeVerifier, diffs []types.Diff, finishTx []byte) ([]*types.ChallengeVote, int, error) {
	if s.sm.InferenceSealed(inferenceID) {
		return nil, 0, nil
	}
	executorIdx := int(inferenceID % uint64(len(s.group)))
	executorAddr := s.group[executorIdx].ValidatorAddress
	seen := map[string]bool{executorAddr: true}
	var order []challengeAsk
	idxs := make([]int, 0, len(verifiers))
	for idx := range verifiers {
		idxs = append(idxs, idx)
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
		order = append(order, challengeAsk{idx: idx, addr: addr, v: verifiers[idx]})
	}
	unasked := make([]uint32, len(order))
	for i, ask := range order {
		unasked[i] = s.sm.AddressSlotCount(ask.addr)
	}
	var votes []*types.ChallengeVote
	var strike uint32
	asked := 0
	threshold := s.sm.VoteThreshold()
	for i, ask := range order {
		if s.sm.InferenceSealed(inferenceID) {
			return votes, asked, nil
		}
		var rest uint32
		for j := i; j < len(order); j++ {
			rest += unasked[j]
		}
		if strike > threshold || strike+rest <= threshold {
			break
		}
		catchUp, catchErr := s.catchUpDiffsForVerifier(ctx, ask.idx)
		if catchErr != nil {
			asked++
			continue
		}
		vote, err := s.askChallengeOnce(ctx, ask, inferenceID, kind, evidence, mergeTimeoutCatchUpDiffs(catchUp, diffs), finishTx)
		asked++
		if s.sm.InferenceSealed(inferenceID) {
			return nil, asked, nil
		}
		if err != nil || vote == nil {
			continue
		}
		if vErr := s.verifyChallengeVote(inferenceID, kind, vote, finishFromTx(finishTx), ask.addr); vErr != nil {
			continue
		}
		votes = append(votes, vote)
		if vote.Fault == types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			strike += s.sm.AddressSlotCount(ask.addr)
		}
	}
	return votes, asked, nil
}

func (s *Session) askChallengeOnce(ctx context.Context, ask challengeAsk, inferenceID uint64, kind types.ChallengeKind, evidence *types.VerifyChallengeEvidence, diffs []types.Diff, finishTx []byte) (*types.ChallengeVote, error) {
	status, vote, cause, err := ask.v.VerifyChallenge(ctx, inferenceID, kind, evidence, diffs, finishTx)
	if retryChallenge(status, cause, err) {
		status, vote, cause, err = ask.v.VerifyChallenge(ctx, inferenceID, kind, evidence, diffs, finishTx)
	}
	if err != nil {
		return nil, err
	}
	if status != "vote" || vote == nil {
		_ = cause
		return nil, nil
	}
	return vote, nil
}

func retryChallenge(status, cause string, err error) bool {
	if status == "pending" || cause == "pending" {
		return true
	}
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "429") || strings.Contains(msg, "503")
}

func (s *Session) verifyChallengeVote(inferenceID uint64, kind types.ChallengeKind, vote *types.ChallengeVote, finish *types.MsgFinishInference, expectedAddr string) error {
	if vote == nil {
		return fmt.Errorf("nil vote")
	}
	if vote.Fault != types.ChallengeFault_CHALLENGE_FAULT_NONE && vote.Fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
		return fmt.Errorf("fault %s", vote.Fault)
	}
	rec, ok := s.sm.GetInference(inferenceID)
	if !ok {
		return fmt.Errorf("inference %d", inferenceID)
	}
	hash := rec.ResponseHash
	if finish != nil {
		hash = finish.ResponseHash
	}
	content := &types.ChallengeVoteContent{
		EscrowId:     s.escrowID,
		InferenceId:  inferenceID,
		Kind:         kind,
		Fault:        vote.Fault,
		ResponseHash: hash,
	}
	data, err := types.CanonicalSignedBytes(content)
	if err != nil {
		return err
	}
	recovered, err := s.verifier.RecoverAddress(data, vote.Signature)
	if err != nil {
		return err
	}
	if recovered != expectedAddr && !s.sm.HostSignerAllowed(vote.VoterSlot, recovered) {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidVoteSig, expectedAddr, recovered)
	}
	if owner := s.sm.SlotAddress(vote.VoterSlot); owner != expectedAddr {
		return fmt.Errorf("%w: slot %d is owned by %s, not by responder %s",
			types.ErrInvalidVoteSig, vote.VoterSlot, owner, expectedAddr)
	}
	return nil
}

func (s *Session) challengeStrikeWeight(votes []*types.ChallengeVote) uint32 {
	var w uint32
	for _, vote := range votes {
		if vote == nil || vote.Fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			continue
		}
		w += s.sm.AddressSlotCount(s.sm.SlotAddress(vote.VoterSlot))
	}
	return w
}

func (s *Session) challengeAllNone(votes []*types.ChallengeVote) bool {
	if len(votes) == 0 {
		return false
	}
	for _, vote := range votes {
		if vote == nil || vote.Fault != types.ChallengeFault_CHALLENGE_FAULT_NONE {
			return false
		}
	}
	return true
}

func strikeVotes(votes []*types.ChallengeVote) []*types.ChallengeVote {
	out := make([]*types.ChallengeVote, 0, len(votes))
	for _, vote := range votes {
		if vote != nil && vote.Fault == types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			out = append(out, vote)
		}
	}
	return out
}

func (s *Session) pendingFinish(inferenceID uint64) *types.DevshardTx {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tx := range s.pendingTxs {
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == inferenceID {
			return tx
		}
	}
	return nil
}

func finishFromTx(raw []byte) *types.MsgFinishInference {
	if len(raw) == 0 {
		return nil
	}
	tx := &types.DevshardTx{}
	if err := proto.Unmarshal(raw, tx); err != nil {
		return nil
	}
	return tx.GetFinishInference()
}

func challengeTx(inferenceID uint64, kind types.ChallengeKind, votes []*types.ChallengeVote) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_Challenge{Challenge: &types.MsgChallenge{
		InferenceId: inferenceID,
		Kind:        kind,
		Votes:       votes,
	}}}
}

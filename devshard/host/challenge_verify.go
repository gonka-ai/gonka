package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"devshard/signing"
	"devshard/types"
)

const (
	ChallengeStatusPending = "pending"
	ChallengeStatusReject  = "reject"
	ChallengeStatusVote    = "vote"

	ChallengeCauseKindNotReady      = "kind_not_ready"
	ChallengeCauseUnsupportedKind   = "unsupported_kind"
	ChallengeCauseOversizeEvidence  = "oversize_evidence"
	ChallengeCauseRequestNotAllowed = "request_not_allowed"
	ChallengeCauseNoFinish          = "no_finish"
	ChallengeCauseSealed            = "sealed"
	ChallengeCauseFinishSig         = "sig"
	ChallengeCauseHashMismatch      = "hash_mismatch"

	// MaxSpanEvidenceBytes is the hard span ceiling. A schedule's own cap is
	// types.SpanEvidenceBudget.
	MaxSpanEvidenceBytes = types.MaxSpanEvidenceAbsolute
	// MaxRequestEvidenceBytes is the admission cap for CONTEXT_LIMIT branch A.
	MaxRequestEvidenceBytes = 1 << 20
)

// ChallengeVoteStore keeps one signed vote per (escrow, inference, kind).
// The first put wins. Rejects do not call PutIfAbsent. PruneBefore drops
// votes whose stored time is before cutoff.
type ChallengeVoteStore interface {
	Get(ctx context.Context, escrowID string, inferenceID uint64, kind types.ChallengeKind) (*types.ChallengeVote, bool, error)
	PutIfAbsent(ctx context.Context, escrowID string, inferenceID uint64, kind types.ChallengeKind, vote *types.ChallengeVote) (*types.ChallengeVote, error)
	PruneBefore(ctx context.Context, cutoff time.Time) error
}

// ChallengeChecker grades one kind. A nil error with fault NONE or STRIKE
// produces a signed vote. The skeleton registers every known kind as not ready.
type ChallengeChecker func(rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence) (types.ChallengeFault, error)

var errKindNotReady = errors.New(ChallengeCauseKindNotReady)

type challengeRegistry struct {
	mu sync.Mutex
	fn map[types.ChallengeKind]ChallengeChecker
}

func notReadyChecker(*types.InferenceRecord, *types.VerifyChallengeEvidence) (types.ChallengeFault, error) {
	return 0, errKindNotReady
}

func newChallengeRegistry() *challengeRegistry {
	kinds := []types.ChallengeKind{
		types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT,
		types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
	}
	fn := make(map[types.ChallengeKind]ChallengeChecker, len(kinds))
	for _, kind := range kinds {
		fn[kind] = notReadyChecker
	}
	return &challengeRegistry{fn: fn}
}

var challengeCheckers = newChallengeRegistry()

// SetChallengeChecker replaces the checker for kind. The returned function
// restores the previous one. Tests use it to mark a kind implemented.
func SetChallengeChecker(kind types.ChallengeKind, fn ChallengeChecker) func() {
	if fn == nil {
		fn = notReadyChecker
	}
	challengeCheckers.mu.Lock()
	prev := challengeCheckers.fn[kind]
	challengeCheckers.fn[kind] = fn
	challengeCheckers.mu.Unlock()
	return func() {
		challengeCheckers.mu.Lock()
		if prev == nil {
			delete(challengeCheckers.fn, kind)
		} else {
			challengeCheckers.fn[kind] = prev
		}
		challengeCheckers.mu.Unlock()
	}
}

func checkerFor(kind types.ChallengeKind) (ChallengeChecker, bool) {
	challengeCheckers.mu.Lock()
	defer challengeCheckers.mu.Unlock()
	fn, ok := challengeCheckers.fn[kind]
	return fn, ok
}

// ChallengeDecision is the host answer before it is copied onto the RPC.
type ChallengeDecision struct {
	Status string
	Cause  string
	Vote   *types.ChallengeVote
}

// DecideChallenge grades one request after catch-up. finish is the withheld
// MsgFinishInference from the RPC. It is authenticated and not applied, so a
// Started record stays Started. The vote binds finish.ResponseHash. A Finished
// record binds the hash already on the record. Unknown kinds are
// unsupported_kind. Registered kinds that are not implemented yet are
// kind_not_ready. Neither rejection stores a vote.
func DecideChallenge(escrowID string, inferenceID uint64, rec *types.InferenceRecord, sealed bool, kind types.ChallengeKind, ev *types.VerifyChallengeEvidence, finish *types.MsgFinishInference, finishVerifier FinishProposerVerifier, signer signing.Signer, voterSlot uint32, store ChallengeVoteStore) (ChallengeDecision, error) {
	if sealed {
		return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseSealed}, nil
	}
	hash, early := challengeVoteHash(escrowID, inferenceID, rec, finish, finishVerifier)
	if early != nil {
		return *early, nil
	}
	if cause := evidenceAdmission(kind, ev); cause != "" {
		return ChallengeDecision{Status: ChallengeStatusReject, Cause: cause}, nil
	}
	fn, ok := checkerFor(kind)
	if !ok {
		return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseUnsupportedKind}, nil
	}
	fault, err := fn(rec, ev)
	if err != nil {
		if errors.Is(err, errKindNotReady) {
			return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseKindNotReady}, nil
		}
		return ChallengeDecision{}, err
	}
	if fault != types.ChallengeFault_CHALLENGE_FAULT_NONE && fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
		return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseUnsupportedKind}, nil
	}
	if signer == nil {
		return ChallengeDecision{}, fmt.Errorf("challenge vote signer is nil")
	}
	content := &types.ChallengeVoteContent{
		EscrowId:     escrowID,
		InferenceId:  inferenceID,
		Kind:         kind,
		Fault:        fault,
		ResponseHash: hash,
	}
	data, err := types.CanonicalSignedBytes(content)
	if err != nil {
		return ChallengeDecision{}, err
	}
	sig, err := signer.Sign(data)
	if err != nil {
		return ChallengeDecision{}, err
	}
	vote := &types.ChallengeVote{VoterSlot: voterSlot, Fault: fault, Signature: sig}
	if store != nil {
		kept, err := store.PutIfAbsent(context.Background(), escrowID, inferenceID, kind, vote)
		if err != nil {
			return ChallengeDecision{}, err
		}
		vote = kept
	}
	return ChallengeDecision{Status: ChallengeStatusVote, Vote: vote}, nil
}

// InferenceSealed reports whether id has left the live map.
func (h *Host) InferenceSealed(id uint64) bool {
	if h == nil || h.sm == nil {
		return false
	}
	return h.sm.InferenceSealed(id)
}

// challengeVoteHash is the response hash a vote binds. A Started record uses
// the supplied Finish. A Finished record uses the hash already committed.
func challengeVoteHash(escrowID string, inferenceID uint64, rec *types.InferenceRecord, finish *types.MsgFinishInference, finishVerifier FinishProposerVerifier) ([]byte, *ChallengeDecision) {
	if rec == nil {
		return nil, &ChallengeDecision{Status: ChallengeStatusPending, Cause: ChallengeCauseNoFinish}
	}
	switch rec.Status {
	case types.StatusFinished:
		if finish != nil {
			if cause := authenticateFinish(escrowID, inferenceID, rec, finish, finishVerifier); cause != "" {
				return nil, &ChallengeDecision{Status: ChallengeStatusReject, Cause: cause}
			}
			if !bytes.Equal(finish.ResponseHash, rec.ResponseHash) {
				return nil, &ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseHashMismatch}
			}
		}
		return append([]byte(nil), rec.ResponseHash...), nil
	case types.StatusStarted:
		if finish == nil {
			return nil, &ChallengeDecision{Status: ChallengeStatusPending, Cause: ChallengeCauseNoFinish}
		}
		if cause := authenticateFinish(escrowID, inferenceID, rec, finish, finishVerifier); cause != "" {
			return nil, &ChallengeDecision{Status: ChallengeStatusReject, Cause: cause}
		}
		return append([]byte(nil), finish.ResponseHash...), nil
	default:
		return nil, &ChallengeDecision{Status: ChallengeStatusPending, Cause: ChallengeCauseNoFinish}
	}
}

func authenticateFinish(escrowID string, inferenceID uint64, rec *types.InferenceRecord, finish *types.MsgFinishInference, finishVerifier FinishProposerVerifier) string {
	if finish.InferenceId != inferenceID || finish.EscrowId != escrowID || finish.ExecutorSlot != rec.ExecutorSlot {
		return ChallengeCauseFinishSig
	}
	if len(finish.ResponseHash) != sha256.Size {
		return ChallengeCauseHashMismatch
	}
	if finishVerifier == nil {
		return ChallengeCauseFinishSig
	}
	if err := finishVerifier.VerifyFinishProposerSig(finish); err != nil {
		return ChallengeCauseFinishSig
	}
	return ""
}

// EvidenceRetention is how long this host keeps a challenge vote.
func (h *Host) EvidenceRetention() time.Duration {
	if h == nil || h.sm == nil {
		return EvidenceRetention(types.SessionConfig{})
	}
	return EvidenceRetention(h.sm.Config())
}

// SpanEvidenceBudget is the cap for this host's chat-frame schedule.
func (h *Host) SpanEvidenceBudget() int {
	if h == nil || h.sm == nil {
		return types.SpanEvidenceBudget(0, 0)
	}
	cfg := h.sm.Config()
	return types.SpanEvidenceBudget(cfg.ChatFrameJoin, cfg.ChatFrameSignEvery)
}

// SpanBudgetCause rejects span bytes longer than the schedule budget.
func SpanBudgetCause(budget int, ev *types.VerifyChallengeEvidence) string {
	if n := len(spanBytes(ev)); budget > 0 && n > budget {
		return ChallengeCauseOversizeEvidence
	}
	return ""
}

func evidenceAdmission(kind types.ChallengeKind, ev *types.VerifyChallengeEvidence) string {
	if ev == nil {
		return ""
	}
	if req := ev.GetRequest(); req != nil && len(req.GetRequest()) > 0 && kind != types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT {
		return ChallengeCauseRequestNotAllowed
	}
	if n := len(spanBytes(ev)); n > MaxSpanEvidenceBytes {
		return ChallengeCauseOversizeEvidence
	}
	if req := ev.GetRequest(); req != nil && len(req.GetRequest()) > MaxRequestEvidenceBytes {
		return ChallengeCauseOversizeEvidence
	}
	return ""
}

func spanBytes(ev *types.VerifyChallengeEvidence) []byte {
	if ev == nil {
		return nil
	}
	if span := ev.GetSpan(); span != nil {
		return span.GetSpanBytes()
	}
	if ctxErr := ev.GetContextError(); ctxErr != nil && ctxErr.GetSpan() != nil {
		return ctxErr.GetSpan().GetSpanBytes()
	}
	return nil
}

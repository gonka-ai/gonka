package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"devshard/observability"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

const (
	ChallengeStatusPending  = "pending"
	ChallengeStatusReject   = "reject"
	ChallengeStatusVote     = "vote"
	ChallengeStatusAccepted = "accepted"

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
	// MaxRequestEvidenceBytes is the admission cap for CONTEXT_LIMIT branch A
	// and for an empty-response payload.
	MaxRequestEvidenceBytes = types.MaxRequestEvidenceBytes
)

// ChallengeVoteStore keeps one signed vote per (escrow, inference, kind,
// response hash). The first put for that hash wins. A different Finish hash
// is a different row. Rejects do not call PutIfAbsent. PruneBefore drops
// votes whose stored time is before cutoff.
type ChallengeVoteStore interface {
	Get(ctx context.Context, escrowID string, inferenceID uint64, kind types.ChallengeKind, responseHash []byte) (*types.ChallengeVote, bool, error)
	PutIfAbsent(ctx context.Context, escrowID string, inferenceID uint64, kind types.ChallengeKind, responseHash []byte, vote *types.ChallengeVote) (*types.ChallengeVote, error)
	PruneBefore(ctx context.Context, cutoff time.Time) error
}

// ChallengeChecker grades one kind. allowed reports whether a recovered
// address may sign for the executor. A nil error with fault NONE or STRIKE
// produces a signed vote. The skeleton registers every known kind as not ready.
type ChallengeChecker func(rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence, allowed func(string) bool, budget int) (types.ChallengeFault, error)

var errKindNotReady = errors.New(ChallengeCauseKindNotReady)
var errRejectEvidence = errors.New("reject evidence")

type challengeRegistry struct {
	mu sync.Mutex
	fn map[types.ChallengeKind]ChallengeChecker
}

func notReadyChecker(*types.InferenceRecord, *types.VerifyChallengeEvidence, func(string) bool, int) (types.ChallengeFault, error) {
	return 0, errKindNotReady
}

func signedCountChecker(rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence, allowed func(string) bool, budget int) (types.ChallengeFault, error) {
	var prompt []byte
	if rec != nil {
		prompt = rec.PromptHash
	}
	var span *types.ChatFrameSpanEvidence
	if ev != nil {
		span = ev.GetSpan()
	}
	fault, err := state.SignedCountFault(span, prompt, budget, allowed)
	if err != nil {
		return 0, fmt.Errorf("%w: %s", errRejectEvidence, err.Error())
	}
	return fault, nil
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
	fn[types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH] = signedCountChecker
	fn[types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT] = tokenCountChecker
	fn[types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT] = contextLimitChecker
	fn[types.ChallengeKind_CHALLENGE_KIND_VALIDATION] = validationChecker
	return &challengeRegistry{fn: fn}
}

func tokenCountChecker(rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence, allowed func(string) bool, _ int) (types.ChallengeFault, error) {
	var output uint64
	if rec != nil {
		output = rec.OutputTokens
	}
	var tail *types.ChatFrameEvidence
	if ev != nil {
		tail = ev.GetChatFrame()
	}
	var escrow string
	var id uint64
	if tail != nil {
		escrow = tail.GetEscrowId()
		id = tail.GetInferenceId()
	}
	fault, err := state.TokenCountFault(output, tail, escrow, id, allowed, nil)
	if err != nil {
		return 0, fmt.Errorf("%w: %s", errRejectEvidence, err.Error())
	}
	return fault, nil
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
// A CONTEXT_LIMIT strike also carries the signature over ContextLimitGradeContent.
type ChallengeDecision struct {
	Status       string
	Cause        string
	Vote         *types.ChallengeVote
	Branch       types.ContextLimitBranch
	Rendered     uint64
	MaxModelLen  uint64
	ContextLimit *types.ContextLimitSig
}

// DecideChallenge grades one request after catch-up. finish is the withheld
// MsgFinishInference from the RPC. It is authenticated and not applied, so a
// Started record stays Started. The vote binds finish.ResponseHash. A Finished
// record binds the hash already on the record. Unknown kinds are
// unsupported_kind. Registered kinds that are not implemented yet are
// kind_not_ready. Neither rejection stores a vote.
func DecideChallenge(escrowID string, inferenceID uint64, rec *types.InferenceRecord, sealed bool, kind types.ChallengeKind, ev *types.VerifyChallengeEvidence, finish *types.MsgFinishInference, finishVerifier FinishProposerVerifier, signer signing.Signer, voterSlot uint32, store ChallengeVoteStore, allowed func(string) bool, budget int) (ChallengeDecision, error) {
	if sealed {
		return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseSealed}, nil
	}
	hash, early := challengeVoteHash(escrowID, inferenceID, rec, finish, finishVerifier)
	if early != nil {
		return *early, nil
	}
	if store != nil {
		kept, ok, err := store.Get(context.Background(), escrowID, inferenceID, kind, hash)
		if err != nil {
			return ChallengeDecision{}, err
		}
		if ok {
			return ChallengeDecision{Status: ChallengeStatusVote, Vote: kept}, nil
		}
	}
	if cause := evidenceAdmission(kind, ev); cause != "" {
		return ChallengeDecision{Status: ChallengeStatusReject, Cause: cause}, nil
	}
	if cause := evidenceBindsInference(escrowID, inferenceID, ev); cause != "" {
		return ChallengeDecision{Status: ChallengeStatusReject, Cause: cause}, nil
	}
	fn, ok := checkerFor(kind)
	if !ok {
		return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseUnsupportedKind}, nil
	}
	if kind == types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT {
		graded, cause := finishOutputForTokenCount(escrowID, inferenceID, rec, ev, finish)
		if cause != "" {
			return ChallengeDecision{Status: ChallengeStatusReject, Cause: cause}, nil
		}
		rec = graded
	}
	if kind == types.ChallengeKind_CHALLENGE_KIND_VALIDATION && finish != nil && rec != nil && rec.Status == types.StatusStarted {
		cp := *rec
		cp.OutputTokens = finish.OutputTokens
		if len(finish.ResponseHash) > 0 {
			cp.ResponseHash = append([]byte(nil), finish.ResponseHash...)
		}
		rec = &cp
	}
	if kind == types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT && ev != nil && finish != nil {
		finishByEvidence.Store(ev, finish)
		defer finishByEvidence.Delete(ev)
	}
	fault, err := fn(rec, ev, allowed, budget)
	if err != nil {
		if errors.Is(err, errKindNotReady) {
			return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseKindNotReady}, nil
		}
		if errors.Is(err, errRender) {
			return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseRenderError}, nil
		}
		if errors.Is(err, errContextLimitAbstain) || errors.Is(err, state.ErrContextLimitAbstain) {
			return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseContextLimitAbstain}, nil
		}
		if errors.Is(err, errLegalRefusal) {
			return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseLegalRefusal}, nil
		}
		if errors.Is(err, errEmptyCancel) {
			return ChallengeDecision{Status: ChallengeStatusAccepted, Cause: ChallengeCauseEmptyResponse}, nil
		}
		if errors.Is(err, errValidationAck) {
			return ChallengeDecision{Status: ChallengeStatusAccepted}, nil
		}
		if errors.Is(err, errRejectEvidence) {
			return ChallengeDecision{Status: ChallengeStatusReject, Cause: ChallengeCauseHashMismatch}, nil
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
		kept, err := store.PutIfAbsent(context.Background(), escrowID, inferenceID, kind, hash, vote)
		if err != nil {
			return ChallengeDecision{}, err
		}
		vote = kept
	}
	observability.IncChallengeVote(types.StructuralStrikeKindLabel(kind), types.ChallengeFaultLabel(fault))
	decision := ChallengeDecision{Status: ChallengeStatusVote, Vote: vote}
	if kind == types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT && ev != nil && fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
		gradeByEvidence.Delete(ev)
	}
	if kind == types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT && fault == types.ChallengeFault_CHALLENGE_FAULT_STRIKE && ev != nil {
		if graded, ok := takeContextLimitGrade(ev); ok && graded.fault == types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			sig, err := signContextLimitGrade(escrowID, inferenceID, rec, graded, signer, voterSlot)
			if err != nil {
				return ChallengeDecision{}, err
			}
			decision.Branch = graded.branch
			decision.Rendered = graded.rendered
			decision.MaxModelLen = graded.limit
			decision.ContextLimit = sig
		}
	}
	return decision, nil
}

func takeContextLimitGrade(ev *types.VerifyChallengeEvidence) (contextLimitGrade, bool) {
	v, ok := gradeByEvidence.LoadAndDelete(ev)
	if !ok {
		return contextLimitGrade{}, false
	}
	graded, ok := v.(contextLimitGrade)
	return graded, ok
}

func signContextLimitGrade(escrowID string, inferenceID uint64, rec *types.InferenceRecord, graded contextLimitGrade, signer signing.Signer, voterSlot uint32) (*types.ContextLimitSig, error) {
	if signer == nil || rec == nil {
		return nil, fmt.Errorf("context limit grade signer is nil")
	}
	content := &types.ContextLimitGradeContent{
		EscrowId:    escrowID,
		InferenceId: inferenceID,
		Branch:      graded.branch,
		Rendered:    graded.rendered,
		MaxModelLen: graded.limit,
		MaxTokens:   rec.MaxTokens,
		PromptHash:  append([]byte(nil), rec.PromptHash...),
	}
	data, err := types.CanonicalSignedBytes(content)
	if err != nil {
		return nil, err
	}
	sig, err := signer.Sign(data)
	if err != nil {
		return nil, err
	}
	return &types.ContextLimitSig{VoterSlot: voterSlot, Signature: sig}, nil
}

// evidenceBindsInference rejects a frame or span signed for another inference
// in this escrow. A nil body is left to the kind checker.
func evidenceBindsInference(escrowID string, inferenceID uint64, ev *types.VerifyChallengeEvidence) string {
	if ev == nil {
		return ""
	}
	if frame := ev.GetChatFrame(); frame != nil {
		if frame.GetEscrowId() != escrowID || frame.GetInferenceId() != inferenceID {
			return ChallengeCauseHashMismatch
		}
	}
	if span := ev.GetSpan(); span.GetCur() != nil {
		cur := span.GetCur()
		if cur.GetEscrowId() != escrowID || cur.GetInferenceId() != inferenceID {
			return ChallengeCauseHashMismatch
		}
	}
	return ""
}

// InferenceSealed reports whether id has left the live map.
func (h *Host) InferenceSealed(id uint64) bool {
	if h == nil || h.sm == nil {
		return false
	}
	return h.sm.InferenceSealed(id)
}

// finishOutputForTokenCount checks the tail against this inference and
// returns a record whose OutputTokens is the Finish the vote is about.
func finishOutputForTokenCount(escrowID string, inferenceID uint64, rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence, finish *types.MsgFinishInference) (*types.InferenceRecord, string) {
	var tail *types.ChatFrameEvidence
	if ev != nil {
		tail = ev.GetChatFrame()
	}
	if rec == nil || tail == nil || tail.GetEscrowId() != escrowID || tail.GetInferenceId() != inferenceID {
		return nil, ChallengeCauseHashMismatch
	}
	output := rec.OutputTokens
	if finish != nil {
		if rec.Status == types.StatusFinished && finish.OutputTokens != rec.OutputTokens {
			return nil, ChallengeCauseHashMismatch
		}
		output = finish.OutputTokens
	} else if rec.Status != types.StatusFinished {
		return nil, ChallengeCauseNoFinish
	}
	if output == rec.OutputTokens {
		return rec, ""
	}
	cp := *rec
	cp.OutputTokens = output
	return &cp, ""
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
	if got := ev.GetContextError(); got != nil && len(got.GetRequest()) > MaxRequestEvidenceBytes {
		return ChallengeCauseOversizeEvidence
	}
	if got := ev.GetValidation(); got != nil && (len(got.GetResponse()) > MaxRequestEvidenceBytes || len(got.GetRequest()) > MaxRequestEvidenceBytes) {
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

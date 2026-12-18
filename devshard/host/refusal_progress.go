package host

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	"devshard/logging"
	"devshard/memwatch"
	"devshard/observability"
	"devshard/storage"
	"devshard/types"
)

var errMissingRefusalJournal = errors.New("missing refusal diff storage")

// RefusalProgressRetries is how often a nonce that keeps advancing can postpone the timeout vote.
// Past this, the vote is accepted even if the executor would move again.
const RefusalProgressRetries = 3

// RefusalVerifyBudget is one refused-timeout check. It is shorter than the
// gateway's 3 minute VerifyTimeout, so the verifier returns before the
// gateway gives up on the vote. A tip read uses RefusalQueryTimeout inside it.
const (
	// RefusalQueryTimeout is how long one refusal probe waits for the executor, for SessionHead and for the receipt call. Silence and a connection or response timeout are the executor's absence, and the verifier votes yes.
	RefusalQueryTimeout = 10 * time.Second
	RefusalVerifyBudget = 2 * time.Minute
)

// executorCallError is an executor ChallengeReceipt failure. A journal error
// or the walk's own deadline is returned unwrapped so the caller does not
// accept the timeout.
type executorCallError struct{ err error }

// catchUpCallError is a nil-payload catch-up failure. The payload was not sent.
type catchUpCallError struct{ err error }

func (e *catchUpCallError) Error() string { return e.err.Error() }
func (e *catchUpCallError) Unwrap() error { return e.err }

func (e *executorCallError) Error() string { return e.err.Error() }
func (e *executorCallError) Unwrap() error { return e.err }

// WireReload reads a sent page from the journal again. A client that drops
// the page once it is encoded calls it when it retries the send.
type WireReload func() ([]types.DiffWire, error)

// RefusalWireReader is a RefusalJournal that can read one contiguous range
// again. With it, a send in flight does not hold the page.
type RefusalWireReader interface {
	// Wires returns [from, to]. A hole is an error.
	Wires(from, to uint64) ([]types.DiffWire, error)
}

// journalReloadError is a WireReload failure. The read is this verifier's own
// storage, so it is returned unwrapped and does not count as an answer.
type journalReloadError struct{ err error }

func (e *journalReloadError) Error() string { return e.err.Error() }
func (e *journalReloadError) Unwrap() error { return e.err }

// pageReload reads page's range again and screens it the way the first send
// was. It is nil when the journal cannot read a range.
func pageReload(journal RefusalJournal, page []types.DiffWire) WireReload {
	reader, ok := journal.(RefusalWireReader)
	if !ok || len(page) == 0 {
		return nil
	}
	from, to := page[0].Nonce, page[len(page)-1].Nonce
	return func() ([]types.DiffWire, error) {
		wires, err := reader.Wires(from, to)
		if err == nil {
			err = screenCatchUpPage(wires)
		}
		if err != nil {
			return nil, &journalReloadError{err: err}
		}
		return wires, nil
	}
}

// localSendError returns the reload failure inside err, if any.
func localSendError(err error) error {
	var reload *journalReloadError
	if errors.As(err, &reload) {
		return reload.err
	}
	return nil
}

// VerifyRefusedProgress is the verifier's refused-timeout check.
// Deadline, mempool, and payload checks do not contact the executor; a rejection is final.
// Past the refusal proof window (RefusalProofClosed) the executor is not contacted at all.
// SessionHead nonce T selects diffs from T+1, for any root and for a tip past LatestNonce.
// session not found starts at nonce 1. Any other answered SessionHead error sends the
// payload and no diffs. No HTTP response accepts the timeout, and so does an answer over
// the decode limit. Storage busy is an answered error and accepts the timeout the same
// way: the executor showed no receipt. An answer with no verified
// receipt rechecks the tip only when the previous root matched, and challenges from the
// new tip, at most RefusalProgressRetries times.
// WithColdWalk, on this verifier only, keeps one gated walk in flight per executor: a
// cold head (session not found or tip 0), or any suffix past coldWalkLongNonces. Other
// gated checks wait and do not read the journal. The next gated walk resumes at the
// nonce already sent. Once that nonce is past LatestNonce, or coldCatchUpAttempts walks
// ended without progress, a gated check sends the payload alone and is judged as usual.
// Progress is a root-matched tip above the highest seen; it clears the memory. A
// cancelled check does not spend an attempt. A walk that ends before the executor
// answers a catch-up page does not spend one either.
// A deadline while reading the local journal is returned and does not accept the timeout.
// A deadline while sending a catch-up page is the executor not answering, and the timeout is accepted.
// A tip read that hits its own query deadline is the same absence, and so is a receipt call that does not arrive. An answered catch-up error still sends the payload
// before that answer is classified. A per-page tip moves the cursor only when its root
// matches the journal.
// unreachable reports that a probe got no HTTP response. A nil classifier treats every error
// as no response. queryTimeout and verifyBudget bound the tip read and the whole check.
func VerifyRefusedProgress(
	ctx context.Context,
	st types.EscrowState,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	localMempool []*types.DevshardTx,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
	tip SessionTip,
	journal RefusalJournal,
	queryTimeout time.Duration,
	verifyBudget time.Duration,
	unreachable func(error) bool,
) (accept bool, err error) {
	requestCtx := ctx
	if err = ctx.Err(); err != nil {
		return false, err
	}
	var release func(bool)
	ctx, release, err = beginAnswer(ctx, ev, inferenceID, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	if release != nil {
		defer func() { finishAnswer(release, accept, err) }()
	}
	if err != nil {
		return false, err
	}
	if unreachable == nil {
		unreachable = func(error) bool { return true }
	}
	localAccept, localErr := verifyRefusedTimeout(ctx, st, inferenceID, rec, payload, localMempool, nil, nil, nil, ev)
	if localErr != nil || !localAccept {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return localAccept, localErr
	}
	// Past the proof window the executor is not asked again: the local
	// checks above already rejected on any receipt this verifier holds.
	if refusalProofClosed(ev, inferenceID) {
		if journal != nil && !executorProvedBound(ev, st, rec.ExecutorSlot) {
			bindable, known := cachedColdStartProof(ctx)
			if !known {
				var bindErr error
				bindable, bindErr = coldStartProofBindable(ctx, st, journal)
				if bindErr != nil {
					return false, bindErr
				}
			}
			if !bindable {
				logColdUnbindable(st, inferenceID)
				return false, nil
			}
		}
		logging.Info("refused timeout: proof window closed, accepting without an executor call", "inference", inferenceID)
		return true, nil
	}
	if tip == nil || executorClient == nil || st.LatestNonce == 0 {
		accept, err = verifyRefusedTimeout(ctx, st, inferenceID, rec, payload, localMempool, nil, executorClient, ingest, ev)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return accept, err
	}
	if journal == nil {
		return false, errMissingRefusalJournal
	}
	if queryTimeout <= 0 {
		queryTimeout = RefusalQueryTimeout
	}
	if verifyBudget <= 0 {
		verifyBudget = RefusalVerifyBudget
	}
	ctx, cancel := context.WithTimeout(ctx, verifyBudget)
	defer cancel()

	coldChecked := false
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		deadline, _ := ctx.Deadline()
		budget := time.Until(deadline)
		queryBudget := min(queryTimeout, budget/4)
		if queryBudget <= 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return false, context.DeadlineExceeded
		}
		queryCtx, queryCancel := context.WithTimeout(ctx, queryBudget)
		nonce, root, queryErr := tip.SessionHead(queryCtx)
		probeErr := queryCtx.Err()
		queryCancel()
		if queryErr != nil && requestCtx.Err() != nil && errors.Is(queryErr, requestCtx.Err()) {
			return false, requestCtx.Err()
		}
		if queryErr != nil && ctx.Err() != nil && errors.Is(queryErr, ctx.Err()) {
			return false, ctx.Err()
		}
		if ownProbeTimeout(ctx, probeErr, queryErr) {
			return true, nil
		}

		cursor, matched, early, earlyErr := refusalCursor(st, nonce, root, queryErr, journal, unreachable)
		if earlyErr != nil {
			return false, earlyErr
		}
		if early {
			return true, nil
		}

		walkCtx := ctx
		if walk := coldWalkFrom(ctx); walk != nil {
			join, resume, joinErr := walk.gate.Join(ctx, walk.key, refusalWalkHead(st, cursor, nonce, matched, queryErr), st.LatestNonce)
			if joinErr != nil {
				return false, joinErr
			}
			switch join {
			case coldRetry:
				continue
			case coldPayloadOnly:
				cursor = st.LatestNonce + 1
			case coldLead:
				if resume > cursor {
					cursor = resume
				}
				lead := &coldWalkLead{gate: walk.gate, key: walk.key, request: requestCtx}
				defer lead.release()
				walkCtx = context.WithValue(ctx, coldLeadKey{}, lead)
			}
		}
		if !coldChecked && sessionNotFound(queryErr) && !executorProvedBound(ev, st, rec.ExecutorSlot) {
			coldChecked = true
			bindable, known := cachedColdStartProof(ctx)
			switch {
			case known && !bindable:
				logColdUnbindable(st, inferenceID)
				return false, nil
			case known:
			case cursor == 1 && coldLeadFrom(walkCtx) != nil:
				walkCtx = withColdProofCheck(walkCtx)
			default:
				bindable, bindErr := coldStartProofBindable(ctx, st, journal)
				if bindErr != nil {
					return false, bindErr
				}
				if !bindable {
					logColdUnbindable(st, inferenceID)
					return false, nil
				}
			}
		}

		return challengeAndMaybeRetry(walkCtx, st, inferenceID, rec, payload, cursor, matched, nonce, executorClient, ingest, ev, tip, journal, queryTimeout, unreachable)
	}
}

// refusalCursor chooses the first nonce to send. early means accept without a challenge.
func refusalCursor(st types.EscrowState, nonce uint64, root []byte, queryErr error, journal RefusalJournal, unreachable func(error) bool) (cursor uint64, matched bool, early bool, err error) {
	if queryErr != nil {
		if unreachable(queryErr) {
			return 0, false, true, nil
		}
		if sessionNotFound(queryErr) {
			logRefusalCursor("cold", 1, nonce, st.LatestNonce)
			return 1, false, false, nil
		}
		logRefusalCursor("ahead", st.LatestNonce+1, nonce, st.LatestNonce)
		return st.LatestNonce + 1, false, false, nil
	}
	if nonce > 0 && nonce <= st.LatestNonce && len(root) == 32 {
		matched, err = journal.Anchor(nonce, root)
		if err != nil {
			return 0, false, false, err
		}
	}
	cursor = nonce + 1
	choice := "tip"
	if nonce > st.LatestNonce {
		choice = "ahead"
	}
	logRefusalCursor(choice, cursor, nonce, st.LatestNonce)
	return cursor, matched, false, nil
}

// refusalWalkHead describes the walk the first SessionHead asks for. A tip
// past LatestNonce and an unanswered head walk nothing, so they are not long.
func refusalWalkHead(st types.EscrowState, cursor, nonce uint64, matched bool, queryErr error) walkHead {
	h := walkHead{cold: sessionNotFound(queryErr) || (queryErr == nil && nonce == 0)}
	if queryErr != nil || h.cold {
		return h
	}
	if matched {
		h.matchedTip = nonce
	}
	h.long = cursor <= st.LatestNonce && st.LatestNonce-cursor+1 > coldWalkLongNonces
	return h
}

func logRefusalCursor(choice string, cursor, tip, latest uint64) {
	logging.Debug("refusal cursor", "choice", choice, "cursor", cursor, "tip_nonce", tip, "latest", latest)
}

// sessionNotFound reports that SessionHead answered "this escrow is not here".
// Connect NotFound is that answer. Any other error matches only when its own
// text is exactly "session not found", so a 500 body that mentions the phrase
// does not start a cold walk.
func sessionNotFound(err error) bool {
	if err == nil {
		return false
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code() == connect.CodeNotFound
	}
	if errors.Is(err, storage.ErrSessionNotFound) {
		return true
	}
	for err != nil {
		if err.Error() == "session not found" {
			return true
		}
		next := errors.Unwrap(err)
		if next == nil {
			return false
		}
		err = next
	}
	return false
}

// ownProbeTimeout reports that err is the deadline of a tip read whose parent
// context is still running. The executor accepted the connection and did not answer.
func ownProbeTimeout(parent context.Context, probeErr, err error) bool {
	return err != nil && parent.Err() == nil && probeErr != nil && errors.Is(err, probeErr)
}

func challengeAndMaybeRetry(
	ctx context.Context,
	st types.EscrowState,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	cursor uint64,
	matched bool,
	previous uint64,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
	tip SessionTip,
	journal RefusalJournal,
	queryTimeout time.Duration,
	unreachable func(error) bool,
) (bool, error) {
	outcome, err := challengeOnce(ctx, st, inferenceID, rec, payload, cursor, executorClient, ingest, ev, tip, journal, queryTimeout, unreachable)
	if errors.Is(err, errColdUnbindable) {
		logColdUnbindable(st, inferenceID)
		return false, nil
	}
	accept, done, err := classifyChallenge(outcome, err, unreachable)
	if done {
		return accept, err
	}
	if !matched {
		return true, nil
	}
	return refusalAfterProgress(ctx, st, inferenceID, rec, payload, executorClient, ingest, ev, tip, journal, previous, queryTimeout, unreachable)
}

// classifyChallenge turns a challengeFrom result into an accept decision.
// done is false when the caller may retry a matching root. An executor that
// does not answer, or answers more than the decode limit, gets a yes vote at
// once. Any other answered error, including storage busy, is judged by the
// tip recheck, which ends in a yes unless a receipt arrives.
func classifyChallenge(outcome refusedChallenge, err error, unreachable func(error) bool) (accept bool, done bool, ret error) {
	if err != nil {
		var call *executorCallError
		if !errors.As(err, &call) {
			return false, true, err
		}
		if errors.Is(call.err, types.ErrDecodeLimit) || unreachable(call.err) {
			return true, true, nil
		}
		return false, false, nil
	}
	if outcome == refusedReceipt {
		return false, true, nil
	}
	return false, false, nil
}

// refusalAfterProgress runs after a challenge answered without a verified receipt.
// A nonce that did not advance, or a new nonce whose root does not match, accepts the timeout.
// A higher nonce with a matching root is challenged from that nonce, at most RefusalProgressRetries times.
func refusalAfterProgress(
	ctx context.Context,
	st types.EscrowState,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
	tip SessionTip,
	journal RefusalJournal,
	previous uint64,
	queryTimeout time.Duration,
	unreachable func(error) bool,
) (bool, error) {
	for range RefusalProgressRetries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		deadline, _ := ctx.Deadline()
		queryBudget := min(queryTimeout, time.Until(deadline)/4)
		if queryBudget <= 0 {
			return false, context.DeadlineExceeded
		}
		queryCtx, queryCancel := context.WithTimeout(ctx, queryBudget)
		nonce, root, queryErr := tip.SessionHead(queryCtx)
		probeErr := queryCtx.Err()
		queryCancel()
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if ownProbeTimeout(ctx, probeErr, queryErr) {
			return true, nil
		}
		if queryErr != nil || nonce <= previous || nonce > st.LatestNonce || len(root) != 32 {
			return true, nil
		}
		match, err := journal.Anchor(nonce, root)
		if err != nil {
			return false, err
		}
		if !match {
			return true, nil
		}
		outcome, err := challengeOnce(ctx, st, inferenceID, rec, payload, nonce+1, executorClient, ingest, ev, tip, journal, queryTimeout, unreachable)
		accept, done, err := classifyChallenge(outcome, err, unreachable)
		if !done {
			previous = nonce
			continue
		}
		return accept, err
	}
	return true, nil
}

// challengeOnce walks from the cursor. An answered catch-up error still sends
// the payload before the caller classifies the challenge.
func challengeOnce(
	ctx context.Context,
	st types.EscrowState,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	from uint64,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
	tip SessionTip,
	journal RefusalJournal,
	queryTimeout time.Duration,
	unreachable func(error) bool,
) (refusedChallenge, error) {
	outcome, err := challengeFrom(ctx, st, inferenceID, rec, payload, from, executorClient, ingest, ev, tip, journal, queryTimeout, unreachable)
	var catchUp *catchUpCallError
	if !errors.As(err, &catchUp) {
		return outcome, err
	}
	releaseColdWalk(ctx)
	if unreachable(catchUp.err) {
		return 0, &executorCallError{err: catchUp.err}
	}
	return finishPayload(ctx, st.EscrowID, inferenceID, rec, payload, nil, executorClient, ingest, ev, queryTimeout, unreachable)
}

// challengeFrom sends [from, LatestNonce] one page at a time, then the payload.
// The last page rides with the payload when it fits, unless this check leads a
// gated walk; the leader sends every page as catch-up and releases the gate
// before the payload call. That combined call sends the stored wires. It does
// not decode them and encode them again. Each page is sent before the next
// one is loaded.
// Catch-up pages use a child deadline that leaves a reserve for that payload call.
func challengeFrom(
	ctx context.Context,
	st types.EscrowState,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	from uint64,
	executorClient ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
	tip SessionTip,
	journal RefusalJournal,
	queryTimeout time.Duration,
	unreachable func(error) bool,
) (refusedChallenge, error) {
	if from > st.LatestNonce {
		releaseColdWalk(ctx)
		return finishPayload(ctx, st.EscrowID, inferenceID, rec, payload, nil, executorClient, ingest, ev, queryTimeout, unreachable)
	}
	walkCtx, walkCancel := walkContext(ctx, queryTimeout)
	defer walkCancel()

	var last []types.DiffWire
	err := journal.Pages(walkCtx, from, st.LatestNonce, func() uint64 {
		noteColdCursor(walkCtx, from)
		return from
	}, func(page []types.DiffWire, more bool) (func(context.Context) error, error) {
		if err := walkCtx.Err(); err != nil {
			return nil, err
		}
		if err := checkColdProofPage(ctx, st, page, more); err != nil {
			return nil, err
		}
		warnOversizedDiff(page)
		if more {
			return prepareCatchUp(walkCtx, inferenceID, &from, page, executorClient, tip, journal, st.LatestNonce, queryTimeout, unreachable)
		}
		last = append([]types.DiffWire(nil), page...)
		return nil, nil
	})
	if err != nil {
		return 0, err
	}
	last = wiresFromCursor(last, from)
	if coldLeadFrom(ctx) == nil && pageFitsPayload(last, payload) {
		page := last
		last = nil
		return finishPayloadWires(ctx, st.EscrowID, inferenceID, rec, payload, page, executorClient, ingest, ev, journal, queryTimeout, unreachable)
	}
	if len(last) > 0 {
		send, err := prepareCatchUp(walkCtx, inferenceID, &from, last, executorClient, tip, journal, st.LatestNonce, queryTimeout, unreachable)
		last = nil
		if err != nil {
			return 0, err
		}
		if send != nil {
			if err := send(walkCtx); err != nil {
				return 0, err
			}
			noteColdCursor(walkCtx, from)
		}
	}
	releaseColdWalk(ctx)
	return finishPayload(ctx, st.EscrowID, inferenceID, rec, payload, nil, executorClient, ingest, ev, queryTimeout, unreachable)
}

// ChallengeCatchUpPreparer builds the send for one page. With a non-nil
// reload, the send func does not hold the page once it is encoded; a retry
// reads it again.
type ChallengeCatchUpPreparer interface {
	PrepareChallengeCatchUp(inferenceID uint64, diffs []types.DiffWire, reload WireReload, protocolVersion string) (func(context.Context) error, error)
}

// ChallengeReceiptWireSender sends a payload and one page of stored wires
// without decoding the page. reload is as for ChallengeCatchUpPreparer.
// Clients that do not implement it still receive the decoded diffs through
// ChallengeReceipt.
type ChallengeReceiptWireSender interface {
	ChallengeReceiptWires(ctx context.Context, inferenceID uint64, payload *InferencePayload, diffs []types.DiffWire, reload WireReload) ([]byte, []*types.DevshardTx, error)
}

// prepareCatchUp checks the stored bytes and builds the catch-up send.
// A diff that is not well-framed is returned as-is, so a damaged journal row
// does not become an answered executor error. The send func does not retain
// page, and a failed reload of it is returned as-is too. protocolVersion is
// empty; a cold executor reads it from the diffs.
func prepareCatchUp(
	walkCtx context.Context,
	inferenceID uint64,
	cursor *uint64,
	page []types.DiffWire,
	executor ExecutorClient,
	tip SessionTip,
	journal RefusalJournal,
	latest uint64,
	queryTimeout time.Duration,
	unreachable func(error) bool,
) (func(context.Context) error, error) {
	page = wiresFromCursor(page, *cursor)
	if len(page) == 0 {
		return nil, nil
	}
	if err := walkCtx.Err(); err != nil {
		return nil, err
	}
	if err := screenCatchUpPage(page); err != nil {
		return nil, err
	}
	pageEnd := page[len(page)-1].Nonce + 1
	send, err := catchUpSender(executor, inferenceID, page, pageReload(journal, page))
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		err := send(ctx)
		if local := localSendError(err); local != nil {
			return local
		}
		noteRefusalPage(err, ctx, unreachable)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return &catchUpCallError{err: err}
			}
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return ctx.Err()
			}
			noteColdPageAnswered(ctx)
			return &catchUpCallError{err: err}
		}
		noteColdPageAnswered(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		nonce, root, tipErr := readTip(ctx, tip, queryTimeout)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if tipErr == nil && tipRootMatches(journal, latest, nonce, *cursor, root) {
			*cursor = nonce + 1
			noteColdBound(ctx, nonce)
		}
		// The tip stays put on a cold executor, so the next unread nonce is
		// the one after this page unless the tip jumped further.
		advanced := max(*cursor, pageEnd)
		noteColdCursor(ctx, advanced)
		return nil
	}, nil
}

func catchUpSender(executor ExecutorClient, inferenceID uint64, page []types.DiffWire, reload WireReload) (func(context.Context) error, error) {
	if prep, ok := executor.(ChallengeCatchUpPreparer); ok {
		return prep.PrepareChallengeCatchUp(inferenceID, page, reload, "")
	}
	kept := append([]types.DiffWire(nil), page...)
	return func(ctx context.Context) error {
		return executor.ChallengeCatchUp(ctx, inferenceID, kept, "")
	}, nil
}

// screenCatchUpPage checks each stored blob's framing. One damaged diff fails
// the check before the page is sent. The walk does not decode transactions.
func screenCatchUpPage(page []types.DiffWire) error {
	for _, w := range page {
		if err := types.CheckDiffContentFraming(w.Txs); err != nil {
			return fmt.Errorf("diff %d: %w", w.Nonce, err)
		}
	}
	return nil
}

// tipRootMatches reports that nonce is a stored journal row whose root is root.
// A tip past latest, or a root that does not match, does not move the cursor.
func tipRootMatches(journal RefusalJournal, latest, nonce, cursor uint64, root []byte) bool {
	if journal == nil || nonce+1 <= cursor || nonce > latest || len(root) != 32 {
		return false
	}
	ok, err := journal.Anchor(nonce, root)
	return err == nil && ok
}

func finishPayload(
	ctx context.Context,
	escrowID string,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	diffs []types.Diff,
	executor ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
	queryTimeout time.Duration,
	unreachable func(error) bool,
) (refusedChallenge, error) {
	return finishChallengeCall(ctx, escrowID, inferenceID, rec, ingest, ev, queryTimeout, unreachable, func(ctx context.Context) ([]byte, []*types.DevshardTx, error) {
		return executor.ChallengeReceipt(ctx, inferenceID, payload, diffs)
	})
}

// finishPayloadWires sends the last page with the payload as stored bytes.
// The call takes the page, so the page is not held here while the executor
// answers. A client without ChallengeReceiptWires still gets the decoded diffs.
func finishPayloadWires(
	ctx context.Context,
	escrowID string,
	inferenceID uint64,
	rec *types.InferenceRecord,
	payload *InferencePayload,
	wires []types.DiffWire,
	executor ExecutorClient,
	ingest TxSink,
	ev EvidenceVerifier,
	journal RefusalJournal,
	queryTimeout time.Duration,
	unreachable func(error) bool,
) (refusedChallenge, error) {
	sender, ok := executor.(ChallengeReceiptWireSender)
	if !ok {
		decoded, err := decodeWires(wires)
		if err != nil {
			return 0, err
		}
		return finishPayload(ctx, escrowID, inferenceID, rec, payload, decoded, executor, ingest, ev, queryTimeout, unreachable)
	}
	if err := screenCatchUpPage(wires); err != nil {
		return 0, err
	}
	reload := pageReload(journal, wires)
	held := wires
	return finishChallengeCall(ctx, escrowID, inferenceID, rec, ingest, ev, queryTimeout, unreachable, func(ctx context.Context) ([]byte, []*types.DevshardTx, error) {
		page := held
		held = nil
		return sender.ChallengeReceiptWires(ctx, inferenceID, payload, page, reload)
	})
}

// receiptContext bounds one ChallengeReceipt. The executor has queryTimeout to return the receipt. Less time left on ctx wins.
func receiptContext(ctx context.Context, queryTimeout time.Duration) (context.Context, context.CancelFunc) {
	budget := queryTimeout
	if budget <= 0 {
		budget = RefusalQueryTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		if remain := time.Until(deadline); remain < budget {
			budget = remain
		}
	}
	if budget <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, budget)
}

func finishChallengeCall(
	ctx context.Context,
	escrowID string,
	inferenceID uint64,
	rec *types.InferenceRecord,
	ingest TxSink,
	ev EvidenceVerifier,
	queryTimeout time.Duration,
	unreachable func(error) bool,
	call func(context.Context) ([]byte, []*types.DevshardTx, error),
) (refusedChallenge, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	callCtx, cancel := receiptContext(ctx, queryTimeout)
	defer cancel()
	callCtx = memwatch.WithChallengeStats(callCtx)
	outcome, err := judgeRefusedChallenge(escrowID, inferenceID, rec, ingest, ev, func() ([]byte, []*types.DevshardTx, error) {
		return call(callCtx)
	})
	if local := localSendError(err); local != nil {
		return 0, local
	}
	noteRefusalPage(err, nil, unreachable)
	if err != nil {
		if errors.Is(err, context.Canceled) || (ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled)) {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, err
		}
		// The receipt call's own deadline is the executor not answering. The parent verify budget expiring on that same call is the same absence.
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, &executorCallError{err: err}
		}
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return 0, ctx.Err()
		}
		return 0, &executorCallError{err: err}
	}
	return outcome, nil
}

func warnOversizedDiff(page []types.DiffWire) {
	if len(page) == 1 && wirePageCost(page) > ChallengePageMaxBytes {
		logging.Warn("refusal diff over page budget", "nonce", page[0].Nonce, "stored_bytes", len(page[0].Txs))
	}
}

func noteRefusalPage(err error, walkCtx context.Context, unreachable func(error) bool) {
	observability.IncRefusalChallengePage(refusalPageResult(err, walkCtx, unreachable))
}

func refusalPageResult(err error, walkCtx context.Context, unreachable func(error) bool) string {
	if err == nil {
		return "ok"
	}
	if walkCtx != nil && walkCtx.Err() != nil && errors.Is(err, walkCtx.Err()) {
		return "deadline"
	}
	if refusalMessageTooLarge(err) {
		return "too_large"
	}
	if unreachable != nil && unreachable(err) {
		return "unreachable"
	}
	return "answered_error"
}

// refusalMessageTooLarge matches transport.isConnectMessageTooLarge. This
// package cannot import transport.
func refusalMessageTooLarge(err error) bool {
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		return false
	}
	msg := err.Error()
	var ce *connect.Error
	if errors.As(err, &ce) {
		msg = ce.Message()
	}
	return strings.Contains(msg, "larger than configured max") ||
		strings.Contains(msg, "exceeds sendMaxBytes") ||
		strings.Contains(msg, "exceeds getURLMaxBytes") ||
		strings.Contains(msg, "http.MaxBytesReader") ||
		strings.Contains(msg, "bandwidth exhausted") ||
		strings.Contains(msg, "attach request too large")
}

func walkContext(ctx context.Context, queryTimeout time.Duration) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	reserve := queryTimeout
	if reserve <= 0 {
		reserve = RefusalQueryTimeout
	}
	if quarter := time.Until(deadline) / 4; quarter < reserve {
		reserve = quarter
	}
	if reserve <= 0 {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, deadline.Add(-reserve))
}

func readTip(ctx context.Context, tip SessionTip, queryTimeout time.Duration) (uint64, []byte, error) {
	budget := queryTimeout
	if budget <= 0 {
		budget = RefusalQueryTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		if remain := time.Until(deadline); remain < budget {
			budget = remain
		}
	}
	if budget <= 0 {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		return 0, nil, context.DeadlineExceeded
	}
	queryCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return tip.SessionHead(queryCtx)
}

func wiresFromCursor(page []types.DiffWire, cursor uint64) []types.DiffWire {
	i := 0
	for i < len(page) && page[i].Nonce < cursor {
		i++
	}
	if i == 0 {
		return page
	}
	if i >= len(page) {
		return nil
	}
	return page[i:]
}

func decodeWires(page []types.DiffWire) ([]types.Diff, error) {
	if len(page) == 0 {
		return nil, nil
	}
	out := make([]types.Diff, len(page))
	for i, w := range page {
		d, err := types.DecodeDiffWire(w)
		if err != nil {
			return nil, err
		}
		out[i] = d
	}
	return out, nil
}

package user

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/gatewayprotocol/usagechallenge"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

const (
	usageUnbound = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND
	usageEmpty   = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM
)

type usageChallengeSink struct {
	usagechallenge.Builder
	recordingSink
	refused         bool
	accept          bool
	holds           int
	releases        int
	registrations   int
	release         func()
	challengeEvents []UsageChallengeEvent
}

func (s *usageChallengeSink) HoldUsageChallenge(string) (func(), bool) {
	if s.refused {
		return nil, false
	}
	s.holds++
	return func() { s.releases++ }, true
}

func (s *usageChallengeSink) RegisterUsageChallenge(_ string, _ uint64, _ types.UsageChallengeReason, _ int64, release func()) bool {
	s.registrations++
	if s.accept {
		s.release = release
	}
	return s.accept
}

func (*usageChallengeSink) CancelUsageChallenge(string, uint64, string) {}

func (s *usageChallengeSink) ReportUsageChallenge(event UsageChallengeEvent) {
	s.challengeEvents = append(s.challengeEvents, event)
}

type usageChallengePoCFunc func(UsageChallengePoCCheck, func(UsageChallengePoCResult)) bool

func (f usageChallengePoCFunc) CheckEmptyStream(check UsageChallengePoCCheck, done func(UsageChallengePoCResult)) bool {
	return f(check, done)
}

func usageFixtureTime() time.Time {
	return time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
}

func newUsageChallengeSession(t *testing.T, version string, hostCount int) (*Session, []*signing.Secp256k1Signer, *usageChallengeSink) {
	t.Helper()
	return newUsageChallengeSessionWithVerifier(t, version, hostCount, signing.NewSecp256k1Verifier())
}

func newUsageChallengeSessionWithVerifier(t *testing.T, version string, hostCount int, verifier signing.Verifier) (*Session, []*signing.Secp256k1Signer, *usageChallengeSink) {
	t.Helper()
	const escrowID, height = "escrow-1", uint64(100)
	hosts := make([]*signing.Secp256k1Signer, hostCount)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	group := testutil.MakeGroup(hosts)
	owner := testutil.MustGenerateKey(t)
	headerTimes := headertime.New()
	stamp := usageFixtureTime().UnixMilli()
	hash := []byte{0xaa}
	require.NoError(t, headerTimes.Seed(height, hash, stamp))
	sm := statetest.MustStateMachine(t, escrowID, testutil.DefaultConfig(hostCount), group, 1_000_000, owner.Address(), verifier,
		state.WithStateRootAndProtocolVersion(version), state.WithHeaderTimes(headerTimes))
	sink := &usageChallengeSink{}
	s, err := NewSession(sm, owner, escrowID, group, make([]HostClient, hostCount), verifier,
		WithTimeoutSink(sink), WithQuietSettleDelay(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: uint64(hostCount), Reason: string(heightsync.ReasonQuietSession),
	}}})
	heartbeat := composeUsageChallengeTestDiff(t, s)
	slot := uint32(heartbeat.Nonce % uint64(hostCount))
	ack := &types.MsgHeightAck{
		RefNonce: heartbeat.Nonce, SlotId: slot, ObservedHeight: height, ObservedBlockHash: hash,
		ObservedTimeMs: stamp, SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff},
	}
	require.NoError(t, heightsync.SignAck(hosts[slot], ack))
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}})
	composeUsageChallengeTestDiff(t, s)
	floor, err := sm.TimeoutFloorMs()
	require.NoError(t, err)
	require.Equal(t, stamp, floor)
	return s, hosts, sink
}

func composeUsageChallengeTestDiff(t *testing.T, s *Session) types.Diff {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	diff, _, err := s.composeDiffLockedInclude(t.Context(), nil, nil, 0, true)
	require.NoError(t, err)
	return diff
}

func queueUsageChallengeFinish(t *testing.T, s *Session, hosts []*signing.Secp256k1Signer, id uint64, output uint64) {
	t.Helper()
	slot := executorOf(t, s, id)
	resp, _ := stampedReceiptResponse(t, s, hosts[slot], id)
	require.True(t, s.confirmStartOnReceipt(id, resp))
	finishTx := finishTxFor(t, hosts[slot], id, uint32(slot), storedSum[:])
	finish := finishTx.GetFinishInference()
	finish.OutputTokens = output
	finish.ProposerSig = nil
	finish.ProposerSig = testutil.SignProposerTx(t, hosts[slot], finish)
	require.NoError(t, s.ProcessResponse(slot, &host.HostResponse{Mempool: []*types.DevshardTx{finishTx}}, id))
}

// Test flow:
//  1. Vary the evidence for choice zero and other choices.
//  2. Compare the resulting challenge reasons.
func TestUsageChallengeReasonUsesChoiceZero(t *testing.T) {
	finish := servedFinishHashes{responseHash: storedSum[:], servedHash: servedSum[:]}
	for _, testCase := range []struct {
		name  string
		facts ServedStreamFacts
		want  types.UsageChallengeReason
	}{
		{name: "bound to response", facts: ServedStreamFacts{Hashes: [][32]byte{storedSum}}},
		{name: "bound to served", facts: ServedStreamFacts{Hashes: [][32]byte{servedSum}}},
		{name: "mismatch", facts: ServedStreamFacts{Hashes: [][32]byte{tamperedSum}}, want: usageUnbound},
		{name: "cut after content", want: usageUnbound},
		{name: "empty before mismatch", facts: ServedStreamFacts{Hashes: [][32]byte{tamperedSum}, Empty: true}, want: usageEmpty},
		{name: "cut before content", facts: ServedStreamFacts{Empty: true}, want: usageEmpty},
		{name: "empty with burned tokens", facts: ServedStreamFacts{Hashes: [][32]byte{storedSum}, Empty: true, TokensBurned: true}},
		{name: "burned tokens do not bind", facts: ServedStreamFacts{Empty: true, TokensBurned: true}, want: usageUnbound},
		{name: "executor error proved by response hash", facts: ServedStreamFacts{Hashes: [][32]byte{storedSum}, Empty: true, ProvesExecutorError: true}},
		{name: "executor error proved by served hash", facts: ServedStreamFacts{Hashes: [][32]byte{servedSum}, Empty: true, ProvesExecutorError: true}},
		{name: "unbound executor error", facts: ServedStreamFacts{Hashes: [][32]byte{tamperedSum}, Empty: true, ProvesExecutorError: true}, want: usageEmpty},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.want, servedUsageChallengeReason(testCase.facts, judgeServedBinding(testCase.facts.Hashes, finish)))
		})
	}
}

// Test flow:
//  1. Supply the Finish and attempt decision in both orders.
//  2. Verify the opening waits for both.
func TestUsageChallengeWaitsForItsFinishAndAttemptDecisionInEitherOrder(t *testing.T) {
	for _, streamFirst := range []bool{false, true} {
		name := "finish first"
		if streamFirst {
			name = "stream first"
		}
		t.Run(name, func(t *testing.T) {
			s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
			sink.accept = streamFirst
			id := prepareNonce(t, s)
			facts := ServedStreamFacts{Hashes: [][32]byte{tamperedSum}}
			if streamFirst {
				s.BindServedStream(id, facts, UsageChallengeEligible)
			}
			require.Empty(t, sink.challengeEvents)
			queueUsageChallengeFinish(t, s, hosts, id, 1)
			finish := composeUsageChallengeTestDiff(t, s)
			require.NotEmpty(t, finish.Txs)
			require.NotNil(t, finish.Txs[len(finish.Txs)-1].GetFinishInference())
			if !streamFirst {
				require.Empty(t, sink.challengeEvents)
				s.BindServedStream(id, facts, UsageChallengeEligible)
			}
			open := composeUsageChallengeTestDiff(t, s)
			require.Len(t, open.Txs, 1)
			require.Equal(t, id, open.Txs[0].GetUsageChallenge().GetInferenceId())
			require.Equal(t, usageUnbound, open.Txs[0].GetUsageChallenge().GetReason())
			require.Equal(t, 1, sink.registrations)
			require.Equal(t, 1, sink.holds)
			if sink.accept {
				require.Zero(t, sink.releases)
				sink.release()
			}
			require.Equal(t, 1, sink.releases)
			s.BindServedStream(id, facts, UsageChallengeEligible)
			require.Empty(t, composeUsageChallengeTestDiff(t, s).Txs)
			require.Equal(t, 1, sink.holds)
		})
	}
}

// Test flow:
//  1. Complete a winning attempt before the losing Finish arrives.
//  2. Check the loser is compared with its own stream.
func TestUsageChallengeMatchesALateLosingFinishToItsOwnStream(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	loser := prepareNonce(t, s)
	winner := prepareNonce(t, s)
	s.BindServedStream(loser, ServedStreamFacts{Hashes: [][32]byte{tamperedSum}}, UsageChallengeEligible)
	s.BindServedStream(winner, ServedStreamFacts{Hashes: [][32]byte{storedSum}}, UsageChallengeEligible)
	queueUsageChallengeFinish(t, s, hosts, winner, 1)
	composeUsageChallengeTestDiff(t, s)
	require.Empty(t, s.PendingTxs())
	require.Zero(t, sink.holds)

	queueUsageChallengeFinish(t, s, hosts, loser, 1)
	composeUsageChallengeTestDiff(t, s)
	diff := composeUsageChallengeTestDiff(t, s)
	require.Len(t, diff.Txs, 1)
	require.Equal(t, loser, diff.Txs[0].GetUsageChallenge().GetInferenceId())
	require.Equal(t, usageUnbound, diff.Txs[0].GetUsageChallenge().GetReason())
	require.Equal(t, 1, sink.releases)
}

// Test flow:
//  1. Vary counts and proof of compute activity for empty streams.
//  2. Check which attempts wait for a read and when their holds end.
func TestUsageChallengePoCChecksOnlyEmptyZeroTokenFinishAndReleasesHold(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		result   UsageChallengePoCResult
		stopping bool
		output   uint64
		wantOpen bool
	}{
		{name: "phase or challenge explains empty answer", result: UsageChallengePoCExplains},
		{name: "no successful chain answer", result: UsageChallengePoCUnknown},
		{name: "already stopping", stopping: true},
		{name: "PoC does not explain empty answer", result: UsageChallengePoCDoesNotExplain, wantOpen: true},
		{name: "nonzero Finish output does not wait", output: 1, wantOpen: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
			id := prepareNonce(t, s)
			queueUsageChallengeFinish(t, s, hosts, id, testCase.output)
			composeUsageChallengeTestDiff(t, s)
			var callback func(UsageChallengePoCResult)
			checks := 0
			start := usageFixtureTime()
			end := start.Add(time.Second)
			s.SetUsageChallengePoC(usageChallengePoCFunc(func(check UsageChallengePoCCheck, done func(UsageChallengePoCResult)) bool {
				checks++
				require.Equal(t, hosts[id%3].Address(), check.Participant)
				require.Equal(t, start, check.StartedAt)
				require.Equal(t, end, check.CompletedAt)
				require.Equal(t, 1, sink.holds)
				if testCase.stopping {
					return false
				}
				callback = done
				return true
			}))
			s.BindServedStream(id, ServedStreamFacts{Empty: true, StartedAt: start, CompletedAt: end}, UsageChallengeEligible)
			if testCase.output > 0 {
				require.Zero(t, checks)
			} else {
				require.Equal(t, 1, checks)
				require.Empty(t, composeUsageChallengeTestDiff(t, s).Txs)
			}
			if callback != nil {
				require.Zero(t, sink.releases)
				callback(testCase.result)
			}
			open := composeUsageChallengeTestDiff(t, s)
			if testCase.wantOpen {
				require.Len(t, open.Txs, 1)
				require.Equal(t, usageEmpty, open.Txs[0].GetUsageChallenge().GetReason())
				require.Equal(t, 1, sink.registrations)
			} else {
				require.Empty(t, open.Txs)
				require.Zero(t, sink.registrations)
			}
			require.Equal(t, 1, sink.releases)
		})
	}
}

// Test flow:
//  1. Queue an opening ahead of a pending ML vote.
//  2. Verify ML closure prevents poll registration.
func TestUsageChallengeOpensBeforePendingMLAndDoesNotRegisterIfMLClosesIt(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	composeUsageChallengeTestDiff(t, s)
	validator := uint32((executorOf(t, s, id) + 1) % len(hosts))
	voter := uint32((int(validator) + 1) % len(hosts))
	validation := &types.MsgValidation{InferenceId: id, ValidatorSlot: validator, EscrowId: s.escrowID}
	validation.ProposerSig = testutil.SignProposerTx(t, hosts[validator], validation)
	vote := &types.MsgValidationVote{InferenceId: id, VoterSlot: voter, VoteValid: true, EscrowId: s.escrowID}
	vote.ProposerSig = testutil.SignProposerTx(t, hosts[voter], vote)
	s.mu.Lock()
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{ValidationVote: vote}})
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: validation}})
	s.mu.Unlock()
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	diff := composeUsageChallengeTestDiff(t, s)
	require.Len(t, diff.Txs, 3)
	require.NotNil(t, diff.Txs[0].GetUsageChallenge())
	require.NotNil(t, diff.Txs[1].GetValidation())
	require.NotNil(t, diff.Txs[2].GetValidationVote())
	rec, ok := s.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML, rec.UsageChallengeClosure)
	require.Zero(t, sink.registrations)
	require.Equal(t, 1, sink.releases)
	require.Equal(t, UsageChallengeApplied, sink.challengeEvents[len(sink.challengeEvents)-1].Stage)
}

// Test flow:
//  1. Present ineligible attempts for admission.
//  2. Check each refusal and the resulting queue.
func TestUsageChallengeAdmissionRefusals(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		version   string
		hostCount int
		prepare   func(*testing.T, *Session, uint64, *usageChallengeSink)
		want      string
	}{
		{name: "old session", version: "v6", hostCount: 3, want: "version_unsupported"},
		{name: "no other verifier", version: "v7", hostCount: 1, want: "no_verifier"},
		{name: "hold rejected", version: "v7", hostCount: 3, prepare: func(_ *testing.T, _ *Session, _ uint64, sink *usageChallengeSink) {
			sink.refused = true
		}, want: "hold_unavailable"},
		{name: "applied ML vote", version: "v7", hostCount: 3, prepare: func(t *testing.T, s *Session, id uint64, _ *usageChallengeSink) {
			rewriteCompletionRecord(t, s, id, func(rec *types.InferenceRecord, _ *types.SessionConfig) { rec.ValidatedBy.Set(0) })
		}, want: "ml_vote_applied"},
		{name: "sealed", version: "v7", hostCount: 3, prepare: func(t *testing.T, s *Session, id uint64, _ *usageChallengeSink) {
			require.NoError(t, s.sm.SealInference(id))
		}, want: "inference_sealed"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			s, hosts, sink := newUsageChallengeSession(t, testCase.version, testCase.hostCount)
			id := prepareNonce(t, s)
			queueUsageChallengeFinish(t, s, hosts, id, 1)
			composeUsageChallengeTestDiff(t, s)
			neighbor := prepareNonce(t, s)
			queueUsageChallengeFinish(t, s, hosts, neighbor, 1)
			if testCase.prepare != nil {
				testCase.prepare(t, s, id, sink)
			}
			s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
			diff := composeUsageChallengeTestDiff(t, s)
			require.Len(t, diff.Txs, 2)
			require.Equal(t, neighbor, diff.Txs[1].GetFinishInference().GetInferenceId())
			require.Zero(t, sink.holds)
			require.Len(t, sink.challengeEvents, 2)
			require.Equal(t, UsageChallengeTriggered, sink.challengeEvents[0].Stage)
			require.Equal(t, UsageChallengeEvent{EscrowID: s.escrowID, Nonce: id, Reason: usageEmpty, Stage: UsageChallengeSkipped, Detail: UsageChallengeDetail(testCase.want)}, sink.challengeEvents[1])
		})
	}
}

// Test flow:
//  1. Withhold floor time and reach the active nonce cap.
//  2. Verify the pending opening is dropped.
func TestUsageChallengeWaitsForFloorAndDropsAtActiveNonceCap(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	composeUsageChallengeTestDiff(t, s)
	carry := s.sm.ExportHeightSyncFloor()
	unknown := heightsync.NewFloorIndex()
	require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), unknown))
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	s.mu.Lock()
	drained, err := s.drainUnpinnedPendingLocked()
	s.mu.Unlock()
	require.NoError(t, err)
	require.Empty(t, drained)
	require.Len(t, s.PendingTxs(), 1)
	require.Zero(t, sink.releases)

	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, carry)
	require.NoError(t, err)
	require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), floor))
	s.SetChainMaxNonce(uint32(s.Nonce() + types.FinalizeNonceReserve(len(hosts))))
	s.mu.Lock()
	_, _, err = s.composeDiffLockedInclude(t.Context(), nil, nil, 0, true)
	s.mu.Unlock()
	require.ErrorIs(t, err, types.ErrNonceLimitExceeded)
	require.Empty(t, s.PendingTxs())
	require.Zero(t, sink.registrations)
	require.Equal(t, 1, sink.releases)
	require.Equal(t, "nonce_cap_reached", string(sink.challengeEvents[len(sink.challengeEvents)-1].Detail))
}

// Test flow:
//  1. Seal an inference with a queued opening.
//  2. Prune the queue and check the opening is gone.
func TestUsageChallengePruneRemovesSealedOpeningFromPendingQueue(t *testing.T) {
	s, hosts, _ := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	composeUsageChallengeTestDiff(t, s)
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	opening := s.usageChallengeOpenings[id]
	require.NotNil(t, opening)
	require.Contains(t, s.PendingTxs(), opening.tx)
	require.NoError(t, s.sm.SealInference(id))

	s.mu.Lock()
	s.pruneUsageChallengesLocked()
	s.mu.Unlock()

	require.NotContains(t, s.PendingTxs(), opening.tx)
}

// Test flow:
//  1. Park an opening while floor time is unavailable.
//  2. Supply the floor and verify admission resumes.
func TestUsageChallengeOpensWhenTheCarriedFloorBecomesKnown(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	composeUsageChallengeTestDiff(t, s)
	carry := s.sm.ExportHeightSyncFloor()
	require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), heightsync.NewFloorIndex()))
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	require.Empty(t, composeUsageChallengeTestDiff(t, s).Txs)
	require.Zero(t, sink.releases)

	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, carry)
	require.NoError(t, err)
	require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), floor))
	diff := composeUsageChallengeTestDiff(t, s)
	require.Len(t, diff.Txs, 1)
	require.Equal(t, id, diff.Txs[0].GetUsageChallenge().GetInferenceId())
	require.Equal(t, 1, sink.releases)
}

// Test flow:
//  1. Queue a Finish, opening and ML vote.
//  2. Verify the session applies them in that order.
func TestUsageChallengeAppliesFinishBeforeOpeningAndItsQueuedML(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	validator := uint32((executorOf(t, s, id) + 1) % len(hosts))
	v := &types.MsgValidation{InferenceId: id, EscrowId: s.escrowID, ValidatorSlot: validator, Valid: true}
	v.ProposerSig = testutil.SignProposerTx(t, hosts[validator], v)
	s.mu.Lock()
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: v}})
	span, err := s.drainUnpinnedPendingLocked()
	s.mu.Unlock()
	require.NoError(t, err)
	require.Len(t, span, 2)
	require.Len(t, span[0].diff.Txs, 2)
	require.NotNil(t, span[0].diff.Txs[1].GetFinishInference())
	require.Len(t, span[1].diff.Txs, 2)
	require.NotNil(t, span[1].diff.Txs[0].GetUsageChallenge())
	require.NotNil(t, span[1].diff.Txs[1].GetValidation())
	require.Equal(t, 1, sink.releases)
	require.Zero(t, sink.registrations)
}

// Test flow:
//  1. Vary session state during early ML deferral.
//  2. Check the deferral gate independently of opening admission.
func TestUsageChallengeEarlyMLDeferralOnlySharesSessionPhase(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		version    string
		finalizing bool
		wantHeld   bool
	}{
		{name: "active despite fee and cap", version: "v7", wantHeld: true},
		{name: "old version", version: "v6"},
		{name: "finalizing", version: "v7", finalizing: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			s, hosts, _ := newUsageChallengeSession(t, testCase.version, 3)
			id := prepareNonce(t, s)
			s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
			queueUsageChallengeFinish(t, s, hosts, id, 1)
			floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, s.sm.ExportHeightSyncFloor())
			require.NoError(t, err)
			snapshot := s.sm.ExportState()
			snapshot.Balance = 0
			snapshot.Config.FeePerNonce = 1
			if testCase.finalizing {
				snapshot.Phase = types.PhaseFinalizing
			}
			require.NoError(t, s.sm.RestoreStateWithFloor(snapshot, floor))
			s.chainMaxNonce.Store(1)
			ml := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{InferenceId: id}}}
			s.mu.Lock()
			input := append([]*types.DevshardTx(nil), s.pendingTxs...)
			pending, held := s.deferMLUntilFinishLocked(append(input, ml), nil)
			s.mu.Unlock()
			if testCase.wantHeld {
				require.Equal(t, []*types.DevshardTx{ml}, held)
				require.NotContains(t, pending, ml)
			} else {
				require.Empty(t, held)
				require.Contains(t, pending, ml)
			}
		})
	}
}

// Test flow:
//  1. Remove a parked opening's transaction.
//  2. Verify the session cannot resume the stale opening.
func TestUsageChallengeParkedOpeningMustStillOwnItsTransaction(t *testing.T) {
	s, _, _ := newUsageChallengeSession(t, "v7", 3)
	tx := func() *types.DevshardTx {
		return &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{
			InferenceId: 1, Reason: usageUnbound,
		}}}
	}
	old, current := tx(), tx()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageChallengeOpenings = map[uint64]*usageChallengeOpening{1: {tx: current, release: func() {}}}
	s.restoreParkedPendingLocked(parkedPending{parked: []indexedPending{{tx: old}, {tx: current, index: 1}}})
	require.Len(t, s.pendingTxs, 1)
	require.Same(t, current, s.pendingTxs[0])

	s.pendingTxs = []*types.DevshardTx{old, current}
	candidates, held := s.splitPendingForComposeLocked(nil)
	require.Empty(t, held)
	require.Len(t, candidates, 1)
	require.Same(t, current, candidates[0])
}

// Test flow:
//  1. Make the next fee unaffordable while the floor is unknown.
//  2. Check the session releases the opening.
func TestUsageChallengeDropsWhenFeeCannotBePaidEvenWithUnknownFloor(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	composeUsageChallengeTestDiff(t, s)
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	snapshot := s.sm.ExportState()
	snapshot.Config.FeePerNonce = snapshot.Balance + 1
	require.NoError(t, s.sm.RestoreStateWithFloor(snapshot, heightsync.NewFloorIndex()))
	require.Empty(t, composeUsageChallengeTestDiff(t, s).Txs)
	require.Empty(t, s.PendingTxs())
	require.Equal(t, 1, sink.releases)
	require.Equal(t, "insufficient_fee", string(sink.challengeEvents[len(sink.challengeEvents)-1].Detail))
}

// Test flow:
//  1. Try a Start that cannot cover the fee alongside an opening.
//  2. Check the opening remains available.
func TestUsageChallengeOpeningSurvivesStartThatCannotPayFee(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	composeUsageChallengeTestDiff(t, s)
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, s.sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	before := s.sm.ExportState()
	before.Config.FeePerNonce = 2
	require.NoError(t, s.sm.RestoreStateWithFloor(before, floor))
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	opening := s.usageChallengeOpenings[id]
	require.NotNil(t, opening)
	require.Equal(t, 1, sink.holds)

	inputLength := uint64(len(testutil.TestPrompt))
	prepared, err := s.PrepareInference(t.Context(), InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt, MaxTokens: before.Balance - inputLength - 1,
		InputLength: inputLength, StartedAt: usageFixtureTime().Unix(),
	})
	require.ErrorIs(t, err, types.ErrInsufficientBalance)
	require.Nil(t, prepared)
	require.Equal(t, before.LatestNonce, s.Nonce())
	require.Equal(t, before.Balance, s.sm.Balance())
	require.Same(t, opening, s.usageChallengeOpenings[id])
	require.Contains(t, s.PendingTxs(), opening.tx)
	require.Zero(t, sink.releases)

	diff := composeUsageChallengeTestDiff(t, s)
	require.Equal(t, before.LatestNonce+1, diff.Nonce)
	require.Len(t, diff.Txs, 1)
	require.Equal(t, id, diff.Txs[0].GetUsageChallenge().GetInferenceId())
	require.Equal(t, before.Balance-before.Config.FeePerNonce, s.sm.Balance())
}

// Test flow:
//  1. Apply an ML vote while a challenge waits for a phase read.
//  2. Verify the wait ends and no stale opening survives.
func TestUsageChallengeDropsItsPoCWaitWhenAnMLVoteApplies(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, hosts, id, 0)
	composeUsageChallengeTestDiff(t, s)
	var callback func(UsageChallengePoCResult)
	s.SetUsageChallengePoC(usageChallengePoCFunc(func(_ UsageChallengePoCCheck, done func(UsageChallengePoCResult)) bool {
		callback = done
		return true
	}))
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	require.Equal(t, 1, sink.holds)
	require.Zero(t, sink.releases)

	slot := uint32((executorOf(t, s, id) + 1) % len(hosts))
	v := &types.MsgValidation{InferenceId: id, EscrowId: s.escrowID, ValidatorSlot: slot, Valid: true}
	v.ProposerSig = testutil.SignProposerTx(t, hosts[slot], v)
	s.mu.Lock()
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: v}})
	s.mu.Unlock()
	diff := composeUsageChallengeTestDiff(t, s)
	require.Len(t, diff.Txs, 1)
	require.NotNil(t, diff.Txs[0].GetValidation())
	require.Equal(t, 1, sink.releases)

	require.NotNil(t, callback)
	callback(UsageChallengePoCDoesNotExplain)
	require.Empty(t, composeUsageChallengeTestDiff(t, s).Txs)
	require.Zero(t, sink.registrations)
	require.Equal(t, 1, sink.releases)
	require.Equal(t, "ml_vote_applied", string(sink.challengeEvents[len(sink.challengeEvents)-1].Detail))
}

// Test flow:
//  1. Drain a record before its Finish arrives.
//  2. Verify it cannot open a dispute.
func TestUsageChallengeNeverOpensForADrainedRecordWithoutFinish(t *testing.T) {
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	slot := executorOf(t, s, id)
	resp, _ := stampedReceiptResponse(t, s, hosts[slot], id)
	require.True(t, s.confirmStartOnReceipt(id, resp))
	require.Len(t, composeUsageChallengeTestDiff(t, s).Txs, 1)
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, s.sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	point, known := floor.PointAsOf(s.Nonce() + 1)
	require.True(t, known)
	floor.Observe(s.Nonce(), []heightsync.FloorClaim{{
		Height: point.Height + heightsync.SealDrainFloorLagBlocks, Hash: []byte{0xbb}, TimeMs: point.TimeMs + 1,
	}})
	snapshot := s.sm.ExportState()
	snapshot.Inferences[id].ConfirmedAtTimeMs -= time.Hour.Milliseconds()
	require.NoError(t, s.sm.RestoreStateWithFloor(snapshot, floor))
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)

	finalize := &types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}
	composeFinalize := func(txs ...*types.DevshardTx) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.composingFinalizeRound = true
		defer func() { s.composingFinalizeRound = false }()
		diff, _, err := s.composeDiffLocked(t.Context(), txs)
		require.NoError(t, err)
		for _, tx := range diff.Txs {
			require.Nil(t, tx.GetFinishInference())
			require.Nil(t, tx.GetUsageChallenge())
		}
	}
	composeFinalize(finalize)
	require.Equal(t, types.PhaseFinalizing, s.sm.Phase())
	for range hosts {
		composeFinalize()
	}
	require.Equal(t, types.PhaseSettlement, s.sm.Phase())
	sealed, ok := s.sm.LookupSealedInference(id)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, sealed.Status)
	require.Empty(t, s.PendingTxs())
	require.Empty(t, sink.challengeEvents)
	require.Zero(t, sink.holds)
}

// Test flow:
//  1. Apply a Finish and attach a sink that supports timeout scheduling alone.
//  2. Submit an eligible mismatched stream and verify that no challenge work is queued.
func TestUsageChallengeLeavesTimeoutOnlySessionsAlone(t *testing.T) {
	t.Parallel()
	session, hosts, _ := newUsageChallengeSession(t, bindingVersion, bindingGroupSize)
	nonce := prepareNonce(t, session)
	queueUsageChallengeFinish(t, session, hosts, nonce, bindingOutputTokens)
	composeUsageChallengeTestDiff(t, session)
	session.mu.Lock()
	session.closeTimeoutLaneLocked()
	session.timeoutSink = nil
	session.mu.Unlock()
	session.AttachTimeoutSink(&recordingSink{})
	session.BindServedStream(nonce, ServedStreamFacts{Hashes: [][32]byte{tamperedSum}}, UsageChallengeEligible)
	require.Empty(t, session.PendingTxs())
}

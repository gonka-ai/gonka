package user

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

const (
	pollGroupSize   = 3
	pollFirstAnswer = 1
)

func openGroupAfterAssignedViolation(t *testing.T, session *Session, keys []*signing.Secp256k1Signer) (uint64, uint32) {
	t.Helper()
	nonce, record := openUsagePollTest(t, session, keys)
	assigned := usagePollTestSlot(t, session, record.UsageChallengeQueue[0])
	vote := usagePollTestVote(t, session, keys, nonce, assigned, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
	session.clients[assigned].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
		return vote, nil
	}
	require.True(t, session.PollUsageChallengeAssigned(t.Context(), nonce).Applied)
	return nonce, usagePollTestSlot(t, session, record.UsageChallengeQueue[1])
}

// Test flow:
//  1. Apply an assigned violation followed by an ML decision that leaves a signed history pending.
//  2. Fit a new Start alone in the diff and let the session sit idle past its settlement delay.
//  3. Require the deferred history to commit without another request or a manual flush.
func TestUsageChallengeRearmsHistoryDeliveryAfterACompetingStart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		session, keys := usagePollTestSession(t, pollGroupSize)
		session.SetQuietSettleDelay(DefaultQuietSettleDelay)
		nonce, _ := openGroupAfterAssignedViolation(t, session, keys)
		queueUsagePollTestML(t, session, keys, nonce)
		composeUsageChallengeTestDiff(t, session)
		pending := session.PendingTxs()
		require.Len(t, pending, 1)
		require.True(t, pending[0].GetUsageChallengeVotes().GetClosedByMl())
		budget := proto.Size(pending[0])
		for _, diff := range session.Diffs() {
			for _, transaction := range diff.Txs {
				if transaction.GetStartInference() != nil {
					budget = max(budget, proto.Size(transaction))
				}
			}
		}
		session.diffTxByteLimit = budget
		next := prepareNonce(t, session)
		require.Len(t, session.PendingTxs(), 1)
		elapsed, cancel := context.WithTimeout(t.Context(), DefaultQuietSettleDelay+time.Second)
		defer cancel()
		<-elapsed.Done()
		synctest.Wait()
		require.Empty(t, session.PendingTxs())
		diffs := session.Diffs()
		last := diffs[len(diffs)-1]
		require.Greater(t, last.Nonce, next)
		require.Len(t, last.Txs, 1)
		require.True(t, proto.Equal(last.Txs[0], pending[0]))
	})
}

// Test flow:
//  1. Supply a valid signed answer and make the chain limit unknown during signature verification.
//  2. Restore the limit while leaving the verifier unavailable for any further call.
//  3. Require the same poll to apply the retained vote without asking twice.
func TestUsageChallengeRetainsVerifiedAnswersWhileTheCapIsUnknown(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name  string
		group bool
	}{
		{"assigned", false},
		{"group", true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				verifier := &usagePollGatedVerifier{Verifier: signing.NewSecp256k1Verifier()}
				session, keys := usagePollTestSessionWithVerifier(t, pollGroupSize, verifier)
				nonce, record := openUsagePollTest(t, session, keys)
				if testCase.group {
					groupFloor := record.UsageChallengeOpenedAtMs + int64(len(record.UsageChallengeQueue))*state.UsageChallengeWindow.Milliseconds()
					raiseUsagePollTestFloor(t, session, keys, groupFloor)
				}
				slot := usagePollTestSlot(t, session, record.UsageChallengeQueue[0])
				vote := usagePollTestVote(t, session, keys, nonce, slot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
				known := session.chainMaxNonce.Load()
				verifier.signature = vote.Signature
				verifier.before = func() { session.SetChainMaxNonce(unknownChainMaxNonce) }
				calls := 0
				session.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					calls++
					if calls == pollFirstAnswer {
						return vote, nil
					}
					return nil, context.DeadlineExceeded
				}
				run := func() UsageChallengePollResult {
					if testCase.group {
						return session.PollUsageChallengeGroup(t.Context(), nonce, true)
					}
					return session.PollUsageChallengeAssigned(t.Context(), nonce)
				}
				require.Equal(t, usagePollBusy, run())
				require.False(t, session.ChainMaxKnown())
				session.SetChainMaxNonce(known)
				resumed := run()
				require.Equal(t, pollFirstAnswer, calls)
				require.True(t, resumed.Applied)
			})
		})
	}
}

// Test flow:
//  1. Lose the nonce cap as an assigned verifier returns either terminal RPC code.
//  2. Restore the cap and ask the next verifier at the same floor.
//  3. Require the exact failure on the request and in the committed yield without a repeat call.
func TestUsageChallengeRetainsAssignedFailuresWhileTheCapIsUnknown(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		code   connect.Code
		report types.UsageChallengeRPCCode
	}{
		{connect.CodeUnimplemented, types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED},
		{connect.CodeInvalidArgument, types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_INVALID_ARGUMENT},
	} {
		t.Run(testCase.code.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session, keys := usagePollTestSession(t, pollGroupSize)
				nonce, record := openUsagePollTest(t, session, keys)
				first := usagePollTestSlot(t, session, record.UsageChallengeQueue[0])
				second := usagePollTestSlot(t, session, record.UsageChallengeQueue[1])
				vote := usagePollTestVote(t, session, keys, nonce, second, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
				known := session.chainMaxNonce.Load()
				var calls int
				session.clients[first].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					calls++
					session.SetChainMaxNonce(unknownChainMaxNonce)
					return nil, connect.NewError(testCase.code, errors.New("verifier unavailable"))
				}
				var reports []*types.UsageChallengeRPCFailure
				session.clients[second].(*usagePollClient).verify = func(_ context.Context, _ []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					reports = failures
					return vote, nil
				}
				require.Equal(t, usagePollBusy, session.PollUsageChallengeAssigned(t.Context(), nonce))
				require.False(t, session.ChainMaxKnown())
				session.SetChainMaxNonce(known)
				resumed := session.PollUsageChallengeAssigned(t.Context(), nonce)
				require.Equal(t, pollFirstAnswer, calls)
				require.True(t, resumed.Applied)
				require.Len(t, reports, 1)
				require.Equal(t, record.UsageChallengeQueue[0], reports[0].Address)
				require.Equal(t, testCase.report, reports[0].Code)
				require.Equal(t, record.UsageChallengeOpenedAtMs, reports[0].FloorTimeMs)
				require.Equal(t, session.Nonce(), reports[0].FloorAsOfNonce)
				committed, live := session.sm.Inference(nonce)
				require.True(t, live)
				require.NotEmpty(t, committed.UsageChallengeYields)
				require.Equal(t, testCase.report, committed.UsageChallengeYields[0].RPCCode)
			})
		})
	}
}

// Test flow:
//  1. Block the remaining group verifier while it receives a catch-up chunk.
//  2. Advance the session by another chunk before the verifier acknowledges the first.
//  3. Require one catch-up chunk and one verification request ending at the original nonce.
func TestUsageChallengeGroupAsksOnceAtTheCapturedNonceWhenTheSessionAdvances(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		session, keys := usagePollTestSession(t, pollGroupSize)
		nonce, slot := openGroupAfterAssignedViolation(t, session, keys)
		composeEmptyDiffs(t, session, catchUpChunkSize+1-int(session.Nonce()))
		target := session.Nonce()
		client := &laggingVerifier{usagePollClient: session.clients[slot].(*usagePollClient), gate: make(chan struct{})}
		session.clients[slot] = client
		var requests [][]types.Diff
		client.verify = func(_ context.Context, diffs []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			requests = append(requests, diffs)
			return nil, context.DeadlineExceeded
		}
		done := make(chan UsageChallengePollResult, 1)
		go func() { done <- session.PollUsageChallengeGroup(t.Context(), nonce, false) }()
		synctest.Wait()
		composeEmptyDiffs(t, session, catchUpChunkSize)
		close(client.gate)
		result := <-done
		session.stopSendCatchUps()
		require.Greater(t, session.Nonce(), target)
		require.Len(t, client.first, 1)
		require.Len(t, requests, 1)
		requireContiguous(t, requests[0], target, target)
		require.Equal(t, UsageChallengePollRepeat, result.Outcome)
	})
}

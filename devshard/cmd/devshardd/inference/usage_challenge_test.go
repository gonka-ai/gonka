//go:build devshard_test

package inference

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"common/utils"
	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/observability"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcserver"
	"devshard/types"

	"connectrpc.com/connect"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/productscience/inference/x/inference/calculations"
	chaintypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Test flow:
//  1. Vary the payload fetch result and verifier policy.
//  2. Check how each failure affects the signed outcome.
func TestUsageChallengeFetchClassification(t *testing.T) {
	const (
		unavailable = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE
		mismatch    = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH
	)
	localChainErr := errors.New("chain query unavailable")
	executorErr := errors.New("executor error after retries")
	tests := []struct {
		name       string
		phaseEpoch uint64
		fetchErr   error
		fault      types.UsageChallengeFault
		retry      bool
		mlReason   observability.Reason
		expired    bool
	}{
		{name: "executor failure", phaseEpoch: 10, fetchErr: classifyPayloadFetchError(context.Background(), executorErr), retry: true, mlReason: observability.ReasonPayloadFetchErr},
		{name: "executor did not answer", phaseEpoch: 10, fetchErr: classifyPayloadFetchError(context.Background(), transport.ErrPeerPayloadUnanswered), retry: true, mlReason: observability.ReasonPayloadFetchErr},
		{name: "oversize", phaseEpoch: 10, fetchErr: commonvalidation.ErrPayloadTooLarge, fault: unavailable, mlReason: observability.ReasonPayloadTooLarge},
		{name: "404 in same epoch", phaseEpoch: 10, fetchErr: commonvalidation.ErrPayloadGone, fault: unavailable, mlReason: observability.ReasonPayloadNotFound},
		{name: "404 at next epoch", phaseEpoch: 11, fetchErr: commonvalidation.ErrPayloadGone, fault: unavailable, mlReason: observability.ReasonPayloadNotFound},
		{name: "404 after retention", phaseEpoch: 12, fetchErr: commonvalidation.ErrPayloadGone, expired: true},
		{name: "hash mismatch", phaseEpoch: 10, fetchErr: tagExecutorPayloadFault(commonvalidation.ErrHashMismatch), fault: mismatch, mlReason: observability.ReasonPayloadFetchErr},
		{name: "429 before retry", phaseEpoch: 10, fetchErr: classifyPayloadFetchError(context.Background(), ErrPayloadRateLimited)},
		{name: "429 after retry", phaseEpoch: 10, fetchErr: classifyPayloadFetchError(context.Background(), errors.Join(ErrPayloadRateLimited, errPayloadRateLimitRetried)), retry: true, mlReason: observability.ReasonRateLimited},
		{name: "local peer", phaseEpoch: 10, fetchErr: classifyPayloadFetchError(context.Background(), transport.ErrPeerNotReady)},
		{name: "local chain network", phaseEpoch: 10, fetchErr: localChainErr},
		{name: "local socket network down", phaseEpoch: 10, fetchErr: classifyPayloadFetchError(context.Background(), syscall.ENETDOWN), mlReason: observability.ReasonPayloadFetchErr},
		{name: "local socket route unavailable", phaseEpoch: 10, fetchErr: classifyPayloadFetchError(context.Background(), syscall.ENETUNREACH), mlReason: observability.ReasonPayloadFetchErr},
	}
	for _, testCase := range tests {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/enabled=%t", testCase.name, enabled), func(t *testing.T) {
				ctx := context.Background()
				req := faultReq(10)
				v := newFaultTestValidator(testCase.phaseEpoch, enabled, taggedFetch(testCase.fetchErr), nil, nil)
				got, err := v.CheckUsageChallenge(ctx, req)
				switch {
				case testCase.expired:
					require.NoError(t, err)
					require.Equal(t, devshardpkg.UsageChallengeResult{
						Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
						Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED,
					}, got)
				case testCase.retry:
					require.ErrorIs(t, err, testCase.fetchErr)
					require.Empty(t, got)
					var retryError *devshardpkg.UsageChallengeRetryError
					require.ErrorAs(t, err, &retryError)
					want := devshardpkg.UsageChallengeResult{
						Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
						Fault:   unavailable,
					}
					if !enabled {
						want = devshardpkg.UsageChallengeResult{
							Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
							Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED,
						}
					}
					require.Equal(t, want, retryError.CutoffResult)
				case testCase.fault == 0:
					require.ErrorIs(t, err, testCase.fetchErr)
					require.Equal(t, devshardpkg.UsageChallengeResult{
						Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
						Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH,
					}, got)
				case !enabled:
					require.NoError(t, err)
					require.Equal(t, devshardpkg.UsageChallengeResult{
						Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
						Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED,
					}, got)
				default:
					require.NoError(t, err)
					require.Equal(t, devshardpkg.UsageChallengeResult{
						Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
						Fault:   testCase.fault,
					}, got)
				}
				verdict, mlErr := v.Validate(ctx, req)
				if testCase.mlReason == noExecutorPayloadFault || !enabled {
					require.Nil(t, verdict)
					require.Error(t, mlErr)
					if testCase.expired || !enabled && errors.Is(testCase.fetchErr, commonvalidation.ErrPayloadGone) {
						require.ErrorIs(t, mlErr, devshardpkg.ErrValidationSkipped)
					}
					return
				}
				require.NoError(t, mlErr)
				require.Equal(t, &devshardpkg.ValidateResult{
					Valid:   false,
					Reason:  executorPayloadUnavailableReason,
					Details: []any{"cause", truncateCause(testCase.fetchErr.Error()), "classified_reason", string(testCase.mlReason)},
				}, verdict)
			})
		}
	}
}

// Test flow:
//  1. Supply streams with different choice layouts.
//  2. Check choice zero without invoking model validation.
func TestUsageChallengeChoiceZeroWithoutML(t *testing.T) {
	const options = `{"choices":[{"index":1,"logprobs":{"content":[{"token":"other"}]}},{"index":0,"logprobs":{"content":[{"token":"own"}]}}]}`
	const onlyOther = `{"choices":[{"index":1,"logprobs":{"content":[{"token":"other"}]}},{"index":0,"logprobs":{"content":[]}}]}`
	tests := []struct {
		name      string
		body      string
		fault     types.UsageChallengeFault
		blame     bool
		wantCause types.UsageChallengeInconclusiveReason
	}{
		{name: "JSON choice zero comes second", body: options},
		{name: "JSON positions only in choice one", body: onlyOther, fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM},
		{name: "stream choice zero comes second in a later chunk", body: challengeStream(t, `{"choices":[]}`, options)},
		{name: "stream positions only in choice one", body: challengeStream(t, onlyOther), fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM, blame: true},
		{name: "stream without positions", body: challengeStream(t, `{"choices":[]}`), fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM},
		{name: "undecodable stream", body: challengeStream(t, `{"choices":`), fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD, blame: true},
		{name: "undecodable choices without blame", body: `{"choices":9}`, wantCause: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			req := faultReq(10)
			req.Model = "moonshotai/Kimi-K2.6"
			req.OutputTokens = 4
			fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return []byte(`{"messages":[]}`), []byte(testCase.body), nil
			}
			v := newFaultTestValidator(10, testCase.blame, fetch, nil, nil)
			v.engine = &Engine{validationBudget: newValidationBudget(time.Minute)}
			wrapped := NewLeaseValidator(v, v.phase, nil, storage.LeaseOwner{}, time.Minute)
			require.False(t, wrapped.CanValidate(req.Model))
			_, mlErr := wrapped.Validate(context.Background(), req)
			require.ErrorIs(t, mlErr, devshardpkg.ErrValidationDeferred)
			verifier := wrapped.UsageChallengeEngine()
			require.NotNil(t, verifier)
			got, err := verifier.CheckUsageChallenge(context.Background(), req)
			require.NoError(t, err)
			want := devshardpkg.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID}
			if testCase.fault != 0 {
				want.Outcome = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION
				want.Fault = testCase.fault
			} else if testCase.wantCause != 0 {
				want.Outcome = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER
				want.Reason = testCase.wantCause
			}
			require.Equal(t, want, got)
		})
	}
}

// Test flow:
//  1. Wrap a validator that lacks the CPU check.
//  2. Verify the lease wrapper preserves that limitation.
func TestLeaseValidatorPreservesAbsentUsageChallengeCapability(t *testing.T) {
	wrapped := NewLeaseValidator(nil, nil, nil, storage.LeaseOwner{}, time.Minute)
	require.Nil(t, wrapped.UsageChallengeEngine())
}

// Test flow:
//  1. Vary the opening reason for the same evidence using independent stores to avoid replay.
//  2. Compare the signed answers.
func TestUsageChallengeOpeningReasonDoesNotChangeSignedVote(t *testing.T) {
	const epoch = 10
	owner, verifier, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	body := challengeStream(t, `{"choices":[{"index":0,"logprobs":{"content":[{"token":"text"}]}}]}`)
	request := validateRequestFor(t, []byte(`{"messages":[]}`), []byte(body))
	request.EscrowID, request.InferenceID, request.EpochID = "escrow-1", 1, epoch
	request.ExecutorAddress, request.Model = executor.Address(), "llama"
	request.InputTokens, request.OutputTokens = 10, 4
	var checks atomic.Int32
	validator := newFaultTestValidator(epoch, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		checks.Add(1)
		return []byte(`{"messages":[]}`), []byte(body), nil
	}, nil, nil)

	var first *types.UsageChallengeVote
	for _, reason := range []types.UsageChallengeReason{
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
	} {
		sm, vote := checkFinishedUsage(t, request, validator, owner, verifier, executor, reason)
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, vote.Outcome, "opening reason %s", reason)
		record, ok := sm.Inference(request.InferenceID)
		require.True(t, ok)
		require.Equal(t, reason, record.UsageChallengeReason)
		address, err := sm.VerifyUsageChallengeVote(request.InferenceID, vote)
		require.NoError(t, err)
		require.Equal(t, verifier.Address(), address)
		if first == nil {
			first = vote
		} else {
			require.True(t, proto.Equal(first, vote), "the opening reason changed the signed CPU vote")
		}
	}
	require.EqualValues(t, 2, checks.Load())
}

func checkFinishedUsage(t *testing.T, request devshardpkg.ValidateRequest, validator *Validator,
	owner, verifier, executor *signing.Secp256k1Signer, reason types.UsageChallengeReason, timeout ...time.Duration,
) (*state.StateMachine, *types.UsageChallengeVote) {
	t.Helper()
	const version, balance = "v7", 10_000
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{verifier, executor})
	config := testutil.DefaultConfig(len(group))
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: request.EscrowID, EpochID: request.EpochID, Version: version, CreatorAddr: owner.Address(),
		Config: config, Group: group, InitialBalance: balance,
	}))
	sm, err := state.NewStateMachine(request.EscrowID, config, group, balance, owner.Address(),
		signing.NewSecp256k1Verifier(), store, state.WithStateRootAndProtocolVersion(version))
	require.NoError(t, err)

	saved := sm.ExportState()
	saved.LatestNonce = request.InferenceID + 1
	saved.HostStats[1].Assigned = 1
	reserved := (request.InputTokens + request.OutputTokens + 1) * config.TokenPrice
	saved.Balance -= reserved
	saved.Inferences[request.InferenceID] = &types.InferenceRecord{
		Status: types.StatusStarted, ExecutorSlot: 1, Model: request.Model,
		PromptHash: request.PromptHash, ReservedCost: reserved,
	}
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, &types.FloorIndexProto{
		Entries: []*types.FloorIndexEntryProto{{Nonce: saved.LatestNonce, Height: 1, Hash: []byte{1}, TimeMs: 1000}},
	})
	require.NoError(t, err)
	require.NoError(t, sm.RestoreStateWithFloor(saved, floor))

	finish := &types.MsgFinishInference{
		InferenceId: request.InferenceID, EscrowId: request.EscrowID, ExecutorSlot: 1,
		InputTokens: request.InputTokens, OutputTokens: request.OutputTokens,
		ResponseHash: request.ResponseHash, ServedHash: request.ServedHash,
		ObservedHeight: 1, ObservedBlockHash: []byte{1}, ObservedTimeMs: 1000,
	}
	finish.ProposerSig = testutil.SignProposerTx(t, executor, finish)
	tx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}
	_, err = sm.ApplyDiff(testutil.SignDiff(t, owner, request.EscrowID, sm.LatestNonce()+1, []*types.DevshardTx{tx}))
	require.NoError(t, err)
	h, err := host.NewHost(sm, verifier, nil, request.EscrowID, group, nil,
		host.WithValidator(validator), host.WithStorage(store), host.WithEpochID(request.EpochID))
	require.NoError(t, err)
	t.Cleanup(h.Close)
	open := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{
		InferenceId: request.InferenceID, Reason: reason,
	}}}
	diff := testutil.SignDiff(t, owner, request.EscrowID, sm.LatestNonce()+1, []*types.DevshardTx{open})
	ctx := t.Context()
	if len(timeout) > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout[0])
		defer cancel()
	}
	vote, err := h.VerifyUsageChallenge(ctx, request.InferenceID, []types.Diff{diff}, nil)
	require.NoError(t, err, "opening reason %s", reason)
	require.NotNil(t, vote)
	data, err := store.LoadUsageChallengeVote(ctx, request.EscrowID, request.InferenceID)
	require.NoError(t, err)
	stored := new(types.UsageChallengeVote)
	require.NoError(t, proto.Unmarshal(data, stored))
	require.True(t, proto.Equal(vote, stored))
	return sm, vote
}

// Test flow:
//  1. Fetch signed evidence through the payload RPC.
//  2. Check retry counts and compare CPU and model verdicts.
func TestUsageChallengeSignedPayloadRPC(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	setPayloadRateLimitRetryDelay(t, time.Millisecond, time.Millisecond)
	const (
		mismatch    = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH
		malformed   = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD
		unavailable = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE
		empty       = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM
		inflated    = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED
	)
	defaultLimitBody := fmt.Sprintf(usageAllowanceTestAnswer, usageTestLogprobs(calculations.DefaultMaxTokens+1))
	for _, testCase := range []struct {
		name       string
		body       string
		prompt     string
		mutate     func(*devshardpkg.ValidateRequest)
		fault      types.UsageChallengeFault
		deviation  int64
		malformed  bool
		badSig     bool
		rateLimits int32
	}{
		{name: "signed nonempty payload"},
		{name: "four unobserved positions", mutate: func(req *devshardpkg.ValidateRequest) { req.OutputTokens = 5 }, fault: inflated, deviation: 4},
		{name: "claim equals explicit max tokens", prompt: `{"messages":[],"max_tokens":3}`, mutate: func(req *devshardpkg.ValidateRequest) { req.OutputTokens = 3 }},
		{name: "claim exceeds explicit max tokens by one", prompt: `{"messages":[],"max_tokens":3e0}`, fault: inflated, deviation: 1},
		{name: "claim equals explicit max completion tokens", prompt: `{"messages":[],"max_completion_tokens":4}`},
		{name: "claim exceeds explicit max completion tokens by one", prompt: `{"messages":[],"max_completion_tokens":3}`, fault: inflated, deviation: 1},
		{name: "claim equals default max tokens", body: defaultLimitBody, mutate: func(req *devshardpkg.ValidateRequest) { req.OutputTokens = calculations.DefaultMaxTokens }},
		{name: "claim exceeds default max tokens by one", body: defaultLimitBody, mutate: func(req *devshardpkg.ValidateRequest) { req.OutputTokens = calculations.DefaultMaxTokens + 1 }, fault: inflated, deviation: 1},
		{name: "zero max tokens", body: defaultLimitBody, prompt: `{"messages":[],"max_tokens":0,"max_completion_tokens":3}`, mutate: func(req *devshardpkg.ValidateRequest) { req.OutputTokens = calculations.DefaultMaxTokens + 1 }},
		{name: "negative max tokens", body: defaultLimitBody, prompt: `{"messages":[],"max_tokens":-1,"max_completion_tokens":3}`, mutate: func(req *devshardpkg.ValidateRequest) { req.OutputTokens = calculations.DefaultMaxTokens + 1 }},
		{name: "zero max completion tokens", body: defaultLimitBody, prompt: `{"messages":[],"max_completion_tokens":0}`, mutate: func(req *devshardpkg.ValidateRequest) { req.OutputTokens = calculations.DefaultMaxTokens + 1 }},
		{name: "negative max completion tokens", body: defaultLimitBody, prompt: `{"messages":[],"max_completion_tokens":-1}`, mutate: func(req *devshardpkg.ValidateRequest) { req.OutputTokens = calculations.DefaultMaxTokens + 1 }},
		{name: "signed stream has positions only in choice one", fault: empty, body: challengeStream(t, `{"choices":[{"index":1,"logprobs":{"content":[{"token":"other"}]}}]}`)},
		{name: "signed stream has choice zero second", body: challengeStream(t, `{"choices":[{"index":1},{"index":0,"logprobs":{"content":[{"token":"own"}]}}]}`)},
		{name: "prompt hash", fault: mismatch, mutate: func(req *devshardpkg.ValidateRequest) { req.PromptHash = nil }},
		{name: "response hash", fault: mismatch, mutate: func(req *devshardpkg.ValidateRequest) { req.ResponseHash = nil }},
		{name: "served hash", fault: mismatch, mutate: func(req *devshardpkg.ValidateRequest) { req.ServedHash = nil }},
		{name: "executor signature", fault: mismatch, badSig: true},
		{name: "malformed stored body", fault: malformed, malformed: true},
		{name: "429 retry preserves the full settlement charge", rateLimits: 1},
		{name: "429 retry remains limited", rateLimits: math.MaxInt32},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				prompt := []byte(`{"messages":[]}`)
				if testCase.prompt != "" {
					prompt = []byte(testCase.prompt)
				}
				body := []byte(`{"choices":[{"index":0,"logprobs":{"content":[{"token":"text"}]}}]}`)
				if testCase.body != "" {
					body = []byte(testCase.body)
				}
				request := validateRequestFor(t, prompt, body)
				if testCase.malformed {
					body = []byte(`{"choices":`)
					hash := sha256.Sum256(body)
					request.ResponseHash = hash[:]
				}
				request.EpochID, request.InferenceID, request.OutputTokens = 10, 42, 4
				request.EscrowID, request.ExecutorAddress = "escrow-1", "executor"
				if testCase.mutate != nil {
					testCase.mutate(&request)
				}
				checkSettlement := testCase.rateLimits == 1
				var owner, verifier, executor *signing.Secp256k1Signer
				if checkSettlement {
					owner, verifier, executor = testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
					request.ExecutorAddress, request.Model = executor.Address(), "llama"
					request.InputTokens = 10
				}

				key := secp256k1.GenPrivKey()
				pubKey := base64.StdEncoding.EncodeToString(key.PubKey().Bytes())
				recorder := challengePayloadRecorder{key: key, query: challengePayloadQuery{pubKey: pubKey}}
				sig, err := calculations.Sign(recorder, calculations.SignatureComponents{
					Payload:         "42" + utils.GenerateSHA256HashBytes(prompt) + utils.GenerateSHA256HashBytes(body),
					TransferAddress: request.ExecutorAddress,
				}, calculations.Developer)
				require.NoError(t, err)
				if testCase.badSig {
					sig = "invalid"
				}
				var calls atomic.Int32
				rpc := newUsagePayloadClient(t, func(_ context.Context, _ rpcserver.SessionCore, _ string, req *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
					if calls.Add(1) <= testCase.rateLimits {
						return nil, rateLimitedRPC()
					}
					return &rpcpb.GetPayloadResponse{InferenceId: req.GetInferenceId(), PromptPayload: prompt, ResponsePayload: body, ExecutorSignature: sig}, nil
				})
				const url = "http://unused"
				v := newFaultTestValidator(10, true, nil, nil, nil)
				v.bridge, v.recorder = hostInfoBridge{url: url}, recorder
				v.SetPayloadRPC(testutil.MustGenerateKey(t), transport.ParseRPCEndpoints(transport.EndpointPayload))
				v.payloadRPCs = map[string]payloadRPCEntry{
					request.ExecutorAddress + "\x00" + url + "\x00" + request.EscrowID: {rpc: rpc, epoch: request.EpochID},
				}
				if checkSettlement {
					assertUsageRetryPaid(t, request, v, owner, verifier, executor)
					require.EqualValues(t, 2, calls.Load())
					return
				}
				got, err := v.CheckUsageChallenge(context.Background(), request)
				if testCase.rateLimits == math.MaxInt32 {
					require.ErrorIs(t, err, ErrPayloadRateLimited)
					require.Empty(t, got)
					require.EqualValues(t, 2, calls.Load())
					verdict, err := v.Validate(context.Background(), request)
					require.NoError(t, err)
					require.NotNil(t, verdict)
					require.False(t, verdict.Valid)
					require.Equal(t, executorPayloadUnavailableReason, verdict.Reason)
					return
				}
				require.NoError(t, err)
				if testCase.rateLimits > 0 {
					require.EqualValues(t, 2, calls.Load())
				} else {
					require.EqualValues(t, 1, calls.Load())
				}
				if testCase.fault == 0 {
					require.Equal(t, devshardpkg.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID}, got)
					return
				}
				require.Equal(t, devshardpkg.UsageChallengeResult{
					Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
					Fault:     testCase.fault,
					Deviation: testCase.deviation,
				}, got, "signed claim violation must carry its measured deviation")
				if testCase.fault == empty || testCase.deviation > 0 {
					return
				}
				verdict, err := v.Validate(context.Background(), request)
				require.NoError(t, err)
				require.NotNil(t, verdict)
				require.False(t, verdict.Valid)
				require.Equal(t, executorPayloadUnavailableReason, verdict.Reason)
				if testCase.malformed {
					require.Contains(t, fmt.Sprint(verdict.Details), commonvalidation.ErrHashMismatch.Error())
				}
			})
		})
	}
}

// Test flow:
//  1. Publish the deadline error only after the stalled RPC or the rate-limit wait is observed.
//  2. Check call counts and distinguish interrupted checks from executor faults.
func TestUsageChallengePayloadWindow(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	previousBackoff := payloadFetchRetryBackoff
	payloadFetchRetryBackoff = time.Millisecond
	t.Cleanup(func() { payloadFetchRetryBackoff = previousBackoff })

	refused := connect.NewError(connect.CodeInternal, errors.New("executor refused payload"))
	violation := devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE,
	}
	for _, testCase := range []struct {
		name         string
		firstReply   error
		waitAfter429 bool
		localFailure error
		cancel       bool
		blameOff     bool
		isML         bool
		calls        int32
		wantErr      error
		want         devshardpkg.UsageChallengeResult
	}{
		{name: "RPC refusal then stalled retry", firstReply: refused, calls: 2, want: violation},
		{name: "deadline during the 429 wait", firstReply: rateLimitedRPC(), waitAfter429: true, calls: 1, want: violation},
		{name: "429 then stalled retry", firstReply: rateLimitedRPC(), calls: 2, want: violation},
		{name: "deadline without prior refusal", calls: 1, wantErr: context.DeadlineExceeded},
		{name: "cancel after RPC refusal", firstReply: refused, cancel: true, calls: 2, wantErr: context.Canceled},
		{name: "local network failure then stalled retry", localFailure: syscall.ENETDOWN, calls: 1, wantErr: context.DeadlineExceeded},
		{name: "fetch blame disabled", firstReply: refused, blameOff: true, calls: 2, want: devshardpkg.UsageChallengeResult{
			Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
			Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED,
		}},
		{name: "ML after RPC refusal and deadline", firstReply: refused, isML: true, calls: 2, wantErr: context.DeadlineExceeded},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limitWait := time.Millisecond
				if testCase.waitAfter429 {
					limitWait = 10 * time.Second
				}
				setPayloadRateLimitRetryDelay(t, limitWait, limitWait)
				held := make(chan struct{}, 1)
				stopHandlers := make(chan struct{})
				var calls atomic.Int32
				rpc := newUsagePayloadClient(t, func(ctx context.Context, _ rpcserver.SessionCore, _ string, _ *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
					if calls.Add(1) == 1 && testCase.firstReply != nil {
						return nil, testCase.firstReply
					}
					select {
					case held <- struct{}{}:
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-stopHandlers:
						return nil, context.Canceled
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-stopHandlers:
						return nil, context.Canceled
					}
				})
				defer close(stopHandlers)

				const url = "http://unused"
				req := faultReq(10)
				req.EscrowID, req.ExecutorAddress = "escrow-1", "executor"
				signer := testutil.MustGenerateKey(t)
				boundary := held
				if testCase.waitAfter429 || testCase.localFailure != nil {
					admission := &usageChallengePayloadAdmission{firstError: testCase.localFailure}
					if testCase.waitAfter429 {
						admission.rateLimited = make(chan struct{}, 1)
						boundary = admission.rateLimited
					}
					cfg := transport.DefaultClientConfig()
					cfg.Admission, cfg.ParticipantKey = admission, req.ExecutorAddress
					rpc.HTTPClient = transport.NewHTTPClient(rpc.BaseURL(), req.EscrowID, signer, cfg)
				}
				v := newFaultTestValidator(10, !testCase.blameOff, nil, nil, nil)
				v.bridge, v.recorder = hostInfoBridge{url: url}, challengePayloadRecorder{key: secp256k1.GenPrivKey()}
				v.SetPayloadRPC(signer, transport.ParseRPCEndpoints(transport.EndpointPayload))
				v.payloadRPCs = map[string]payloadRPCEntry{
					req.ExecutorAddress + "\x00" + url + "\x00" + req.EscrowID: {rpc: rpc, epoch: req.EpochID},
				}

				ctx, cancel := context.WithCancel(t.Context())
				window := &usageChallengePayloadWindow{Context: ctx, done: make(chan struct{})}
				var checkCtx context.Context = window
				if testCase.cancel {
					checkCtx = ctx
				}
				var got devshardpkg.UsageChallengeResult
				var mlVerdict *devshardpkg.ValidateResult
				var err error
				done := make(chan struct{})
				go func() {
					defer close(done)
					if testCase.isML {
						mlVerdict, err = v.Validate(checkCtx, req)
					} else {
						got, err = v.CheckUsageChallenge(checkCtx, req)
					}
				}()
				defer func() {
					cancel()
					if window.Err() == nil {
						window.finish(context.Canceled)
					}
					<-done
				}()

				select {
				case <-boundary:
				case <-done:
					t.Fatalf("check returned before reaching the stalled fetch or 429 wait: %v", err)
				}
				if testCase.cancel {
					cancel()
				} else {
					window.finish(context.DeadlineExceeded)
				}
				<-done
				require.Equal(t, testCase.calls, calls.Load())
				if testCase.wantErr != nil {
					require.ErrorIs(t, err, testCase.wantErr)
				} else {
					require.NoError(t, err)
				}
				if testCase.isML {
					require.Nil(t, mlVerdict)
					require.NotErrorIs(t, err, errExecutorPayloadFault)
				} else {
					require.Equal(t, testCase.want, got)
				}
			})
		})
	}
}

func initializePayloadFetchGateBeforeSynctest() {
	_, stop := transport.WithPayloadFetchCancel(context.Background())
	stop()
}

func newUsagePayloadClient(t *testing.T, serve rpcserver.GetPayloadFunc) *transport.RPCClient {
	t.Helper()
	const baseURL, escrowID = "http://payload.test", "escrow-1"
	address := testutil.MustGenerateKey(t).Address()
	signer := testutil.MustGenerateKey(t)
	// This peer attaches only once, so its token must cover a full usage challenge.
	auth := rpcserver.NewPeerAuthHandler(signing.NewSecp256k1Verifier(), address, rpcserver.PeerAuthConfig{
		SessionTTL: state.UsageChallengeWindow,
	})
	t.Cleanup(auth.Close)
	lookup := payloadGroupLookup{}
	mux := rpcserver.NewMux(auth, rpcserver.NewSessionHandler(lookup), rpcserver.WithPayloadService(rpcserver.NewPayloadHandler(lookup, serve)))
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mux.ServeHTTP(writer, request.WithContext(rpcserver.WithEscrowID(request.Context(), escrowID)))
	})
	connection, err := transport.NewAttachedPeerForTest(transport.PeerConnConfig{
		BaseURL: baseURL, HostAddress: address, Signer: signer, DirectMux: true, DoorEscrowID: escrowID,
	}, testutil.HandlerRoundTripper{Handler: handler})
	require.NoError(t, err)
	t.Cleanup(connection.Close)
	client := transport.NewRPCClient(transport.NewHTTPClient(baseURL, escrowID, signer), connection, transport.ParseRPCEndpoints(transport.EndpointPayload))
	t.Cleanup(client.Close)
	return client
}

type usageChallengePayloadWindow struct {
	context.Context
	done chan struct{}
	err  error
}

func (w *usageChallengePayloadWindow) Done() <-chan struct{} { return w.done }

func (w *usageChallengePayloadWindow) Err() error {
	select {
	case <-w.done:
		return w.err
	default:
		return nil
	}
}

func (w *usageChallengePayloadWindow) finish(err error) {
	w.err = err
	close(w.done)
}

type usageChallengePayloadAdmission struct {
	firstError  error
	rateLimited chan struct{}
}

func (a *usageChallengePayloadAdmission) AllowRequest(string, string) error {
	err := a.firstError
	a.firstError = nil
	return err
}

func (a *usageChallengePayloadAdmission) ObserveResult(_, _ string, status int) {
	if status == http.StatusTooManyRequests && a.rateLimited != nil {
		select {
		case a.rateLimited <- struct{}{}:
		default:
		}
	}
}

func (*usageChallengePayloadAdmission) ObserveTransportFailure(string, string, error) {}

func assertUsageRetryPaid(t *testing.T, request devshardpkg.ValidateRequest, validator *Validator,
	owner, verifier, executor *signing.Secp256k1Signer,
) {
	t.Helper()
	sm, vote := checkFinishedUsage(t, request, validator, owner, verifier, executor,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND)
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, vote.Outcome)
	apply := func(txs ...*types.DevshardTx) {
		t.Helper()
		_, err := sm.ApplyDiff(testutil.SignDiff(t, owner, request.EscrowID, sm.LatestNonce()+1, txs))
		require.NoError(t, err)
	}
	apply(&types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
		InferenceId: request.InferenceID, Vote: vote,
	}}})
	record, ok := sm.Inference(request.InferenceID)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, record.Status)
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, record.UsageChallengeClosure)
	require.Equal(t, request.InputTokens+request.OutputTokens, record.ActualCost)

	apply(&types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}})
	for range len(sm.ExportState().Group) {
		apply()
	}
	settled := sm.ExportState()
	require.Equal(t, types.PhaseSettlement, settled.Phase)
	root, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	content, err := proto.Marshal(&types.StateSignatureContent{
		EscrowId: request.EscrowID, Nonce: settled.LatestNonce, StateRoot: root,
	})
	require.NoError(t, err)
	verifierSig, err := verifier.Sign(content)
	require.NoError(t, err)
	executorSig, err := executor.Sign(content)
	require.NoError(t, err)
	payload, err := state.BuildSettlement(request.EscrowID, *settled, map[uint32][]byte{0: verifierSig, 1: executorSig}, settled.LatestNonce)
	require.NoError(t, err)
	verifiedRoot, err := state.VerifySettlement(*payload, settled.Group, signing.NewSecp256k1Verifier(), settled.WarmKeys)
	require.NoError(t, err)
	require.Equal(t, root, verifiedRoot)
	require.Equal(t, request.EscrowID, payload.EscrowID)
	require.Equal(t, record.ActualCost, payload.HostStats[1].Cost)
	require.EqualValues(t, 1, payload.HostStats[1].Finished)
	require.Zero(t, payload.HostStats[1].Invalid)
}

func challengeStream(t *testing.T, events ...string) string {
	t.Helper()
	lines := make([]string, 0, len(events)+1)
	for _, event := range events {
		lines = append(lines, "data: "+event)
	}
	lines = append(lines, "data: [DONE]")
	body, err := json.Marshal(map[string][]string{"events": lines})
	require.NoError(t, err)
	return string(body)
}

type challengePayloadQuery struct {
	oogQueryClient
	pubKey string
}

func (q challengePayloadQuery) AccountByAddress(context.Context, *chaintypes.QueryAccountByAddressRequest, ...grpc.CallOption) (*chaintypes.QueryAccountByAddressResponse, error) {
	return &chaintypes.QueryAccountByAddressResponse{Pubkey: q.pubKey}, nil
}

type challengePayloadRecorder struct {
	oogRecorder
	key   *secp256k1.PrivKey
	query challengePayloadQuery
}

func (r challengePayloadRecorder) NewInferenceQueryClient() chaintypes.QueryClient { return r.query }

func (r challengePayloadRecorder) SignBytes(data []byte) (string, error) {
	sig, err := r.key.Sign(data)
	return base64.StdEncoding.EncodeToString(sig), err
}

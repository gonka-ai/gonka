//go:build devshard_test

package inference

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"common/utils"
	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/internal/testutil"
	"devshard/state"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcserver"
	"devshard/types"

	"connectrpc.com/connect"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Return an availability error from GetPayload for a short outage, with signed evidence ready to serve afterwards.
//  2. Run the host's assigned CPU check through the outage and verify the signed VALID reply.
func TestUsageChallengeRecoversAfterExecutorOutage(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	const (
		outageDuration = 20 * time.Second
		outageMessage  = "executor temporarily unavailable"
	)
	for _, code := range []connect.Code{connect.CodeInternal, connect.CodeUnavailable} {
		t.Run(code.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				vote, cutoff := checkUsageChallengePayloadOutage(t, true, func(context.Context) error {
					if time.Since(started) < outageDuration {
						return connect.NewError(code, errors.New(outageMessage))
					}
					return nil
				})
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, vote.Outcome)
				require.False(t, time.Now().Before(started.Add(outageDuration)))
				require.True(t, time.Now().Before(cutoff))
			})
		})
	}
}

// Test flow:
//  1. Fail every payload request throughout the host's verification window.
//  2. Require the signed reply at the cutoff, with the fault attributed according to the fetch blame setting.
func TestUsageChallengeSignsAvailabilityOnlyAtCutoff(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	const outageMessage = "executor unavailable"
	for _, blameEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("blame=%t", blameEnabled), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				vote, cutoff := checkUsageChallengePayloadOutage(t, blameEnabled, func(context.Context) error {
					return connect.NewError(connect.CodeInternal, errors.New(outageMessage))
				})
				require.Equal(t, cutoff, time.Now())
				if blameEnabled {
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, vote.Outcome)
					require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE, vote.Fault)
				} else {
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, vote.Outcome)
					require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED, vote.Reason)
				}
			})
		})
	}
}

// Test flow:
//  1. Receive executor errors on completed checks, then leave the final payload request at 152.5s unanswered until the 170s cutoff.
//  2. Require the previous availability evidence to produce a signed violation at the cutoff.
func TestUsageChallengeOutagePersistsDuringLastFetch(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	const (
		refusalDuration = 150 * time.Second
		outageMessage   = "executor unavailable"
	)
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		var stalled atomic.Bool
		var interruptedAt time.Time
		vote, cutoff := checkUsageChallengePayloadOutage(t, true, func(ctx context.Context) error {
			if time.Since(started) < refusalDuration {
				return connect.NewError(connect.CodeInternal, errors.New(outageMessage))
			}
			stalled.Store(true)
			<-ctx.Done()
			interruptedAt = time.Now()
			return ctx.Err()
		})
		require.Equal(t, cutoff, time.Now())
		require.True(t, stalled.Load())
		require.Equal(t, cutoff, interruptedAt)
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, vote.Outcome)
		require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE, vote.Fault)
	})
}

// Test flow:
//  1. Keep the executor peer unready for the full check, so the payload fetch exhausts its readiness budget repeatedly.
//  2. Require the signed availability violation at the cutoff even when the last readiness wait is cut short.
func TestUsageChallengeSilentAttachUntilCutoff(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	const (
		baseURL       = "http://payload.test"
		escrowID      = "escrow-1"
		claimedTokens = 1
		responseJSON  = `{"choices":[]}`
	)
	synctest.Test(t, func(t *testing.T) {
		signer := testutil.MustGenerateKey(t)
		connection := transport.NewPeerConn(transport.PeerConnConfig{
			BaseURL: baseURL, HostAddress: testutil.MustGenerateKey(t).Address(), Signer: signer, DirectMux: true, DoorEscrowID: escrowID,
		})
		t.Cleanup(connection.Close)
		client := transport.NewRPCClient(transport.NewHTTPClient(baseURL, escrowID, signer), connection, transport.ParseRPCEndpoints(transport.EndpointPayload))
		t.Cleanup(client.Close)
		fetch := usageChallengeTestRPCFetch(client, challengePayloadRecorder{key: secp256k1.GenPrivKey()})
		var cutoff time.Time
		vote := verifyPayloadAnswer(t, []byte(responseJSON), claimedTokens, func(ctx context.Context, request devshardpkg.ValidateRequest, inferenceID string, epochID uint64) ([]byte, []byte, error) {
			cutoff, _ = ctx.Deadline()
			return fetch(ctx, request, inferenceID, epochID)
		})
		require.Equal(t, cutoff, time.Now())
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, vote.Outcome)
		require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE, vote.Fault)
	})
}

// Test flow:
//  1. Observe an executor outage, then have the verifier's own network fail on subsequent checks.
//  2. Require the final signed verifier failure at the cutoff.
func TestUsageChallengeLocalFailureSupersedesAvailabilityRetry(t *testing.T) {
	const (
		epochID      = 10
		inferenceID  = 1
		escrowID     = "escrow-1"
		model        = "model"
		promptJSON   = `{"messages":[]}`
		responseJSON = `{"choices":[]}`
	)
	for _, testCase := range []struct {
		name         string
		localFailure func(context.Context) error
	}{
		{name: "network down", localFailure: func(ctx context.Context) error { return classifyPayloadFetchError(ctx, syscall.ENETDOWN) }},
		{name: "key lookup interrupted", localFailure: func(ctx context.Context) error {
			<-ctx.Done()
			return fmt.Errorf("resolve executor pubkeys: %w", ctx.Err())
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, verifier, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
				request := validateRequestFor(t, []byte(promptJSON), []byte(responseJSON))
				request.EscrowID, request.InferenceID, request.EpochID = escrowID, inferenceID, epochID
				request.ExecutorAddress, request.Model = executor.Address(), model
				var attempted bool
				var cutoff time.Time
				validator := newFaultTestValidator(epochID, true, func(ctx context.Context, _ devshardpkg.ValidateRequest, _ string, _ uint64) ([]byte, []byte, error) {
					cutoff, _ = ctx.Deadline()
					if !attempted {
						attempted = true
						return nil, nil, classifyPayloadFetchError(ctx, syscall.ECONNREFUSED)
					}
					return nil, nil, testCase.localFailure(ctx)
				}, nil, nil)
				machine, vote := checkFinishedUsage(t, request, validator, owner, verifier, executor, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM)
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, vote.Outcome)
				require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH, vote.Reason)
				require.Equal(t, cutoff, time.Now())
				address, err := machine.VerifyUsageChallengeVote(inferenceID, vote)
				require.NoError(t, err)
				require.Equal(t, verifier.Address(), address)
			})
		})
	}
}

func checkUsageChallengePayloadOutage(t *testing.T, blameEnabled bool, failure func(context.Context) error) (*types.UsageChallengeVote, time.Time) {
	t.Helper()
	const (
		epochID       = 10
		inferenceID   = 42
		escrowID      = "escrow-1"
		model         = "model"
		claimedTokens = 1
		promptJSON    = `{"messages":[]}`
		responseJSON  = `{"choices":[{"index":0,"logprobs":{"content":[{"token":"text"}]}}]}`
	)
	owner, verifier, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	prompt, response := []byte(promptJSON), []byte(responseJSON)
	request := validateRequestFor(t, prompt, response)
	request.EscrowID, request.InferenceID, request.EpochID = escrowID, inferenceID, epochID
	request.ExecutorAddress, request.Model, request.OutputTokens = executor.Address(), model, claimedTokens
	fetch := signedUsageChallengeTestFetch(t, request, prompt, response, false, failure)
	var cutoff time.Time
	validator := newFaultTestValidator(epochID, blameEnabled, func(ctx context.Context, request devshardpkg.ValidateRequest, inferenceID string, epochID uint64) ([]byte, []byte, error) {
		cutoff, _ = ctx.Deadline()
		return fetch(ctx, request, inferenceID, epochID)
	}, nil, nil)
	machine, vote := checkFinishedUsage(t, request, validator, owner, verifier, executor, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM, state.UsageChallengeWindow)
	address, err := machine.VerifyUsageChallengeVote(inferenceID, vote)
	require.NoError(t, err)
	require.Equal(t, verifier.Address(), address)
	return vote, cutoff
}

// Test flow:
//  1. Execute a terminal error stream and check its saved hashes.
//  2. Verify signed outcomes with and without claimed tokens and compare an empty stream.
func TestUsageChallengeSignsTerminalErrorOnlyWithoutClaimedTokens(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	const prompt = `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"list index out of range\",\"type\":\"InternalServerError\",\"code\":500}}\n\ndata: [DONE]\n\n"))
	})
	client := &http.Client{Transport: testutil.HandlerRoundTripper{Handler: handler}}
	payloads := &recordingPayloadStore{}
	result, err := executeInference(t.Context(), devshardpkg.ExecuteRequest{
		InferenceID: 1, EscrowID: "escrow-1", Model: "m", Prompt: []byte(prompt), ResponseWriter: httptest.NewRecorder(),
	}, payloads, 10, func(ctx context.Context, _ string, requestBody []byte) (*http.Response, error) {
		call, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://inference.test", strings.NewReader(string(requestBody)))
		if err != nil {
			return nil, err
		}
		return client.Do(call)
	}, fixedChainParams{}, false, fixedVocabularySize(0))
	require.NoError(t, err)
	require.Zero(t, result.InputTokens)
	require.Zero(t, result.OutputTokens)
	canonicalPrompt, err := devshardpkg.CanonicalizeCommittedPrompt([]byte(prompt))
	require.NoError(t, err)
	bound := validateRequestFor(t, canonicalPrompt, payloads.responsePayload)
	require.Equal(t, result.ResponseHash, bound.ResponseHash)
	require.Equal(t, result.ServedHash, bound.ServedHash)

	for _, testCase := range []struct {
		name          string
		body          []byte
		input, output uint64
		terminal      bool
	}{
		{name: "terminal error and zero tokens", body: payloads.responsePayload, terminal: true},
		{name: "terminal error and one output token", body: payloads.responsePayload, output: 1},
		{name: "terminal error and one input token", body: payloads.responsePayload, input: 1},
		{name: "empty stream and zero tokens", body: []byte(challengeStream(t, `{"choices":[]}`))},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, verifier, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
				request := validateRequestFor(t, canonicalPrompt, testCase.body)
				request.EscrowID, request.InferenceID, request.EpochID = "escrow-1", 1, 10
				request.ExecutorAddress, request.Model = executor.Address(), "m"
				request.InputTokens, request.OutputTokens = testCase.input, testCase.output
				fetch := signedUsageChallengeTestFetch(t, request, canonicalPrompt, testCase.body, false)
				validator := newFaultTestValidator(10, true, fetch, nil, nil)
				machine, vote := checkFinishedUsage(t, request, validator, owner, verifier, executor, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM)
				address, err := machine.VerifyUsageChallengeVote(request.InferenceID, vote)
				require.NoError(t, err)
				require.Equal(t, verifier.Address(), address)
				if testCase.terminal {
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD, vote.Outcome)
					require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR, vote.Reason)
					require.Zero(t, vote.Fault)
					return
				}
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, vote.Outcome)
				require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM, vote.Fault)
			})
		})
	}
}

// Test flow:
//  1. Fetch faulty evidence with each blame policy.
//  2. Compare the result before expiry, at the deadline and after cancellation.
func TestUsageChallengeEstablishedFaultAtDeadline(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	const (
		mismatch    = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH
		unavailable = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE
		malformed   = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD
		empty       = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM
	)
	for _, testCase := range []struct {
		name         string
		body         string
		badHash      bool
		badSignature bool
		fetchErr     error
		phase        uint64
		fault        types.UsageChallengeFault
		alwaysBlamed bool
	}{
		{name: "verified hash mismatch", badHash: true, fault: mismatch, phase: 10},
		{name: "verified signature mismatch", badSignature: true, fault: mismatch, phase: 10},
		{name: "retained payload gone", fetchErr: commonvalidation.ErrPayloadGone, fault: unavailable, phase: 11},
		{name: "payload expired", fetchErr: commonvalidation.ErrPayloadGone, phase: 12},
		{name: "oversize payload", fetchErr: commonvalidation.ErrPayloadTooLarge, fault: unavailable, phase: 10},
		{name: "received malformed body", body: `{"choices":9}`, fault: malformed, phase: 10},
		{name: "received empty stream", body: challengeStream(t, `{"choices":[]}`), fault: empty, phase: 10, alwaysBlamed: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			prompt := []byte(`{"messages":[]}`)
			body := []byte(testCase.body)
			if testCase.body == "" {
				body = []byte(`{"choices":[{"index":0,"logprobs":{"content":[{"token":"text"}]}}]}`)
			}
			request := validateRequestFor(t, prompt, body)
			request.InferenceID, request.EpochID = 42, 10
			request.EscrowID, request.ExecutorAddress = "escrow-1", "executor"
			if testCase.badHash {
				request.ResponseHash[0] ^= 1
			}
			for _, end := range []struct {
				name string
				err  error
			}{
				{name: "live"},
				{name: "deadline", err: context.DeadlineExceeded},
				{name: "canceled", err: context.Canceled},
			} {
				for _, blame := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/blame=%t", end.name, blame), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							fetch := taggedFetch(testCase.fetchErr)
							if testCase.fetchErr == nil {
								fetch = signedUsageChallengeTestFetch(t, request, prompt, body, testCase.badSignature)
							}
							window := &usageChallengePayloadWindow{Context: t.Context(), done: make(chan struct{})}
							validator := newFaultTestValidator(testCase.phase, blame, func(ctx context.Context, request devshardpkg.ValidateRequest, id string, epoch uint64) ([]byte, []byte, error) {
								prompt, response, err := fetch(ctx, request, id, epoch)
								if end.err != nil {
									window.finish(end.err)
								}
								return prompt, response, err
							}, nil, nil)
							got, err := validator.CheckUsageChallenge(window, request)
							if end.err == context.Canceled {
								require.ErrorIs(t, err, context.Canceled)
								require.Empty(t, got)
								return
							}
							require.NoError(t, err)
							want := devshardpkg.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, Fault: testCase.fault}
							switch {
							case testCase.fault == 0:
								want = devshardpkg.UsageChallengeResult{
									Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
									Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED,
								}
							case !blame && !testCase.alwaysBlamed:
								want = devshardpkg.UsageChallengeResult{
									Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
									Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED,
								}
							}
							require.Equal(t, want, got)
						})
					})
				}
			}
		})
	}
}

// Test flow:
//  1. Follow an executor refusal with a failed local dial reported to the fetch loop as Unavailable.
//  2. Verify the signed answer attributes the retry failure to the verifier.
func TestUsageChallengeSignsLocalFailureAfterExecutorRefusal(t *testing.T) {
	initializePayloadFetchGateBeforeSynctest()
	for _, socketErr := range []syscall.Errno{syscall.ENETDOWN, syscall.ENETUNREACH} {
		t.Run(socketErr.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setPayloadRateLimitRetryDelay(t, time.Millisecond, time.Millisecond)
				owner, verifier, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
				request := validateRequestFor(t, []byte(`{"messages":[]}`), []byte(`{"choices":[]}`))
				request.EscrowID, request.InferenceID, request.EpochID = "escrow-1", 1, 10
				request.ExecutorAddress, request.Model = executor.Address(), "m"
				var refusals atomic.Int32
				rpc := newUsagePayloadClient(t, func(context.Context, rpcserver.SessionCore, string, *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
					refusals.Add(1)
					return nil, rateLimitedRPC()
				})
				fetch := usageChallengeTestRPCFetch(rpc, challengePayloadRecorder{key: secp256k1.GenPrivKey()})
				var local *usageChallengeLocalRetryAdmission
				var fetchErr error
				validator := newFaultTestValidator(10, true, func(ctx context.Context, request devshardpkg.ValidateRequest, id string, epoch uint64) ([]byte, []byte, error) {
					local = &usageChallengeLocalRetryAdmission{ctx: ctx, failure: connect.NewError(connect.CodeUnavailable, socketErr)}
					cfg := transport.DefaultClientConfig()
					cfg.Admission, cfg.ParticipantKey = local, request.ExecutorAddress
					rpc.HTTPClient = transport.NewHTTPClient(rpc.BaseURL(), request.EscrowID, verifier, cfg)
					prompt, response, err := fetch(ctx, request, id, epoch)
					fetchErr = err
					return prompt, response, err
				}, nil, nil)
				const requestTimeout = 12 * time.Second
				machine, vote := checkFinishedUsage(t, request, validator, owner, verifier, executor,
					types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM, requestTimeout)
				require.EqualValues(t, 1, refusals.Load())
				require.NotNil(t, local)
				require.Equal(t, 2, local.calls)
				require.ErrorIs(t, local.ctx.Err(), context.DeadlineExceeded)
				var interrupted payloadFetchInterruptedError
				require.True(t, errors.As(fetchErr, &interrupted))
				require.ErrorIs(t, interrupted.priorRefusal, ErrPayloadRateLimited)
				require.ErrorIs(t, fetchErr, socketErr)
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, vote.Outcome)
				require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH, vote.Reason)
				require.Zero(t, vote.Fault)
				address, err := machine.VerifyUsageChallengeVote(request.InferenceID, vote)
				require.NoError(t, err)
				require.Equal(t, verifier.Address(), address)
			})
		})
	}
}

type usageChallengeLocalRetryAdmission struct {
	usageChallengePayloadAdmission
	ctx     context.Context
	failure error
	calls   int
}

func (a *usageChallengeLocalRetryAdmission) AllowRequest(string, string) error {
	a.calls++
	if a.calls == 1 {
		return nil
	}
	<-a.ctx.Done()
	return a.failure
}

func signedUsageChallengeTestFetch(t *testing.T, request devshardpkg.ValidateRequest, prompt, body []byte, badSignature bool, failures ...func(context.Context) error) payloadFetchFunc {
	t.Helper()
	key := secp256k1.GenPrivKey()
	recorder := challengePayloadRecorder{
		key: key, query: challengePayloadQuery{pubKey: base64.StdEncoding.EncodeToString(key.PubKey().Bytes())},
	}
	signature, err := calculations.Sign(recorder, calculations.SignatureComponents{
		Payload:         fmt.Sprint(request.InferenceID) + utils.GenerateSHA256HashBytes(prompt) + utils.GenerateSHA256HashBytes(body),
		TransferAddress: request.ExecutorAddress,
	}, calculations.Developer)
	require.NoError(t, err)
	if badSignature {
		signature = "invalid"
	}
	rpc := newUsagePayloadClient(t, func(ctx context.Context, _ rpcserver.SessionCore, _ string, payloadRequest *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
		for _, failure := range failures {
			if err := failure(ctx); err != nil {
				return nil, err
			}
		}
		return &rpcpb.GetPayloadResponse{InferenceId: payloadRequest.GetInferenceId(), PromptPayload: prompt, ResponsePayload: body, ExecutorSignature: signature}, nil
	})
	return usageChallengeTestRPCFetch(rpc, recorder)
}

func usageChallengeTestRPCFetch(rpc *transport.RPCClient, recorder PayloadAuthClient) payloadFetchFunc {
	return func(ctx context.Context, request devshardpkg.ValidateRequest, id string, epoch uint64) ([]byte, []byte, error) {
		return fetchPayloadsFromExecutor(ctx, hostInfoBridge{url: rpc.BaseURL()}, recorder, request, id, epoch, "", nil,
			func(string, string, string) *transport.RPCClient { return rpc })
	}
}

//go:build devshard_test

package inference

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"

	devshardpkg "devshard"
	"devshard/internal/testutil"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

const (
	usageAllowanceTestPrompt = `{"messages":[{"role":"user","content":"say hi"}]}`
	usageAllowanceTestAnswer = `{"choices":[{"index":0,"message":{"content":"hi"},"logprobs":{"content":[%s]}}]}`
	allowanceUnavailable     = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_ALLOWANCE_UNAVAILABLE
)

type usageAllowanceSourceFunc func(context.Context, uint64, string) (types.UsageAllowance, error)

func (read usageAllowanceSourceFunc) GetUsageAllowance(ctx context.Context, epochID uint64, model string) (types.UsageAllowance, error) {
	return read(ctx, epochID, model)
}

// Test flow:
//  1. Check identical claims with default and epoch-specific allowances.
//  2. Repeat with the same model and epoch and check the verdict and single lookup key.
func TestUsageChallengeUsesSnapshotAllowanceForRender(t *testing.T) {
	const valid = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID
	const violation = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION
	answer := fmt.Sprintf(usageAllowanceTestAnswer, usageTestLogprobs(20))
	for _, testCase := range []struct {
		name                string
		model               string
		input, output       uint64
		allowance           types.UsageAllowance
		tableOutcome, chain types.UsageChallengeOutcome
	}{
		{name: "wider input allowance", model: usageCountTestModel, input: 109, output: 4,
			allowance: types.UsageAllowance{ServiceTokens: 8, InputSpread: 97}, tableOutcome: violation, chain: valid},
		{name: "narrower output allowance", model: usageCountTestModel, output: 12,
			allowance: types.UsageAllowance{ServiceTokens: 7}, tableOutcome: valid, chain: violation},
		{name: "model absent from table", model: "org/new-model", output: 12,
			allowance: types.UsageAllowance{ServiceTokens: 7}, tableOutcome: valid, chain: violation},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			request := faultReq(7)
			request.Model, request.InputTokens, request.OutputTokens = testCase.model, testCase.input, testCase.output
			tableValidator, _ := usageCountValidator(t, usageAllowanceTestPrompt, answer, testCase.model, 12, 2)
			table, err := tableValidator.CheckUsageChallenge(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, testCase.tableOutcome, table.Outcome)

			validator, renders := usageCountValidator(t, usageAllowanceTestPrompt, answer, testCase.model, 12, 2)
			var reads []thresholdCacheKey
			validator.SetUsageAllowanceSource(usageAllowanceSourceFunc(func(_ context.Context, epochID uint64, model string) (types.UsageAllowance, error) {
				reads = append(reads, thresholdCacheKey{epochID: epochID, model: model})
				return testCase.allowance, nil
			}))
			result, err := validator.CheckUsageChallenge(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, testCase.chain, result.Outcome)
			if testCase.chain == violation {
				require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED, result.Fault)
			}
			require.NotEmpty(t, renders)

			request.InferenceID++
			for len(renders) > 0 {
				<-renders
			}
			result, err = validator.CheckUsageChallenge(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, testCase.chain, result.Outcome)
			require.Equal(t, []thresholdCacheKey{{epochID: request.EpochID, model: request.Model}}, reads, "two disputes in an epoch must share a successful read")
		})
	}
}

// Test flow:
//  1. Supply conclusive evidence or end the check during payload retrieval.
//  2. Check the resulting fault or context error without querying the model.
func TestUsageChallengeDoesNotReadAllowanceForEarlyVerdicts(t *testing.T) {
	for _, testCase := range []struct {
		name, prompt, response string
		model                  string
		claim                  uint64
		fault                  types.UsageChallengeFault
	}{
		{name: "empty answer", prompt: usageAllowanceTestPrompt, response: `{"choices":[]}`, claim: 1,
			fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM},
		{name: "positions", prompt: usageAllowanceTestPrompt, response: fmt.Sprintf(usageAllowanceTestAnswer, usageTestLogprobs(1)), claim: 5,
			fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED},
		{name: "max tokens", prompt: `{"messages":[],"max_tokens":12}`, response: fmt.Sprintf(usageAllowanceTestAnswer, usageTestLogprobs(13)), claim: 13,
			fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED},
		{name: "broken earlier call", model: "org/new-model", prompt: usageAllowanceTestPrompt, claim: 1,
			response: `{"choices":[{"index":0,"message":{"tool_calls":[{"function":{"name":"first","arguments":"{"}},{"function":{"name":"second","arguments":"{}"}}]},"logprobs":{"content":[{"token":"x"}]}}]}`,
			fault:    types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED},
		{name: "nothing proven", prompt: usageAllowanceTestPrompt, response: fmt.Sprintf(usageAllowanceTestAnswer, usageTestLogprobs(1)), claim: 1},
	} {
		check := func(t *testing.T, end error) {
			window := &usageChallengePayloadWindow{Context: t.Context(), done: make(chan struct{})}
			validator := newFaultTestValidator(10, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				if end != nil {
					window.finish(end)
				}
				return []byte(testCase.prompt), []byte(testCase.response), nil
			}, nil, nil)
			validator.SetUsageAllowanceSource(usageAllowanceSourceFunc(func(context.Context, uint64, string) (types.UsageAllowance, error) {
				t.Error("early verdict must not read the chain")
				return types.UsageAllowance{}, errors.New("unexpected read")
			}))
			request := faultReq(10)
			request.Model, request.OutputTokens = usageCountTestModel, testCase.claim
			if testCase.model != "" {
				request.Model = testCase.model
				_, known := types.UsageAllowanceFor(request.Model)
				require.False(t, known, "model must have no built-in allowance")
			}
			result, err := validator.CheckUsageChallenge(window, request)
			if end == context.Canceled || testCase.fault == types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED {
				require.ErrorIs(t, err, end)
				require.Empty(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, result.Outcome)
			require.Equal(t, testCase.fault, result.Fault)
		}
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.fault != types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED {
				t.Run("live", func(t *testing.T) { check(t, nil) })
			}
			t.Run("deadline", func(t *testing.T) { check(t, context.DeadlineExceeded) })
			if testCase.fault == types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED {
				t.Run("canceled", func(t *testing.T) { check(t, context.Canceled) })
			}
		})
	}
}

// Test flow:
//  1. Fail the first allowance lookup after a signed opening and optionally interrupt the initial payload fetch.
//  2. Check the signed result at recovery or cutoff, payload reuse and caching of successful reads.
func TestVerifyUsageChallengeRetriesAllowanceInTheSameRPC(t *testing.T) {
	for _, name := range []string{"recovers before cutoff", "unavailable at cutoff", "payload fetch fails before the read"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const epochID = 10
				owner, verifier, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
				prompt := []byte(usageAllowanceTestPrompt)
				answer := []byte(fmt.Sprintf(usageAllowanceTestAnswer, usageTestLogprobs(1)))
				request := validateRequestFor(t, prompt, answer)
				request.EscrowID, request.InferenceID, request.EpochID = "escrow-1", 1, epochID
				request.Model, request.ExecutorAddress, request.OutputTokens = "org/new-model", executor.Address(), 1
				var fetches atomic.Int32
				validator := newFaultTestValidator(11, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
					switch attempt := fetches.Add(1); {
					case attempt == 1 && name == "payload fetch fails before the read":
						return nil, nil, errors.New("chain query unavailable")
					}
					return prompt, answer, nil
				}, nil, nil)
				var reads atomic.Int32
				validator.SetUsageAllowanceSource(usageAllowanceSourceFunc(func(_ context.Context, epoch uint64, model string) (types.UsageAllowance, error) {
					if epoch != epochID || model != request.Model {
						t.Errorf("allowance lookup for epoch %d model %q", epoch, model)
					}
					if reads.Add(1) == 1 || name == "unavailable at cutoff" || name == "payload fetch fails before the read" {
						return types.UsageAllowance{}, errors.New("allowance query unavailable")
					}
					return types.UsageAllowance{}, nil
				}))

				machine, vote := checkFinishedUsage(t, request, validator, owner, verifier, executor,
					types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND)
				address, err := machine.VerifyUsageChallengeVote(request.InferenceID, vote)
				require.NoError(t, err)
				require.Equal(t, verifier.Address(), address)
				wantFetches := int32(1)
				if name == "payload fetch fails before the read" {
					wantFetches = 2
				}
				require.Equal(t, wantFetches, fetches.Load(), "a verified body serves every later attempt of the check")
				if name == "recovers before cutoff" {
					require.EqualValues(t, 2, reads.Load())
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, vote.Outcome)
					require.Zero(t, vote.Reason)
					request.InferenceID++
					_, next := checkFinishedUsage(t, request, validator, owner, verifier, executor,
						types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND)
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, next.Outcome)
					require.EqualValues(t, 2, reads.Load(), "successful unknown-model answer must be cached")
					require.EqualValues(t, 2, fetches.Load(), "another check fetches its own body")
				} else {
					require.Greater(t, reads.Load(), int32(1))
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, vote.Outcome)
					require.Equal(t, allowanceUnavailable, vote.Reason, "signed vote must name the last established failure")
				}
			})
		})
	}
}

// Test flow:
//  1. Look up models without allowances across two epochs, then repeat.
//  2. Check each distinct key reached the source once.
func TestUsageChallengeReadsAllowanceOncePerEpochAndModel(t *testing.T) {
	answer := []byte(fmt.Sprintf(usageAllowanceTestAnswer, usageTestLogprobs(1)))
	validator := newFaultTestValidator(42, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return []byte(usageAllowanceTestPrompt), answer, nil
	}, nil, nil)
	reads := map[thresholdCacheKey]int{}
	validator.SetUsageAllowanceSource(usageAllowanceSourceFunc(func(_ context.Context, epoch uint64, model string) (types.UsageAllowance, error) {
		reads[thresholdCacheKey{epochID: epoch, model: model}]++
		return types.UsageAllowance{}, nil
	}))
	first := thresholdCacheKey{epochID: 42, model: "org/new-model"}
	otherEpoch := thresholdCacheKey{epochID: 41, model: "org/new-model"}
	otherModel := thresholdCacheKey{epochID: 42, model: "org/another-model"}
	for _, key := range []thresholdCacheKey{first, otherEpoch, otherModel, first, otherEpoch, otherModel} {
		request := faultReq(key.epochID)
		request.Model, request.OutputTokens = key.model, 1
		result, err := validator.CheckUsageChallenge(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
	}
	require.Equal(t, map[thresholdCacheKey]int{first: 1, otherEpoch: 1, otherModel: 1}, reads)
}

// Test flow:
//  1. Block a lookup and start another check for the same key and checks for different keys.
//  2. Cancel the first caller and let the shared lookup finish.
//  3. Check independent lookups completed and the remaining waiter received a valid verdict.
func TestUsageChallengeSharesConcurrentAllowanceReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const epochID, model = 42, "org/new-model"
		const valid = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID
		answer := []byte(fmt.Sprintf(usageAllowanceTestAnswer, usageTestLogprobs(1)))
		validator := newFaultTestValidator(epochID, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
			return []byte(usageAllowanceTestPrompt), answer, nil
		}, nil, nil)
		var reads atomic.Int32
		release := make(chan struct{})
		validator.SetUsageAllowanceSource(usageAllowanceSourceFunc(func(ctx context.Context, epoch uint64, modelID string) (types.UsageAllowance, error) {
			if epoch != epochID || modelID != model {
				return types.UsageAllowance{}, nil
			}
			reads.Add(1)
			select {
			case <-release:
				return types.UsageAllowance{}, nil
			case <-ctx.Done():
				return types.UsageAllowance{}, ctx.Err()
			}
		}))
		type checked struct {
			result devshardpkg.UsageChallengeResult
			err    error
		}
		check := func(ctx context.Context, request devshardpkg.ValidateRequest, done chan<- checked) {
			result, err := validator.CheckUsageChallenge(ctx, request)
			done <- checked{result, err}
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first, second := make(chan checked, 1), make(chan checked, 1)
		request := faultReq(epochID)
		request.Model, request.OutputTokens, request.InferenceID = model, 1, 1
		go check(ctx, request, first)
		synctest.Wait()
		request.InferenceID++
		go check(t.Context(), request, second)
		synctest.Wait()
		if got := reads.Load(); got != 1 {
			t.Errorf("allowance reads while both checks are waiting = %d, want 1", got)
		}
		if len(second) != 0 {
			t.Error("second check finished before the allowance was returned")
		}

		for _, key := range []thresholdCacheKey{{epochID: epochID + 1, model: model}, {epochID: epochID, model: "org/another-model"}} {
			request.InferenceID++
			request.EpochID, request.Model = key.epochID, key.model
			done := make(chan checked, 1)
			go check(t.Context(), request, done)
			synctest.Wait()
			select {
			case got := <-done:
				if got.err != nil || got.result.Outcome != valid {
					t.Errorf("different epoch/model %d/%s: outcome %s, error %v", key.epochID, key.model, got.result.Outcome, got.err)
				}
			default:
				t.Errorf("different epoch/model %d/%s waited for the blocked allowance read", key.epochID, key.model)
			}
		}

		cancel()
		synctest.Wait()
		select {
		case got := <-first:
			if !errors.Is(got.err, context.Canceled) {
				t.Errorf("canceled check error = %v, want context canceled", got.err)
			}
		default:
			t.Error("canceled check still waiting for allowance")
		}
		close(release)
		got := <-second
		require.NoError(t, got.err, "one caller's cancellation must not abort the shared read")
		require.Equal(t, valid, got.result.Outcome)
		require.EqualValues(t, 1, reads.Load())
	})
}

//go:build devshard_test

package inference

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodemanagerpb "common/nodemanager/gen"

	"devshard"
	"devshard/internal/testutil"
	"devshard/types"
)

// Test flow:
//  1. Sign a v7 finish and opening and have the actual validator encounter a busy node.
//  2. Leave too little time for a second lease or let the retry start and fail at the renderer.
//  3. Verify the signed reason changes only when the retry runs, with one payload fetch in either case.
func TestUsageRenderRetrySignsLastEstablishedFailure(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		retryBudget  time.Duration
		acquisitions int
		want         types.UsageChallengeInconclusiveReason
	}{
		{"before acquisition", usageRenderReleaseTimeout - time.Second, 1, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY},
		{"after acquisition", usageRenderReleaseTimeout + time.Second, 2, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const (
					escrow        = "render-budget"
					identifier    = 1
					replyReserve  = 10 * time.Second
					hostCooldown  = 30 * time.Second
					epoch         = 1
					singleAttempt = 1
				)
				creator, verifier, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
				request := validateRequestFor(t, []byte(usageRenderTurnOnly), []byte(usageRenderTestReply))
				request.EscrowID, request.InferenceID, request.EpochID = escrow, identifier, epoch
				request.ExecutorAddress, request.Model = executor.Address(), usageRenderTestModel
				request.OutputTokens = 1
				var acquisitions int
				client := newUsageNodeClient(&engineMockNM{
					acquireFunc: func(context.Context, *nodemanagerpb.AcquireMLNodeRequest) (*nodemanagerpb.AcquireMLNodeResponse, error) {
						acquisitions++
						if acquisitions == 1 {
							return nil, status.Error(codes.ResourceExhausted, "no free node")
						}
						return &nodemanagerpb.AcquireMLNodeResponse{Endpoint: "http://render.invalid", NodeId: "render", LockId: "render-lease"}, nil
					},
				})
				validator := &Validator{engine: newTestEngine(client, nil, nil), voteFalseOnFetchFailure: true}
				validator.engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(*http.Request) (*http.Response, error) {
					return nil, context.DeadlineExceeded
				})}
				var fetches int
				validator.fetchPayloads = func(context.Context, devshard.ValidateRequest, string, uint64) ([]byte, []byte, error) {
					fetches++
					return []byte(usageRenderTurnOnly), []byte(usageRenderTestReply), nil
				}
				machine, vote := checkFinishedUsage(t, request, validator, creator, verifier, executor,
					types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND, replyReserve+hostCooldown+testCase.retryBudget)
				address, err := machine.VerifyUsageChallengeVote(identifier, vote)
				require.NoError(t, err)
				require.Equal(t, verifier.Address(), address)
				require.Equal(t, singleAttempt, fetches)
				require.Equal(t, testCase.acquisitions, acquisitions)
				require.Equal(t, testCase.want, vote.Reason)
			})
		})
	}
}

package transport

import (
	"context"
	"errors"

	"google.golang.org/protobuf/proto"

	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"
)

// VerifyUsageChallenge requests a signed vote in a single peer RPC.
func (c *RPCClient) VerifyUsageChallenge(ctx context.Context, inferenceID uint64, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	if !c.Uses(EndpointVerifyUsageChallenge) {
		return nil, errors.New("verify usage challenge requires peer RPC")
	}
	timeout := c.config.VerifyTimeout
	if timeout <= 0 || timeout > defaultVerifyTimeout {
		timeout = defaultVerifyTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	inner, err := VerifyUsageChallengeRequestToProto(inferenceID, diffs, failures)
	if err != nil {
		return nil, err
	}
	payload, err := proto.Marshal(inner)
	if err != nil {
		return nil, err
	}
	var vote *types.UsageChallengeVote
	err = c.rpcAttempt(ctx, rpcpbconnect.SessionServiceVerifyUsageChallengeProcedure, func() error {
		env, err := c.signEnvelope(payload)
		if err != nil {
			return err
		}
		req, err := tokenRequest(ctx, c, env)
		if err != nil {
			return err
		}
		resp, err := c.sessionLargeClient().VerifyUsageChallenge(ctx, req)
		if err != nil {
			return err
		}
		vote = resp.Msg.GetVote()
		if vote == nil {
			return errors.New("missing usage challenge vote")
		}
		return nil
	})
	return vote, err
}

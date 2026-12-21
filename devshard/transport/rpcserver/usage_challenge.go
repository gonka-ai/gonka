package rpcserver

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"devshard/host"
	"devshard/storage"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/types"
)

const verifyUsageChallengeRoute = "rpc_verify_usage_challenge"

// VerifyUsageChallenge checks a signed owner request and returns the host's signed CPU answer.
func (h *SessionHandler) VerifyUsageChallenge(ctx context.Context, req *connect.Request[rpcpb.SignedEnvelope]) (*connect.Response[rpcpb.VerifyUsageChallengeResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("nil request"))
	}
	peer, _, payload, err := h.signedPeerPayload(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	if err := transport.CheckUsageChallengePayload(payload); err != nil {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	var inner rpcpb.VerifyUsageChallengeRequest
	if err := unmarshalPayload(payload, &inner); err != nil {
		return nil, err
	}
	diffs, err := transport.UsageChallengeDiffsFromProto(inner.GetDiffs())
	if errors.Is(err, types.ErrDecodeLimit) {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	srv, err := h.bindOwnerStartProof(ctx, verifyUsageChallengeRoute, peer, func() ([]types.Diff, error) { return diffs, nil }, types.StartProtocolVersion(diffs))
	if err != nil {
		if errors.Is(err, storage.ErrSessionVersionConflict) || errors.Is(err, types.ErrProtocolVersionMismatch) {
			return nil, connect.NewError(connect.CodeUnimplemented, errors.Unwrap(err))
		}
		return nil, err
	}
	type usageChallengeCore interface {
		ServeVerifyUsageChallenge(context.Context, uint64, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error)
	}
	core, ok := srv.(usageChallengeCore)
	if !ok {
		return nil, unimplementedCore()
	}
	vote, err := core.ServeVerifyUsageChallenge(ctx, inner.GetInferenceId(), diffs, inner.GetRpcFailures())
	if err != nil {
		return nil, mapUsageChallengeError(err)
	}
	if vote == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("missing usage challenge vote"))
	}
	return connect.NewResponse(&rpcpb.VerifyUsageChallengeResponse{Vote: vote}), nil
}

func mapUsageChallengeError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	case errors.Is(err, host.ErrUsageChallengeUnsupported):
		return connect.NewError(connect.CodeUnimplemented, err)
	case errors.Is(err, host.ErrUsageChallengeCatchUp):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, types.ErrInferenceNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, host.ErrUsageChallengeNotAdmitted):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, host.ErrUsageChallengeInvalidFailures):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, host.ErrAnswerBusy):
		return connect.NewError(connect.CodeResourceExhausted, err)
	default:
		return mapCoreError(err)
	}
}

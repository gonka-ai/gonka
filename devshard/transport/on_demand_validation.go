package transport

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/logging"
	"devshard/observability"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"
)

// ErrRequestValidationUnsupported means the host runs a build without RequestValidation, so another host has to be asked.
var ErrRequestValidationUnsupported = errors.New("host does not support on-demand validation")

// ServeRequestValidation applies the catch-up diffs and answers whether this host validates the inference. Callers allow the escrow owner only.
func (s *Server) ServeRequestValidation(inferenceID uint64, diffs []types.Diff) host.OnDemandAnswer {
	if !s.host.CompletionRequestsEnabled() {
		logging.Debug("ServeRequestValidation: devshard_requests_enabled=false", "subsystem", "server")
		observability.IncOnDemandValidation(host.OnDemandAnswerUnavailable.String())
		return host.OnDemandAnswerUnavailable
	}
	if len(diffs) > 0 {
		s.host.ApplyCatchUpDiffs(diffs)
	}
	return s.host.RequestValidation(inferenceID)
}

// RequestValidation asks the host to validate another host's finished answer. A nil error with OnDemandAnswerTaken means the validation is queued; its result arrives as a MsgValidation or MsgValidationVote in the host's mempool. A call repeated after a lost reply answers OnDemandAnswerAlreadyValidated.
func (c *RPCClient) RequestValidation(ctx context.Context, inferenceID uint64, diffs []types.Diff) (answer host.OnDemandAnswer, err error) {
	req := &rpcpb.RequestValidationRequest{InferenceId: inferenceID}
	for _, d := range diffs {
		diff, err := DiffToProto(d)
		if err != nil {
			return host.OnDemandAnswerUnspecified, fmt.Errorf("encode diff %d: %w", d.Nonce, err)
		}
		req.Diffs = append(req.Diffs, diff)
	}
	payload, err := proto.Marshal(req)
	if err != nil {
		return host.OnDemandAnswerUnspecified, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.config.VerifyTimeout)
	defer cancel()
	err = c.rpcAttempt(ctx, rpcpbconnect.SessionServiceRequestValidationProcedure, func() error {
		env, err := c.signEnvelope(payload)
		if err != nil {
			return err
		}
		creq, err := tokenRequest(ctx, c, env)
		if err != nil {
			return err
		}
		resp, err := c.sessionLargeClient().RequestValidation(ctx, creq)
		if err != nil {
			return err
		}
		answer = host.OnDemandAnswer(resp.Msg.GetAnswer())
		return nil
	})
	if connect.CodeOf(err) == connect.CodeUnimplemented {
		return host.OnDemandAnswerUnspecified, fmt.Errorf("%w: %w", ErrRequestValidationUnsupported, err)
	}
	if err != nil {
		return host.OnDemandAnswerUnspecified, fmt.Errorf("request-validation: %w", err)
	}
	return answer, nil
}

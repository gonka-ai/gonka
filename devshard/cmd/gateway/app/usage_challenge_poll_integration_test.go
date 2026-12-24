package app

import (
	"context"
	"sync/atomic"

	devshardpkg "devshard"
	"devshard/types"
)

var (
	pollRPCViolation = devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH,
	}
)

type pollRPCReply struct {
	result  devshardpkg.UsageChallengeResult
	entered chan struct{}
}

type pollRPCValidator struct {
	reply atomic.Pointer[pollRPCReply]
	calls atomic.Int32
}

func (*pollRPCValidator) CanValidate(string) bool { return false }

func (*pollRPCValidator) Validate(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	panic("unexpected ML replay in CPU poll fixture")
}

func (v *pollRPCValidator) CheckUsageChallenge(ctx context.Context, _ devshardpkg.ValidateRequest) (devshardpkg.UsageChallengeResult, error) {
	v.calls.Add(1)
	reply := v.reply.Load()
	if reply.entered != nil {
		close(reply.entered)
		<-ctx.Done()
		return devshardpkg.UsageChallengeResult{}, ctx.Err()
	}
	return reply.result, nil
}

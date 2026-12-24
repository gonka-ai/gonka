//go:build devshard_test

package transport_test

import (
	"context"
	"slices"
	"testing"

	"devshard"
	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/types"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type inflatedUsageChallengeValidator struct {
	usageChallengeRPCValidator
}

func (v *inflatedUsageChallengeValidator) CheckUsageChallenge(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
	v.cpuCalls.Add(1)
	return devshard.UsageChallengeResult{
		Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:     types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED,
		Deviation: 4,
	}, nil
}

// Test flow:
//  1. Open a finished inference with each supported reason and have the selected verifier report inflation.
//  2. Check the signed deviation and replay the stored vote without rerunning the verifier.
func TestUsageInflationVoteIsIndependentOfOpeningReasonAndReplayed(t *testing.T) {
	const escrowID, version = "escrow-1", "v7"
	const balance, epoch = 1_000_000, 1
	owner := testutil.MustGenerateKey(t)
	signers := make([]*signing.Secp256k1Signer, 4)
	for i := range signers {
		signers[i] = testutil.MustGenerateKey(t)
	}
	group := testutil.MakeGroup(signers)
	config := testutil.DefaultConfig(len(group))
	for _, reason := range []types.UsageChallengeReason{
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED,
	} {
		t.Run(reason.String(), func(t *testing.T) {
			store := storage.NewMemory()
			require.NoError(t, store.CreateSession(storage.CreateSessionParams{
				EscrowID: escrowID, EpochID: epoch, Version: version, CreatorAddr: owner.Address(),
				Config: config, Group: group, InitialBalance: balance,
			}))
			machine, err := state.NewStateMachine(escrowID, config, group, balance, owner.Address(), signing.NewSecp256k1Verifier(), store,
				state.WithVersion(version), state.WithHeaderTimes(headertime.New()),
				state.WithHeartbeatConfig(heightsync.HeartbeatConfig{}))
			require.NoError(t, err)
			_, id := usageChallengeOpenDiffs(t, machine, owner, signers, reason)
			record, ok := machine.Inference(id)
			require.True(t, ok)
			require.NotEmpty(t, record.UsageChallengeQueue)
			slot := slices.IndexFunc(group, func(assignment types.SlotAssignment) bool {
				return assignment.ValidatorAddress == record.UsageChallengeQueue[0]
			})
			require.NotEqual(t, -1, slot)
			validator := new(inflatedUsageChallengeValidator)
			verifier, err := host.NewHost(machine, signers[slot], nil, escrowID, group, nil,
				host.WithStorage(store), host.WithEpochID(epoch), host.WithValidator(validator))
			require.NoError(t, err)
			t.Cleanup(verifier.Close)

			vote, err := verifier.VerifyUsageChallenge(t.Context(), id, nil, nil)
			require.NoError(t, err, "the host must sign and keep a usage inflation vote")
			require.Equal(t, types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, vote.Method)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, vote.Outcome)
			require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED, vote.Fault)
			require.Zero(t, vote.Reason)
			require.EqualValues(t, 4, vote.Deviation)
			replay, err := verifier.VerifyUsageChallenge(t.Context(), id, nil, nil)
			require.NoError(t, err)
			require.True(t, proto.Equal(vote, replay))
			require.EqualValues(t, 1, validator.cpuCalls.Load())
		})
	}
}

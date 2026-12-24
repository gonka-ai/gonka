package state

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Change one challenge field at a time.
//  2. Compare each resulting state root with the original.
func TestUsageChallengeFieldsAffectStateRoot(t *testing.T) {
	record := types.InferenceRecord{Status: types.StatusFinished, ExecutorSlot: 2, Model: "model", ActualCost: 4}
	root := func(t *testing.T, rec *types.InferenceRecord) []byte {
		t.Helper()
		result, err := ComputeStateRoot(1000, nil, map[uint64]*types.InferenceRecord{7: rec}, types.PhaseActive, nil, 5, "v7")
		require.NoError(t, err)
		return result
	}
	withoutChallenge := root(t, &record)
	for _, tt := range []struct {
		name   string
		change func(*types.InferenceRecord)
	}{
		{"marker", func(r *types.InferenceRecord) { r.UsageChallenged = true }},
		{"reason", func(r *types.InferenceRecord) { r.UsageChallengeReason = streamUnbound }},
		{"opening time", func(r *types.InferenceRecord) { r.UsageChallengeOpenedAtMs = 1234 }},
		{"queue", func(r *types.InferenceRecord) { r.UsageChallengeQueue = []string{"a", "b"} }},
		{"signed yield", func(r *types.InferenceRecord) {
			r.UsageChallengeYields = []types.UsageChallengeYield{{
				Address: "a", FloorTimeMs: 2345,
				Reason: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH,
			}}
		}},
		{"RPC yield", func(r *types.InferenceRecord) {
			r.UsageChallengeYields = []types.UsageChallengeYield{{
				Address: "b", FloorTimeMs: 2345,
				RPCCode: types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED,
			}}
		}},
		{"group admission time", func(r *types.InferenceRecord) { r.UsageChallengeGroupAdmittedAtMs = 3456 }},
		{"closure", func(r *types.InferenceRecord) {
			r.UsageChallengeClosure = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changed := record
			tt.change(&changed)
			require.NotEqual(t, withoutChallenge, root(t, &changed))
			entry, err := marshalInferenceEntry(7, &changed)
			require.NoError(t, err)
			id, decoded, err := unmarshalInferenceEntry(entry)
			require.NoError(t, err)
			require.Equal(t, uint64(7), id)
			require.Equal(t, &changed, decoded)
		})
	}
	record.UsageChallengeQueue = []string{"a", "b"}
	forward := root(t, &record)
	record.UsageChallengeQueue = []string{"b", "a"}
	require.NotEqual(t, forward, root(t, &record))
}

// Test flow:
//  1. Build a live record without challenge data.
//  2. Compare its commitment with the legacy encoding.
func TestUsageChallengeLegacyLiveRoot(t *testing.T) {
	rec := &types.InferenceRecord{Status: types.StatusFinished, ExecutorSlot: 2, Model: "model", ActualCost: 4}
	entry, err := marshalInferenceEntry(7, rec)
	require.NoError(t, err)
	require.Equal(t, "08071002180222056d6f64656c60048a011000000000000000000000000000000000", hex.EncodeToString(entry))

	root, err := ComputeStateRoot(1000, nil, map[uint64]*types.InferenceRecord{7: rec}, types.PhaseActive, nil, 5, "v6")
	require.NoError(t, err)
	require.Equal(t, "5aee5b5dd12e22da0df70e32a26544f0d44260035d4b050a236d1fa89e7d949a", hex.EncodeToString(root))
}

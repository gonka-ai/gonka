package state

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

const (
	usageChallengeFloorHeight uint64 = 100
	usageChallengeFloorTimeMs int64  = 1_700_000_000_000
)

var usageChallengeFloorHash = []byte{0xaa}

func usageChallengeTx(id uint64, reason types.UsageChallengeReason) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{
		InferenceId: id,
		Reason:      reason,
	}}}
}

const streamUnbound = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND

// Test flow:
//  1. Have slot zero sample the finished inference for ML validation.
//  2. Apply an opening and check its challenge metadata, verifier queue and unchanged ML obligation.
func TestApplyDiff_UsageChallenge(t *testing.T) {
	const escrowID = "escrow-1"
	const height uint64 = 100
	const floorMs int64 = 1_700_000_000_000
	hash := []byte{0xaa}

	for _, version := range []string{"v6", "v7", "v8"} {
		t.Run(version, func(t *testing.T) {
			d := newProtocolFloorDriver(t, version)
			d.sm.SetHeaderTimes(headertime.New())
			d.raiseWithTime(height, hash, floorMs)
			id := d.next()
			start := startTxWithTime(id, height, hash, floorMs)
			start.GetStartInference().ProtocolVersion = version
			require.NoError(t, d.apply(start))
			require.NoError(t, d.apply(d.confirmWithTime(id, height, hash, floorMs)))
			require.NoError(t, d.apply(finishWithTime(t, d, id, height, hash, floorMs)))

			mySlots := map[uint32]bool{0: true}
			d.sm.SetOwedValidationPredicate(func(id uint64, rec *types.InferenceRecord, rate uint32) bool {
				return OwedValidation(6, id, rec, mySlots, 1, 1, uint32(len(d.hosts)), rate)
			})
			before, record, live := d.sm.SnapshotWithInference(id)
			require.True(t, live)
			require.Equal(t, types.StatusFinished, record.Status)
			require.Equal(t, types.PhaseActive, before.Phase)
			owed := d.sm.OwedValidationIDs()
			require.Equal(t, []uint64{id}, owed)
			nonce := d.next()
			floor, known := d.sm.HeightSyncFloorPointAsOf(nonce)
			require.True(t, known)
			require.Equal(t, floorMs, floor.TimeMs)

			open := usageChallengeTx(id, streamUnbound)
			diff := testutil.SignDiff(t, d.user, escrowID, nonce, []*types.DevshardTx{open})
			if version == "v6" {
				_, err := d.sm.ApplyDiff(diff)
				require.Error(t, err)
				require.Equal(t, nonce, d.next())
				return
			}

			withoutOpening, err := d.sm.ValidateDiff(testutil.SignDiff(t, d.user, escrowID, nonce, nil))
			require.NoError(t, err)
			root, err := d.sm.ApplyDiff(diff)
			require.NoError(t, err)

			after, challenged, live := d.sm.SnapshotWithInference(id)
			require.True(t, live)
			require.Equal(t, types.StatusFinished, challenged.Status)
			require.True(t, challenged.UsageChallenged)
			require.Equal(t, open.GetUsageChallenge().Reason, challenged.UsageChallengeReason)
			require.Equal(t, floorMs, challenged.UsageChallengeOpenedAtMs)
			require.NotEmpty(t, challenged.UsageChallengeQueue)
			require.Equal(t, record.ReservedCost, challenged.ReservedCost)
			require.Equal(t, record.ActualCost, challenged.ActualCost)
			require.Equal(t, record.VotesValid, challenged.VotesValid)
			require.Equal(t, record.VotesInvalid, challenged.VotesInvalid)
			require.Equal(t, record.ValidatedBy, challenged.ValidatedBy)
			require.Equal(t, before.Balance, after.Balance)
			require.Equal(t, before.Fees, after.Fees)
			require.Equal(t, before.HostStats, after.HostStats)
			require.Equal(t, owed, d.sm.OwedValidationIDs())
			require.NotEqual(t, withoutOpening.Root, root)
		})
	}
}

func startUsageChallengeInference(t *testing.T, d *floorDriver, apply func(...*types.DevshardTx)) uint64 {
	t.Helper()
	id := d.next()
	start := startTxWithTime(id, usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	start.GetStartInference().ProtocolVersion = d.sm.ProtocolVersion()
	apply(start)
	apply(d.confirmWithTime(id, usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs))
	return id
}

func usageChallengeFinish(t *testing.T, d *floorDriver, id uint64) *types.DevshardTx {
	t.Helper()
	return finishWithTime(t, d, id, usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
}

// Test flow:
//  1. Submit invalid challenge transactions.
//  2. Verify rejection leaves the prior state unchanged.
func TestUsageChallengeRejectionsAreAtomic(t *testing.T) {
	tests := []struct {
		name        string
		version     string
		singleOwner bool
		started     bool
		setup       func(*testing.T, *floorDriver, uint64)
		reason      types.UsageChallengeReason
		wantErr     error
	}{
		{name: "challenged", setup: applyUsageChallengeMLStatus(types.StatusChallenged), reason: streamUnbound, wantErr: types.ErrInvalidTransition},
		{name: "validated", setup: applyUsageChallengeMLStatus(types.StatusValidated), reason: streamUnbound, wantErr: types.ErrInvalidTransition},
		{name: "invalidated", setup: applyUsageChallengeMLStatus(types.StatusInvalidated), reason: streamUnbound, wantErr: types.ErrInvalidTransition},
		{name: "sealed", setup: func(t *testing.T, d *floorDriver, id uint64) {
			require.NoError(t, d.sm.SealInference(id))
		}, reason: streamUnbound, wantErr: types.ErrInferenceSealed},
		{name: "absent", reason: streamUnbound, wantErr: types.ErrInferenceNotFound},
		{name: "started", started: true, reason: streamUnbound, wantErr: types.ErrInvalidTransition},
		{name: "zero reason", reason: 0, wantErr: types.ErrInvalidTransition},
		{name: "unknown reason", reason: 999, wantErr: types.ErrInvalidTransition},
		{name: "finalizing", setup: func(t *testing.T, d *floorDriver, _ uint64) {
			require.NoError(t, d.apply(txFinalize()))
		}, reason: streamUnbound, wantErr: types.ErrSessionFinalizing},
		{name: "already open", setup: func(t *testing.T, d *floorDriver, id uint64) {
			require.NoError(t, d.apply(usageChallengeTx(id, streamUnbound)))
		}, reason: streamUnbound, wantErr: types.ErrInvalidTransition},
		{name: "ML pass while finished", setup: func(t *testing.T, d *floorDriver, id uint64) {
			require.NoError(t, d.apply(validationTx(t, d.hosts, "escrow-1", id, 0, true)))
			rec, ok := d.sm.Inference(id)
			require.True(t, ok)
			require.Equal(t, types.StatusFinished, rec.Status)
			require.True(t, rec.ValidatedBy.IsSet(0))
		}, reason: streamUnbound, wantErr: types.ErrInvalidTransition},
		{name: "v6", version: "v6", reason: streamUnbound, wantErr: types.ErrProtocolVersionMismatch},
		{name: "non-numeric version", version: "v7-dev", reason: streamUnbound, wantErr: types.ErrProtocolVersionMismatch},
		{name: "only executor address", singleOwner: true, reason: streamUnbound, wantErr: types.ErrNoUsageChallengeVerifier},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			version := tt.version
			if version == "" {
				version = types.DevshardStateRootAndProtocolVersion
			}
			d := newProtocolFloorDriver(t, version)
			if tt.singleOwner {
				for i := range d.hosts {
					d.hosts[i] = d.hosts[0]
				}
			}
			group := testutil.MakeGroup(d.hosts)
			config := d.sm.Config()
			config.VoteThreshold = 1
			store := testutil.MustMemoryStore(t, "escrow-1", d.user.Address(), config, group, 1_000_000)
			sm, err := NewStateMachine("escrow-1", config, group, 1_000_000, d.user.Address(),
				signing.NewSecp256k1Verifier(), store, WithVersion(version))
			require.NoError(t, err)
			d.sm = sm
			d.sm.SetHeaderTimes(headertime.New())
			d.raiseWithTime(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
			id := startUsageChallengeInference(t, d, func(txs ...*types.DevshardTx) {
				require.NoError(t, d.apply(txs...))
			})
			if !tt.started {
				require.NoError(t, d.apply(usageChallengeFinish(t, d, id)))
			}
			if tt.setup != nil {
				tt.setup(t, d, id)
			}
			openID := id
			if tt.name == "absent" {
				openID = id + 100
			}
			open := usageChallengeTx(openID, tt.reason)
			other := txFinalize()
			if d.sm.Phase() == types.PhaseFinalizing {
				other = validationTx(t, d.hosts, "escrow-1", id, 0, true)
			}
			requireRejectedUsageChallenge(t, d, open, other, tt.wantErr)
		})
	}
}

func applyUsageChallengeMLStatus(status types.InferenceStatus) func(*testing.T, *floorDriver, uint64) {
	return func(t *testing.T, d *floorDriver, id uint64) {
		t.Helper()
		require.NoError(t, d.apply(validationTx(t, d.hosts, "escrow-1", id, 0, false)))
		switch status {
		case types.StatusValidated:
			require.NoError(t, d.apply(voteTx(t, d.hosts, "escrow-1", id, 1, true), voteTx(t, d.hosts, "escrow-1", id, 2, true)))
		case types.StatusInvalidated:
			require.NoError(t, d.apply(voteTx(t, d.hosts, "escrow-1", id, 1, false), voteTx(t, d.hosts, "escrow-1", id, 2, false)))
		}
		rec, ok := d.sm.Inference(id)
		require.True(t, ok)
		require.Equal(t, status, rec.Status)
	}
}

func requireRejectedUsageChallenge(t *testing.T, d *floorDriver, open, other *types.DevshardTx, wantErr error) {
	t.Helper()
	before := d.sm.ExportState()
	entries := d.sm.ExportCommittedEntries()
	previousRoot := append([]byte(nil), d.sm.lastDiffRoot...)
	root, err := d.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.ErrorIs(t, d.apply(open), wantErr)
	_, err = d.sm.ApplyLocalPersisted(d.next(), []*types.DevshardTx{open})
	require.ErrorIs(t, err, wantErr)
	nonce := d.next()
	baseline, err := d.sm.PreviewLocalBestEffort(nonce, []*types.DevshardTx{other})
	require.NoError(t, err)
	preview, err := d.sm.PreviewLocalBestEffort(nonce, []*types.DevshardTx{open, other})
	require.NoError(t, err)
	require.Equal(t, []*types.DevshardTx{other}, preview.Applied)
	require.Equal(t, baseline.Root, preview.Root)
	require.Equal(t, before, d.sm.ExportState())
	require.Equal(t, entries, d.sm.ExportCommittedEntries())
	require.Equal(t, previousRoot, d.sm.lastDiffRoot)
	after, err := d.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root, after)
	require.True(t, d.sm.CommitValidated(preview))
	require.Equal(t, nonce, d.sm.LatestNonce())
	got, err := d.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, baseline.Root, got)
}

// Test flow:
//  1. Apply challenge work alongside ML votes.
//  2. Verify the ML vote effects survive.
func TestUsageChallengePreservesMLVoteEffects(t *testing.T) {
	for _, tt := range []struct {
		name string
		pass bool
		want types.InferenceStatus
	}{
		{"pass", true, types.StatusFinished},
		{"fail", false, types.StatusInvalidated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newProtocolFloorDriver(t, "v7")
			d.sm.SetHeaderTimes(headertime.New())
			d.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
			id := startUsageChallengeInference(t, d, d.applyStore)
			d.applyStore(usageChallengeFinish(t, d, id))

			plain := newUsageChallengeReplica(t, d, d.sm.inferenceStore)
			restoreUsageChallengeSnapshot(t, plain, usageChallengeSnapshot(t, d.sm))
			open := usageChallengeTx(id, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM)
			vote := validationTx(t, d.hosts, "escrow-1", id, 0, tt.pass)
			nonce := d.next()
			_, err := plain.ApplyDiff(testutil.SignDiff(t, d.user, "escrow-1", nonce, []*types.DevshardTx{vote}))
			require.NoError(t, err)
			require.NoError(t, d.apply(open, vote))
			if !tt.pass {
				votes := []*types.DevshardTx{
					voteTx(t, d.hosts, "escrow-1", id, 1, false),
					voteTx(t, d.hosts, "escrow-1", id, 2, false),
				}
				_, err := plain.ApplyDiff(testutil.SignDiff(t, d.user, "escrow-1", d.next(), votes))
				require.NoError(t, err)
				require.NoError(t, d.apply(votes...))
			}
			want := plain.ExportState()
			got := d.sm.ExportState()
			rec := got.Inferences[id]
			require.True(t, rec.UsageChallenged)
			require.Equal(t, tt.want, rec.Status)
			rec.UsageChallenged = false
			rec.UsageChallengeReason = 0
			rec.UsageChallengeOpenedAtMs = 0
			rec.UsageChallengeOpenedAtNonce = 0
			rec.UsageChallengeQueue = nil
			require.Equal(t, closedML, rec.UsageChallengeClosure)
			rec.UsageChallengeClosure = 0
			require.Equal(t, want, got)
		})
	}
}

// Test flow:
//  1. Advance the carried time in the applied prefix.
//  2. Verify the challenge uses the committed time.
func TestUsageChallengeUsesCarriedPrefixTime(t *testing.T) {
	t.Run("header map cannot supply missing time", func(t *testing.T) {
		d := newProtocolFloorDriver(t, "v7")
		d.sm.SetHeaderTimes(headertime.New())
		d.raiseWithTime(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
		id := startUsageChallengeInference(t, d, func(txs ...*types.DevshardTx) {
			require.NoError(t, d.apply(txs...))
		})
		require.NoError(t, d.apply(usageChallengeFinish(t, d, id)))

		ref := d.next()
		require.NoError(t, d.apply(divHeartbeatTx(0, nil)))
		height, hash, timeMs := usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+1000
		times := headertime.New()
		require.NoError(t, times.Seed(height, hash, timeMs))
		d.sm.SetHeaderTimes(times)
		floor := heightsync.NewFloorIndex()
		floor.Observe(d.sm.LatestNonce(), []heightsync.FloorClaim{{
			Height: height, Hash: hash,
		}})
		d.sm.heightSyncFloor = floor
		point, known := d.sm.HeightSyncFloorPointAsOf(d.next())
		require.True(t, known)
		require.Equal(t, height, point.Height)
		require.Zero(t, point.TimeMs)
		open := usageChallengeTx(id, streamUnbound)
		fill := divAckTxWithTime(t, d.hosts[2], 2, ref, 2, height, hash, types.SyncState_SYNCED, timeMs)
		require.ErrorIs(t, d.apply(fill, open), types.ErrFloorTimeMissing)
		preview, err := d.sm.PreviewLocalBestEffort(d.next(), []*types.DevshardTx{fill, open})
		require.NoError(t, err)
		require.Equal(t, []*types.DevshardTx{fill}, preview.Applied)
		require.True(t, d.sm.CommitValidated(preview))
		require.NoError(t, d.apply(open))
		rec, ok := d.sm.Inference(id)
		require.True(t, ok)
		require.Equal(t, timeMs, rec.UsageChallengeOpenedAtMs)
	})

	t.Run("higher stamp in the same diff", func(t *testing.T) {
		d := newProtocolFloorDriver(t, "v7")
		d.sm.SetHeaderTimes(headertime.New())
		d.raiseWithTime(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
		id := startUsageChallengeInference(t, d, func(txs ...*types.DevshardTx) {
			require.NoError(t, d.apply(txs...))
		})
		require.NoError(t, d.apply(usageChallengeFinish(t, d, id)))
		ref := d.next()
		require.NoError(t, d.apply(divHeartbeatTx(0, nil)))
		stamp := divAckTxWithTime(t, d.hosts[2], 2, ref, 2, usageChallengeFloorHeight+1, []byte{0xab},
			types.SyncState_SYNCED, usageChallengeFloorTimeMs+1000)
		require.NoError(t, d.apply(stamp, usageChallengeTx(id, streamUnbound)))
		rec, ok := d.sm.Inference(id)
		require.True(t, ok)
		require.Equal(t, usageChallengeFloorTimeMs, rec.UsageChallengeOpenedAtMs)
		point, known := d.sm.HeightSyncFloorPointAsOf(d.next())
		require.True(t, known)
		require.Equal(t, usageChallengeFloorTimeMs+1000, point.TimeMs)
	})
}

// Test flow:
//  1. Assign the first three slots to the executor.
//  2. Check that only the verifiers at indices three and four remain.
func TestUsageChallengeTargetsExcludeAllExecutorSlots(t *testing.T) {
	executor := testutil.MustGenerateKey(t)
	keys := []*signing.Secp256k1Signer{executor, executor, executor, testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm := newSMWithKeys(t, testutil.MustGenerateKey(t), keys, "v7", nil, 0)
	require.Equal(t, []UsageChallengeTarget{
		{Address: keys[3].Address(), Index: 3},
		{Address: keys[4].Address(), Index: 4},
	}, sm.UsageChallengeTargets(1))
}

// Test flow:
//  1. Construct the verifier queue from fixed inputs.
//  2. Compare it with the expected ordering.
func TestUsageChallengeQueueVector(t *testing.T) {
	root, err := hex.DecodeString("8123456789abcdef000000000000000000000000000000000000000000000000")
	require.NoError(t, err)
	group := []types.SlotAssignment{
		{SlotID: 12, ValidatorAddress: "e"},
		{SlotID: 9, ValidatorAddress: "b"},
		{SlotID: 7, ValidatorAddress: "exec"},
		{SlotID: 5, ValidatorAddress: "c"},
		{SlotID: 2, ValidatorAddress: "a"},
		{SlotID: 11, ValidatorAddress: "d"},
		{SlotID: 3, ValidatorAddress: "exec"},
		{SlotID: 6, ValidatorAddress: "b"},
		{SlotID: 1, ValidatorAddress: "b"},
	}
	tests := []struct {
		name  string
		root  []byte
		group []types.SlotAssignment
		want  []string
	}{
		{"weighted slots and one address per verifier", root, group, []string{"e", "b", "c", "a"}},
		{"one slot per verifier", root, group[:7], []string{"d", "b", "c", "a"}},
		{"two eligible addresses", root, []types.SlotAssignment{group[1], group[2], group[4], group[6], group[7], group[8]}, []string{"b", "a"}},
		{"zero root", make([]byte, 32), group, []string{"a", "c", "d", "b"}},
		{"eight-byte root", root[:8], group, []string{"e", "b", "c", "a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := usageChallengeQueue(tt.root, 42, tt.group, 7)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
	for _, short := range [][]byte{nil, root[:7]} {
		queue, err := usageChallengeQueue(short, 42, group, 7)
		require.ErrorIs(t, err, types.ErrSeedTooShort)
		require.Empty(t, queue)
	}
}

// Test flow:
//  1. Advance through challenge admission marks.
//  2. Check the boundaries between verifier turns.
func TestUsageChallengeMarks(t *testing.T) {
	for _, tt := range []struct {
		name     string
		queue    []string
		yields   []types.UsageChallengeYield
		pending  []types.UsageChallengeYield
		admitted int64
		want     map[string]int64
		group    int64
	}{
		{"silence", []string{"a", "b", "c", "d"}, nil, nil, 0,
			map[string]int64{"a": 1000, "b": 181000, "c": 361000, "d": 541000}, 721000},
		{"each yields early", []string{"a", "b", "c", "d"},
			[]types.UsageChallengeYield{{Address: "a", FloorTimeMs: 2000, Reason: verifierFetch}, {Address: "b", FloorTimeMs: 3000, RPCCode: unimplemented}},
			[]types.UsageChallengeYield{{Address: "c", FloorTimeMs: 4000, Reason: verifierFetch}, {Address: "d", FloorTimeMs: 5000, RPCCode: invalidArgument}},
			0, map[string]int64{"a": 1000, "b": 2000, "c": 3000, "d": 4000}, 5000},
		{"late yield", []string{"a", "b"}, []types.UsageChallengeYield{{Address: "a", FloorTimeMs: 200000, Reason: verifierFetch}}, nil,
			0, map[string]int64{"a": 1000, "b": 181000}, 361000},
		{"one verifier", []string{"a"}, nil, nil, 0, map[string]int64{"a": 1000}, 181000},
		{"two verifiers", []string{"a", "b"}, nil, nil, 0, map[string]int64{"a": 1000, "b": 181000}, 361000},
		{"three verifiers", []string{"a", "b", "c"}, nil, nil, 0, map[string]int64{"a": 1000, "b": 181000, "c": 361000}, 541000},
		{"before own mark", []string{"a", "b", "c"}, nil,
			[]types.UsageChallengeYield{{Address: "b", FloorTimeMs: 2000, RPCCode: unimplemented}}, 0,
			map[string]int64{"a": 1000, "b": 181000, "c": 361000}, 541000},
		{"last yields at its mark", []string{"a", "b"}, []types.UsageChallengeYield{{Address: "b", FloorTimeMs: 181000, Reason: verifierFetch}}, nil,
			0, map[string]int64{"a": 1000, "b": 181000}, 181000},
		{"assigned violation", []string{"a", "b"}, nil, nil, 3000,
			map[string]int64{"a": 1000, "b": 181000}, 3000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := &types.InferenceRecord{UsageChallenged: true, UsageChallengeOpenedAtMs: 1000, UsageChallengeQueue: tt.queue,
				UsageChallengeYields: tt.yields, UsageChallengeGroupAdmittedAtMs: tt.admitted}
			marks, group := UsageChallengeMarks(rec, tt.pending)
			require.Equal(t, tt.want, marks)
			require.Equal(t, tt.group, group)
			require.Equal(t, tt.yields, rec.UsageChallengeYields)
		})
	}
}

package storage

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/types"
)

const storageTestVersion = "v1"

func overLimitStoredDiff(t *testing.T) []byte {
	t.Helper()
	tx := &types.DevshardTx{Tx: &types.DevshardTx_ErrorMiss{ErrorMiss: &types.MsgErrorMiss{
		Votes: make([]*types.ErrorMissVote, types.MaxGroupSize+1),
	}}}
	raw, err := proto.Marshal(&types.DiffContent{Txs: []*types.DevshardTx{tx}})
	require.NoError(t, err)
	return raw
}

func TestSQLiteStoredDiffReportsDecodeLimitAsCorruption(t *testing.T) {
	store := newTestSQLite(t)
	require.NoError(t, store.CreateSession(defaultParams()))
	pool, _, err := store.poolFor("escrow-1")
	require.NoError(t, err)
	_, err = pool.writeDB.Exec(
		`INSERT INTO diffs (escrow_id, nonce, txs_proto, created_at) VALUES (?, ?, ?, ?)`,
		"escrow-1", 17, overLimitStoredDiff(t), 1,
	)
	require.NoError(t, err)
	_, err = store.GetDiffs("escrow-1", 17, 17)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.ErrorContains(t, err, "corrupt diff row at nonce 17")
	_, err = store.GetDiffWires("escrow-1", 17, 17)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.ErrorContains(t, err, "corrupt diff row at nonce 17")
}

func TestPostgresStoredDiffReportsDecodeLimitAsCorruption(t *testing.T) {
	store := newTestPostgres(t)
	params := defaultParams()
	require.NoError(t, store.CreateSession(params))
	require.NoError(t, store.AppendDiff(params.EscrowID, makeDiffRecord(1)))
	_, err := store.pool.Exec(context.Background(),
		`UPDATE devshard_diffs SET txs_proto = $1 WHERE epoch_id = $2 AND escrow_id = $3 AND nonce = 1`,
		overLimitStoredDiff(t), params.EpochID, params.EscrowID,
	)
	require.NoError(t, err)
	_, err = store.GetDiffs(params.EscrowID, 1, 1)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.ErrorContains(t, err, "corrupt diff row at nonce 1")
	_, err = store.GetDiffWires(params.EscrowID, 1, 1)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.ErrorContains(t, err, "corrupt diff row at nonce 1")
}

func makeDiffRecord(nonce uint64) types.DiffRecord {
	return types.DiffRecord{
		Diff: types.Diff{
			Nonce:   nonce,
			UserSig: []byte("sig"),
		},
		StateHash:  []byte{byte(nonce)},
		Signatures: map[uint32][]byte{0: {byte(nonce)}},
	}
}

func defaultGroup() []types.SlotAssignment {
	return []types.SlotAssignment{
		{SlotID: 0, ValidatorAddress: "addr0"},
		{SlotID: 1, ValidatorAddress: "addr1"},
	}
}

func defaultParams() CreateSessionParams {
	return CreateSessionParams{
		EscrowID:       "escrow-1",
		EpochID:        7,
		Version:        storageTestVersion,
		CreatorAddr:    "creator",
		Config:         types.SessionConfig{},
		Group:          defaultGroup(),
		InitialBalance: 1000,
	}
}

func paramsForEpoch(escrowID string, epochID uint64) CreateSessionParams {
	p := defaultParams()
	p.EscrowID = escrowID
	p.EpochID = epochID
	return p
}

func runCreateSession_GetSessionMeta(t *testing.T, store Storage) {
	t.Helper()

	err := store.CreateSession(defaultParams())
	require.NoError(t, err)

	meta, err := store.GetSessionMeta("escrow-1")
	require.NoError(t, err)
	require.Equal(t, "escrow-1", meta.EscrowID)
	require.Equal(t, uint64(7), meta.EpochID)
	require.Equal(t, storageTestVersion, meta.Version)
	require.Equal(t, types.DefaultInferenceSealGraceNonces(len(meta.Group)), meta.Config.InferenceSealGraceNonces)
	require.Equal(t, uint32(types.DefaultInferenceSealGraceSeconds), meta.Config.InferenceSealGraceSeconds)
	require.Equal(t, "creator", meta.CreatorAddr)
	require.Equal(t, uint64(1000), meta.InitialBalance)
	require.Len(t, meta.Group, 2)
	require.Equal(t, uint64(0), meta.LatestNonce)
	require.Equal(t, "active", meta.Status)
}

func runCreateSession_Idempotent(t *testing.T, store Storage) {
	t.Helper()

	err := store.CreateSession(defaultParams())
	require.NoError(t, err)

	// Second call with same params must not error.
	err = store.CreateSession(defaultParams())
	require.NoError(t, err)

	// Data from first call must be intact.
	meta, err := store.GetSessionMeta("escrow-1")
	require.NoError(t, err)
	require.Equal(t, "escrow-1", meta.EscrowID)
	require.Equal(t, uint64(7), meta.EpochID)
	require.Equal(t, storageTestVersion, meta.Version)
	require.Equal(t, uint64(1000), meta.InitialBalance)
}

func runCreateSession_ConflictingEpoch(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))
	err := store.CreateSession(paramsForEpoch("escrow-1", 8))
	require.ErrorIs(t, err, ErrSessionEpochConflict)

	meta, metaErr := store.GetSessionMeta("escrow-1")
	require.NoError(t, metaErr)
	require.Equal(t, uint64(7), meta.EpochID)
}

func runCreateSession_ConflictingVersion(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))
	p := defaultParams()
	p.Version = "other-runtime"
	err := store.CreateSession(p)
	require.ErrorIs(t, err, ErrSessionVersionConflict)

	meta, metaErr := store.GetSessionMeta("escrow-1")
	require.NoError(t, metaErr)
	require.Equal(t, storageTestVersion, meta.Version)
}

// runCreateSession_EmptyVersionRejected pins the storage-boundary contract:
// CreateSession must reject an empty Version tag.
func runCreateSession_EmptyVersionRejected(t *testing.T, store Storage) {
	t.Helper()

	p := defaultParams()
	p.Version = ""
	err := store.CreateSession(p)
	require.ErrorIs(t, err, ErrSessionVersionRequired)
}

func runAppendDiff_GetDiffs(t *testing.T, store Storage) {
	t.Helper()

	err := store.CreateSession(defaultParams())
	require.NoError(t, err)

	for i := uint64(1); i <= 5; i++ {
		err = store.AppendDiff("escrow-1", types.DiffRecord{
			Diff: types.Diff{
				Nonce:   i,
				UserSig: []byte("sig"),
			},
			StateHash:  []byte{byte(i)},
			Signatures: map[uint32][]byte{0: {byte(i)}},
		})
		require.NoError(t, err)
	}

	diffs, err := store.GetDiffs("escrow-1", 2, 4)
	require.NoError(t, err)
	require.Len(t, diffs, 3)
	require.Equal(t, uint64(2), diffs[0].Nonce)
	require.Equal(t, uint64(3), diffs[1].Nonce)
	require.Equal(t, uint64(4), diffs[2].Nonce)

	// Verify latest_nonce updated.
	meta, err := store.GetSessionMeta("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(5), meta.LatestNonce)
}

// runGetDiffWires pins the encoded read to the same transactions GetDiffs decodes.
func runGetDiffWires(t *testing.T, store Storage) {
	t.Helper()
	require.NoError(t, store.CreateSession(defaultParams()))
	txs := []*types.DevshardTx{{
		Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
			InferenceId: 1,
			Model:       "llama",
		}},
	}}
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
		Diff:      types.Diff{Nonce: 1, Txs: txs, UserSig: []byte("sig"), PostStateRoot: []byte{9}},
		StateHash: []byte{1},
	}))
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
		Diff:      types.Diff{Nonce: 2, UserSig: []byte("sig2")},
		StateHash: []byte{2},
	}))

	got, err := store.GetDiffs("escrow-1", 1, 2)
	require.NoError(t, err)
	wires, err := store.GetDiffWires("escrow-1", 1, 2)
	require.NoError(t, err)
	require.Len(t, wires, len(got))
	for i := range got {
		decoded, err := unmarshalTxs(wires[i].Txs)
		require.NoError(t, err)
		require.Equal(t, got[i].Nonce, wires[i].Nonce)
		require.Len(t, decoded, len(got[i].Txs))
		for j := range got[i].Txs {
			require.True(t, proto.Equal(got[i].Txs[j], decoded[j]))
		}
		require.Equal(t, got[i].UserSig, wires[i].UserSig)
		require.Equal(t, got[i].PostStateRoot, wires[i].PostStateRoot)
	}
}

// runDiffSizes pins DiffSizes to the stored txs_proto length, ascending
// order, the limit, and a hole resolved by the first returned nonce.
func runDiffSizes(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))
	payloads := map[uint64]int{1: 0, 2: 10, 3: 1000, 5: 7, 6: 70_000}
	want := make(map[uint64]int, len(payloads))
	for _, n := range []uint64{6, 1, 3, 2, 5} {
		var txs []*types.DevshardTx
		if size := payloads[n]; size > 0 {
			txs = txWithPayload(size)
		}
		blob, err := marshalTxs(txs)
		require.NoError(t, err)
		want[n] = len(blob)
		require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
			Diff:      types.Diff{Nonce: n, Txs: txs, UserSig: []byte("sig")},
			StateHash: []byte{byte(n)},
		}))
	}

	sizes, err := store.DiffSizes("escrow-1", 1, 10, DiffPageMaxNonces)
	require.NoError(t, err)
	var nonces []uint64
	for _, s := range sizes {
		nonces = append(nonces, s.Nonce)
		require.Equal(t, want[s.Nonce], s.Bytes, "nonce %d", s.Nonce)
	}
	require.Equal(t, []uint64{1, 2, 3, 5, 6}, nonces)

	sizes, err = store.DiffSizes("escrow-1", 1, 10, 2)
	require.NoError(t, err)
	require.Len(t, sizes, 2)
	require.Equal(t, uint64(2), sizes[1].Nonce)

	sizes, err = store.DiffSizes("escrow-1", 4, 10, 1)
	require.NoError(t, err)
	require.Len(t, sizes, 1)
	require.Equal(t, uint64(5), sizes[0].Nonce, "the first entry names the next stored nonce")

	sizes, err = store.DiffSizes("escrow-1", 7, 6, DiffPageMaxNonces)
	require.NoError(t, err)
	require.Empty(t, sizes)

	var got []uint64
	err = ReadDiffPages(store, "escrow-1", 1, 6, func(page []types.DiffRecord) error {
		for _, rec := range page {
			got = append(got, rec.Nonce)
		}
		return nil
	})
	var gap *DiffGapError
	require.ErrorAs(t, err, &gap)
	require.Equal(t, uint64(4), gap.Expected)
	require.Equal(t, uint64(5), gap.Next)
	require.Equal(t, []uint64{1, 2, 3}, got)
}

func runDiffStateHash(t *testing.T, store Storage) {
	t.Helper()
	require.NoError(t, store.CreateSession(defaultParams()))
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
		Diff:      types.Diff{Nonce: 4, UserSig: []byte("sig")},
		StateHash: []byte{0xab, 0xcd},
	}))
	hash, ok, err := store.DiffStateHash("escrow-1", 4)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte{0xab, 0xcd}, hash)
	_, ok, err = store.DiffStateHash("escrow-1", 5)
	require.NoError(t, err)
	require.False(t, ok)
}

func runGetSignatures(t *testing.T, store Storage) {
	t.Helper()

	err := store.CreateSession(defaultParams())
	require.NoError(t, err)

	err = store.AppendDiff("escrow-1", types.DiffRecord{
		Diff:       types.Diff{Nonce: 1, UserSig: []byte("sig")},
		StateHash:  []byte{0x01},
		Signatures: map[uint32][]byte{},
	})
	require.NoError(t, err)

	err = store.AddSignature("escrow-1", 1, 0, []byte("sig-0"))
	require.NoError(t, err)
	err = store.AddSignature("escrow-1", 1, 2, []byte("sig-2"))
	require.NoError(t, err)

	sigs, err := store.GetSignatures("escrow-1", 1)
	require.NoError(t, err)
	require.Len(t, sigs, 2)
	require.Equal(t, []byte("sig-0"), sigs[0])
	require.Equal(t, []byte("sig-2"), sigs[2])

	// Mutating returned map should not affect storage.
	sigs[99] = []byte("bad")
	sigs2, err := store.GetSignatures("escrow-1", 1)
	require.NoError(t, err)
	require.Len(t, sigs2, 2)
}

func runMarkFinalized_LastFinalized(t *testing.T, store Storage) {
	t.Helper()

	err := store.CreateSession(defaultParams())
	require.NoError(t, err)

	// Initially zero.
	last, err := store.LastFinalized("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(0), last)

	// Mark nonce 3 finalized.
	err = store.MarkFinalized("escrow-1", 3)
	require.NoError(t, err)
	last, err = store.LastFinalized("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(3), last)

	// Mark nonce 5 finalized.
	err = store.MarkFinalized("escrow-1", 5)
	require.NoError(t, err)
	last, err = store.LastFinalized("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(5), last)

	// Idempotent: marking 3 again doesn't regress.
	err = store.MarkFinalized("escrow-1", 3)
	require.NoError(t, err)
	last, err = store.LastFinalized("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(5), last)
}

func runSaveLoadSnapshot(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))

	require.ErrorIs(t, func() error {
		_, _, err := store.LoadSnapshot("escrow-1")
		return err
	}(), ErrSnapshotNotFound)

	require.NoError(t, store.SaveSnapshot("escrow-1", 500, []byte("state-500")))
	nonce, data, err := store.LoadSnapshot("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(500), nonce)
	require.Equal(t, []byte("state-500"), data)

	data[0] = 'X'
	_, data, err = store.LoadSnapshot("escrow-1")
	require.NoError(t, err)
	require.Equal(t, []byte("state-500"), data)

	require.NoError(t, store.SaveSnapshot("escrow-1", 1000, []byte("state-1000")))
	nonce, data, err = store.LoadSnapshot("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(1000), nonce)
	require.Equal(t, []byte("state-1000"), data)

	require.NoError(t, store.SaveSnapshot("escrow-1", 750, []byte("state-750")))
	nonce, data, err = store.LoadSnapshot("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(1000), nonce)
	require.Equal(t, []byte("state-1000"), data, "older async snapshots must not overwrite newer snapshots")
}

func testInferenceRow(id uint64) InferenceRow {
	return InferenceRow{
		InferenceID: id,
		SealedNonce: 42,
	}
}

func runSealedInferenceLifecycle(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))

	row := testInferenceRow(1)
	require.NoError(t, store.InsertSealedInference("escrow-1", row))

	got, ok, err := store.GetSealedInference("escrow-1", 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, row, got)

	// Upsert updates the same inference id (e.g. challenged before seal, then sealed).
	row.SealedStatus = 5
	require.NoError(t, store.InsertSealedInference("escrow-1", row))
	got, ok, err = store.GetSealedInference("escrow-1", 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint32(5), got.SealedStatus)

	ids, err := store.SealedInferenceIDs("escrow-1")
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint64{1: 42}, ids)

	rich := testInferenceRow(2)
	rich.ObsPresent = true
	rich.SealedModel = "llama"
	require.NoError(t, store.InsertSealedInferences("escrow-1", []InferenceRow{rich}))
	ids, err = store.SealedInferenceIDs("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(42), ids[1])
	require.Equal(t, uint64(42), ids[2], "bare and rich rows both appear so gap fill can skip existing rows")

	require.NoError(t, store.DeleteSealedInferences("escrow-1"))
	_, ok, err = store.GetSealedInference("escrow-1", 1)
	require.NoError(t, err)
	require.False(t, ok)
	ids, err = store.SealedInferenceIDs("escrow-1")
	require.NoError(t, err)
	require.Empty(t, ids)
}

// runSealedInferenceBatchInsert pins the set-at-a-time upsert against the
// row-at-a-time form it replaced: every column round-trips, an existing row is
// overwritten, and an id repeated inside one batch keeps the last value.
func runSealedInferenceBatchInsert(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))

	rich := InferenceRow{
		InferenceID:             7,
		SealedNonce:             11,
		ObsPresent:              true,
		SealedStatus:            3,
		SealedExecutorSlot:      2,
		SealedVotesValid:        4,
		SealedVotesInvalid:      1,
		SealedValidatedBy:       []byte{0x0f, 0xf0},
		SealedModel:             "llama",
		SealedPromptHash:        []byte("prompt"),
		SealedResponseHash:      []byte("response"),
		SealedInputLength:       100,
		SealedMaxTokens:         50,
		SealedInputTokens:       10,
		SealedOutputTokens:      20,
		SealedReservedCost:      150,
		SealedActualCost:        30,
		SealedStartedAtHeight:   1000,
		SealedConfirmedAtHeight: 2000,
	}
	bare := InferenceRow{InferenceID: 8, SealedNonce: 12}
	require.NoError(t, store.InsertSealedInference("escrow-1", InferenceRow{InferenceID: 8, SealedNonce: 1}))

	// Inference 9 appears twice in the same batch; the later row must win.
	first := InferenceRow{InferenceID: 9, SealedNonce: 13}
	last := InferenceRow{InferenceID: 9, SealedNonce: 14, ObsPresent: true, SealedModel: "mistral"}

	require.NoError(t, store.InsertSealedInferences("escrow-1", []InferenceRow{rich, bare, first, last}))

	got, ok, err := store.GetSealedInference("escrow-1", 7)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, rich, got, "every sealed column must survive the batch insert")

	got, ok, err = store.GetSealedInference("escrow-1", 8)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(12), got.SealedNonce, "the batch upsert must overwrite an existing row")
	require.False(t, got.ObsPresent)

	got, ok, err = store.GetSealedInference("escrow-1", 9)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(14), got.SealedNonce)
	require.Equal(t, "mistral", got.SealedModel)

	ids, err := store.SealedInferenceIDs("escrow-1")
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint64{7: 11, 8: 12, 9: 14}, ids)

	require.NoError(t, store.InsertSealedInferences("escrow-1", nil))
}

// runSealedInferenceBulkInsert pins the post-wipe load path: it must be
// indistinguishable from the upsert to callers, including when its "no rows
// exist yet" precondition turns out to be false, since Postgres reaches that
// case only through a COPY error and a retry.
func runSealedInferenceBulkInsert(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))
	require.NoError(t, store.BulkInsertSealedInferences("escrow-1", nil))

	rich := testInferenceRow(7)
	rich.ObsPresent = true
	rich.SealedModel = "llama"
	rich.SealedValidatedBy = []byte{0x0f, 0xf0}
	bare := InferenceRow{InferenceID: 8, SealedNonce: 12}
	require.NoError(t, store.BulkInsertSealedInferences("escrow-1", []InferenceRow{rich, bare}))

	got, ok, err := store.GetSealedInference("escrow-1", 7)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, rich, got, "every sealed column must survive the bulk load")

	ids, err := store.SealedInferenceIDs("escrow-1")
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint64{7: rich.SealedNonce, 8: 12}, ids)

	// Precondition violated: the rows are already there. The load must still
	// end with the new values rather than failing the rebuild.
	rich.SealedNonce = 99
	rich.SealedModel = "mistral"
	require.NoError(t, store.BulkInsertSealedInferences("escrow-1", []InferenceRow{rich}))
	got, ok, err = store.GetSealedInference("escrow-1", 7)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, rich, got)
}

// runValidationObsBatchDrain pins the batch drain against the per-id form it
// replaced in the rebuild: same sealed totals, live rows gone, ids with nothing
// live tolerated, and accumulate onto an existing sealed row.
func runValidationObsBatchDrain(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))

	for _, id := range []uint64{1, 2, 3} {
		require.NoError(t, store.RecordValidationsAppliedOnce("escrow-1", []ValidationObsEntry{
			{InferenceID: id, SlotID: 0},
			{InferenceID: id, SlotID: 1},
		}))
	}
	// Inference 2 drains twice, so its sealed row is accumulated onto rather
	// than inserted; ids 4 and 5 have no live rows at all.
	require.NoError(t, store.DrainInferenceValidationObs("escrow-1", 2))
	require.NoError(t, store.RecordValidationsAppliedOnce("escrow-1", []ValidationObsEntry{
		{InferenceID: 2, SlotID: 0},
	}))

	require.NoError(t, store.DrainInferenceValidationObsBatch("escrow-1", []uint64{1, 2, 3, 4, 5}))

	rows, err := store.GetValidationObservability("escrow-1")
	require.NoError(t, err)
	bySlot := make(map[uint32]SlotValidationObs, len(rows))
	for _, r := range rows {
		bySlot[r.SlotID] = r
	}
	require.Equal(t, uint32(4), bySlot[0].CompletedValidations, "slot 0 drained 3 inferences plus the re-recorded one")
	require.Equal(t, uint32(4), bySlot[0].RequiredValidations)
	require.Equal(t, uint32(3), bySlot[1].CompletedValidations)
	require.Equal(t, uint32(3), bySlot[1].RequiredValidations)

	// A second batch drain is a no-op: the live rows are already gone.
	require.NoError(t, store.DrainInferenceValidationObsBatch("escrow-1", []uint64{1, 2, 3}))
	again, err := store.GetValidationObservability("escrow-1")
	require.NoError(t, err)
	require.Equal(t, rows, again)

	require.NoError(t, store.DrainInferenceValidationObsBatch("escrow-1", nil))
}

// runValidationObsRebuildPending pins the durable rebuild mark: absent on a new
// session, set and cleared on the session row, and an error for an unknown
// escrow rather than a silent false.
func runValidationObsRebuildPending(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(defaultParams()))

	pending, err := store.ValidationObsRebuildPending("escrow-1")
	require.NoError(t, err)
	require.False(t, pending, "a new session has no unfinished rebuild")

	require.NoError(t, store.SetValidationObsRebuildPending("escrow-1", true))
	pending, err = store.ValidationObsRebuildPending("escrow-1")
	require.NoError(t, err)
	require.True(t, pending)

	require.NoError(t, store.SetValidationObsRebuildPending("escrow-1", false))
	pending, err = store.ValidationObsRebuildPending("escrow-1")
	require.NoError(t, err)
	require.False(t, pending)

	require.Error(t, store.SetValidationObsRebuildPending("escrow-missing", true))
	_, err = store.ValidationObsRebuildPending("escrow-missing")
	require.Error(t, err)
}

func runAddSignature(t *testing.T, store Storage) {
	t.Helper()

	err := store.CreateSession(defaultParams())
	require.NoError(t, err)

	err = store.AppendDiff("escrow-1", types.DiffRecord{
		Diff: types.Diff{
			Nonce:   1,
			UserSig: []byte("sig"),
		},
		StateHash:  []byte{0x01},
		Signatures: map[uint32][]byte{},
	})
	require.NoError(t, err)

	err = store.AddSignature("escrow-1", 1, 3, []byte("host-sig-3"))
	require.NoError(t, err)

	diffs, err := store.GetDiffs("escrow-1", 1, 1)
	require.NoError(t, err)
	require.Len(t, diffs, 1)
	require.Equal(t, []byte("host-sig-3"), diffs[0].Signatures[3])
}

func runWarmKeyDelta(t *testing.T, store Storage) {
	t.Helper()

	err := store.CreateSession(defaultParams())
	require.NoError(t, err)

	delta := map[uint32]string{0: "warm-addr-0", 1: "warm-addr-1"}
	err = store.AppendDiff("escrow-1", types.DiffRecord{
		Diff: types.Diff{
			Nonce:   1,
			UserSig: []byte("sig"),
		},
		StateHash:    []byte{0x01},
		WarmKeyDelta: delta,
	})
	require.NoError(t, err)

	// Append a diff without warm keys.
	err = store.AppendDiff("escrow-1", types.DiffRecord{
		Diff: types.Diff{
			Nonce:   2,
			UserSig: []byte("sig2"),
		},
		StateHash: []byte{0x02},
	})
	require.NoError(t, err)

	diffs, err := store.GetDiffs("escrow-1", 1, 2)
	require.NoError(t, err)
	require.Len(t, diffs, 2)

	require.Equal(t, delta, diffs[0].WarmKeyDelta)
	require.Nil(t, diffs[1].WarmKeyDelta)
}

func runMarkSettled(t *testing.T, store Storage) {
	t.Helper()

	err := store.CreateSession(defaultParams())
	require.NoError(t, err)

	meta, err := store.GetSessionMeta("escrow-1")
	require.NoError(t, err)
	require.Equal(t, "active", meta.Status)

	err = store.MarkSettled("escrow-1")
	require.NoError(t, err)

	meta, err = store.GetSessionMeta("escrow-1")
	require.NoError(t, err)
	require.Equal(t, "settled", meta.Status)

	// Settlement arrives for escrows this host never bound (chain events and
	// the dapi long-poll are both broadcast-ish). Callers distinguish that from
	// a real write failure with errors.Is, so the sentinel must survive.
	err = store.MarkSettled("escrow-never-bound")
	require.ErrorIs(t, err, ErrSessionNotFound)
}

func runListActiveSessions(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(paramsForEpoch("escrow-1", 7)))
	require.NoError(t, store.CreateSession(paramsForEpoch("escrow-2", 7)))
	require.NoError(t, store.CreateSession(paramsForEpoch("escrow-3", 8)))

	active, err := store.ListActiveSessions()
	require.NoError(t, err)
	require.Len(t, active, 3)

	require.NoError(t, store.MarkSettled("escrow-2"))

	active, err = store.ListActiveSessions()
	require.NoError(t, err)
	require.Len(t, active, 2)

	for _, a := range active {
		require.NotEqual(t, "escrow-2", a.EscrowID)
		// Each ActiveSession must carry its epoch back.
		switch a.EscrowID {
		case "escrow-1":
			require.Equal(t, uint64(7), a.EpochID)
		case "escrow-3":
			require.Equal(t, uint64(8), a.EpochID)
		}
	}
}

// runPruneEpoch_RemovesOnlyTarget verifies the core promise of partitioned
// storage: prune deletes every session in the target epoch and leaves all
// other epochs byte-for-byte intact.
func runPruneEpoch_RemovesOnlyTarget(t *testing.T, store Storage) {
	t.Helper()

	// Two sessions in epoch 7, one in epoch 8, one in epoch 9.
	require.NoError(t, store.CreateSession(paramsForEpoch("e7a", 7)))
	require.NoError(t, store.CreateSession(paramsForEpoch("e7b", 7)))
	require.NoError(t, store.CreateSession(paramsForEpoch("e8", 8)))
	require.NoError(t, store.CreateSession(paramsForEpoch("e9", 9)))

	// Add diffs + signatures so we can verify they survive.
	for _, esc := range []string{"e7a", "e7b", "e8", "e9"} {
		require.NoError(t, store.AppendDiff(esc, types.DiffRecord{
			Diff:       types.Diff{Nonce: 1, UserSig: []byte("sig")},
			StateHash:  []byte{0x01},
			Signatures: map[uint32][]byte{0: {0x01}},
		}))
		require.NoError(t, store.AddSignature(esc, 1, 1, []byte("ext-sig")))
		require.NoError(t, store.MarkFinalized(esc, 1))
	}

	// Drop epoch 7.
	require.NoError(t, store.PruneEpoch(7))

	// Both epoch-7 sessions must be gone from meta and from active list.
	for _, esc := range []string{"e7a", "e7b"} {
		_, err := store.GetSessionMeta(esc)
		require.Error(t, err, "session %s should be gone", esc)
	}

	// Epoch 8 and 9 are intact: meta, diffs, signatures, last_finalized.
	for _, esc := range []string{"e8", "e9"} {
		meta, err := store.GetSessionMeta(esc)
		require.NoError(t, err, "session %s should survive prune", esc)
		require.Equal(t, "active", meta.Status)
		require.Equal(t, uint64(1), meta.LatestNonce)

		diffs, err := store.GetDiffs(esc, 1, 1)
		require.NoError(t, err)
		require.Len(t, diffs, 1)
		require.Len(t, diffs[0].Signatures, 2, "both sigs preserved on %s", esc)

		last, err := store.LastFinalized(esc)
		require.NoError(t, err)
		require.Equal(t, uint64(1), last)
	}

	// Active list should now show two entries: e8 and e9.
	active, err := store.ListActiveSessions()
	require.NoError(t, err)
	require.Len(t, active, 2)
	ids := make([]string, 0, len(active))
	for _, a := range active {
		ids = append(ids, a.EscrowID)
	}
	sort.Strings(ids)
	require.Equal(t, []string{"e8", "e9"}, ids)
}

// runPruneEpoch_Idempotent: pruning the same epoch twice, or pruning an epoch
// with no sessions, must not error.
func runPruneEpoch_Idempotent(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(paramsForEpoch("e7", 7)))

	// Prune unknown epoch — no-op.
	require.NoError(t, store.PruneEpoch(99))

	// Prune real epoch.
	require.NoError(t, store.PruneEpoch(7))

	// Second prune of the same epoch — no-op.
	require.NoError(t, store.PruneEpoch(7))

	active, err := store.ListActiveSessions()
	require.NoError(t, err)
	require.Empty(t, active)
}

// runPruneEpoch_WriteAfter: after pruning an epoch, new sessions in that same
// epoch number must be writable again. Verifies the partition was fully torn
// down (no leftover unique-key collisions or partition state).
func runPruneEpoch_WriteAfter(t *testing.T, store Storage) {
	t.Helper()

	require.NoError(t, store.CreateSession(paramsForEpoch("alpha", 7)))
	require.NoError(t, store.AppendDiff("alpha", makeDiffRecord(1)))

	require.NoError(t, store.PruneEpoch(7))

	// Recreate a session with the SAME escrow id in the SAME epoch number
	// after the prune. Must succeed and behave as a fresh session.
	require.NoError(t, store.CreateSession(paramsForEpoch("alpha", 7)))
	meta, err := store.GetSessionMeta("alpha")
	require.NoError(t, err)
	require.Equal(t, uint64(0), meta.LatestNonce, "latest_nonce must reset after prune")

	require.NoError(t, store.AppendDiff("alpha", makeDiffRecord(1)))
	diffs, err := store.GetDiffs("alpha", 1, 1)
	require.NoError(t, err)
	require.Len(t, diffs, 1)
}

func runOwnFinishes(t *testing.T, store Storage) {
	t.Helper()
	require.NoError(t, store.CreateSession(defaultParams()))
	finishes, ok := AsOwnFinishStore(store, "escrow-1")
	require.True(t, ok)

	got, err := finishes.LoadOwnFinishes("escrow-1", []uint64{1, 2})
	require.NoError(t, err)
	require.Empty(t, got)

	require.NoError(t, finishes.SaveOwnFinish("escrow-1", 1, []byte("first")))
	require.NoError(t, finishes.SaveOwnFinish("escrow-1", 1, []byte("second")))
	require.NoError(t, finishes.SaveOwnFinish("escrow-1", 3, []byte("third")))

	got, err = finishes.LoadOwnFinishes("escrow-1", []uint64{1, 2, 3})
	require.NoError(t, err)
	require.Equal(t, map[uint64][]byte{1: []byte("first"), 3: []byte("third")}, got)

	got, err = finishes.LoadOwnFinishes("escrow-1", []uint64{3})
	require.NoError(t, err)
	require.Equal(t, map[uint64][]byte{3: []byte("third")}, got)

	got, err = finishes.LoadOwnFinishes("escrow-1", nil)
	require.NoError(t, err)
	require.Empty(t, got)

	_, err = finishes.LoadOwnFinishes("missing", []uint64{1})
	require.ErrorIs(t, err, ErrSessionNotFound)
}

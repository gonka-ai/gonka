package host

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/storage"
	"devshard/types"
)

const (
	checkedEscrow    = "42"
	checkedInference = 3
	checkedValue     = "78f4fcd06cab3a8ec7e0c953eefa795c96f3fca50f992caccbde627c97dfd16b"
)

func ownerSignature(firstHalf, secondHalf byte) []byte {
	return append(bytes.Repeat([]byte{firstHalf}, 32), bytes.Repeat([]byte{secondHalf}, 33)...)
}

func keepFinish(t *testing.T, store storage.Storage, escrowID string, inferenceID, finishNonce uint64, signature []byte) {
	t.Helper()
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{testutil.MustGenerateKey(t)})
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: escrowID, Version: testutil.RuntimeTestVersion, CreatorAddr: "owner",
		Config: testutil.DefaultConfig(len(group)), Group: group, InitialBalance: 1,
	}))
	for nonce := uint64(1); nonce <= finishNonce; nonce++ {
		diff := types.Diff{Nonce: nonce, UserSig: ownerSignature(byte(nonce), 1)}
		if nonce == finishNonce {
			diff.UserSig = signature
			diff.Txs = []*types.DevshardTx{finishTx(inferenceID + 1), finishTx(inferenceID)}
		}
		require.NoError(t, store.AppendDiff(escrowID, types.DiffRecord{Diff: diff, StateHash: []byte{byte(nonce)}}))
	}
}

// Test flow:
//  1. Keep the same finish on two hosts, one of which closes its store and opens it again.
//  2. Assert both derive the value a separate implementation of the formula gave.
//  3. Assert another second half of the signature changes nothing, and another first half, escrow or inference gives another value each.
func TestEveryHostDerivesTheSameCheckRandomness(t *testing.T) {
	const finishNonce = 5
	directory := t.TempDir()
	writer, err := storage.NewSQLite(directory)
	require.NoError(t, err)
	keepFinish(t, writer, checkedEscrow, checkedInference, finishNonce, ownerSignature(7, 9))
	require.NoError(t, writer.Close())
	reopened, err := storage.NewSQLite(directory)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	value, err := DeriveCheckRandomness(reopened, checkedEscrow, checkedInference, finishNonce)
	require.NoError(t, err)
	require.Equal(t, checkedValue, hex.EncodeToString(value))

	seen := map[string]string{}
	for name, testCase := range map[string]struct {
		escrowID    string
		inferenceID uint64
		signature   []byte
		isSame      bool
	}{
		"another host":        {checkedEscrow, checkedInference, ownerSignature(7, 9), true},
		"another second half": {checkedEscrow, checkedInference, ownerSignature(7, 200), true},
		"another first half":  {checkedEscrow, checkedInference, ownerSignature(8, 9), false},
		"another escrow":      {"43", checkedInference, ownerSignature(7, 9), false},
		"another inference":   {checkedEscrow, checkedInference + 1, ownerSignature(7, 9), false},
	} {
		store := storage.NewMemory()
		keepFinish(t, store, testCase.escrowID, testCase.inferenceID, finishNonce, testCase.signature)
		value, err := DeriveCheckRandomness(store, testCase.escrowID, testCase.inferenceID, finishNonce)
		require.NoError(t, err, name)
		found := hex.EncodeToString(value)
		require.Equal(t, testCase.isSame, found == checkedValue, name)
		if !testCase.isSame {
			require.NotContains(t, seen, found, name)
			seen[found] = name
		}
	}
}

// Test flow:
//  1. Look for a finish that lies more than a page of diffs behind its start, one past the host's latest nonce, one that is nowhere, and one under a cut signature.
//  2. Assert the first is found and each other one is an error that no later try changes, never a value.
func TestCheckRandomnessNeedsTheFinish(t *testing.T) {
	const farNonce = checkedInference + 2*storage.DiffPageMaxNonces
	for name, testCase := range map[string]struct {
		inferenceID, latestNonce uint64
		signature                []byte
		wantError                string
	}{
		"pages behind the start": {checkedInference, farNonce, ownerSignature(7, 9), ""},
		"not here yet":           {checkedInference, farNonce - 1, ownerSignature(7, 9), "no diff up to nonce"},
		"never finished":         {checkedInference + 2, farNonce, ownerSignature(7, 9), "no diff up to nonce"},
		"no such nonce":          {farNonce + 1, farNonce, ownerSignature(7, 9), "no diff up to nonce"},
		"a cut signature":        {checkedInference, farNonce, ownerSignature(7, 9)[:64], "signature of 64 bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			store := storage.NewMemory()
			keepFinish(t, store, checkedEscrow, checkedInference, farNonce, testCase.signature)

			value, err := DeriveCheckRandomness(store, checkedEscrow, testCase.inferenceID, testCase.latestNonce)

			if testCase.wantError == "" {
				require.NoError(t, err)
				require.Equal(t, checkedValue, hex.EncodeToString(value))
				return
			}
			require.ErrorContains(t, err, testCase.wantError)
			require.ErrorIs(t, err, devshard.ErrValidationNotComparable)
			require.Nil(t, value)
		})
	}
}

type unreadableDiffs struct{ storage.DiffReader }

var errUnreadable = errors.New("the database is down")

func (unreadableDiffs) DiffSizes(string, uint64, uint64, int) ([]storage.DiffSize, error) {
	return nil, errUnreadable
}

// Test flow:
//  1. Look for the finish in a store that cannot be read.
//  2. Assert the error leaves room for a later try.
func TestAnUnreadableStoreIsNoMissingFinish(t *testing.T) {
	_, err := DeriveCheckRandomness(unreadableDiffs{}, checkedEscrow, checkedInference, checkedInference)
	require.ErrorIs(t, err, errUnreadable)
	require.NotErrorIs(t, err, devshard.ErrValidationNotComparable)
}

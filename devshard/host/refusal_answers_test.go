package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/storage"
	"devshard/types"
)

func busyAnswer() error {
	return fmt.Errorf("challenge-receipt: %w", storage.ErrStorageBusy)
}

func decodeLimitAnswer() error {
	return fmt.Errorf("%w: mempool snapshot exceeds the limit", types.ErrDecodeLimit)
}

func matchedPeer(root []byte, steps ...error) *progressPeer {
	peer := &progressPeer{heads: []struct {
		nonce uint64
		root  []byte
		err   error
	}{{nonce: 1, root: root}, {nonce: 1, root: root}}}
	for _, err := range steps {
		peer.steps = append(peer.steps, struct {
			receipt []byte
			mempool []*types.DevshardTx
			err     error
		}{err: err})
	}
	return peer
}

// Test flow:
//  1. Hold a pending nonce whose executor tip matches the journal at nonce 1.
//  2. Answer the payload challenge with storage busy, then with a response over the decode limit.
//  3. Assert storage busy casts no vote and returns the busy answer, so the gateway asks again, while the oversized answer votes yes: a receipt is small, so an executor that follows the protocol never sends one that large.
func TestRefusalProgressVotesOnAnAnsweredChallengeError(t *testing.T) {
	root := bytes.Repeat([]byte{1}, 32)
	for _, tc := range []struct {
		name    string
		answer  error
		accept  bool
		wantErr error
	}{
		{name: "storage busy", answer: busyAnswer(), accept: false, wantErr: storage.ErrStorageBusy},
		{name: "over the decode limit", answer: decodeLimitAnswer(), accept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := matchedPeer(root, tc.answer)

			accept, err := runProgress(t, progressState(3), peer, &progressJournal{diffs: progressDiffs(3, root)}, newEvidenceGroup(t).sm)

			require.Equal(t, tc.accept, accept)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// Test flow:
//  1. Hold a pending nonce whose executor tip matches the journal at nonce 1, and answer the payload challenge without a receipt.
//  2. Answer the tip recheck that follows with storage busy.
//  3. Assert the recheck casts no vote and returns the busy answer: a busy executor has not shown it is stuck.
func TestRefusalRecheckThatFindsTheExecutorBusyCastsNoVote(t *testing.T) {
	root := bytes.Repeat([]byte{1}, 32)
	peer := matchedPeer(root, errAnswered)
	peer.heads[1].err = busyAnswer()

	accept, err := runProgress(t, progressState(3), peer, &progressJournal{diffs: progressDiffs(3, root)}, newEvidenceGroup(t).sm)

	require.False(t, accept)
	require.True(t, errors.Is(err, storage.ErrStorageBusy), "err = %v, want the busy answer", err)
}

// Test flow:
//  1. Hold a pending nonce on the single-call path, with no tip reader.
//  2. Answer the one payload challenge with each kind of error an executor can return.
//  3. Assert every answer without a receipt votes yes, except storage busy, which casts no vote and returns the busy answer.
func TestVerifyRefusedVotesYesOnEveryAnswerButStorageBusy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  error
		accept  bool
		wantErr error
	}{
		{name: "generic answered error", answer: errors.New("executor 500"), accept: true},
		{name: "not found", answer: errors.New("http 404: inference not found"), accept: true},
		{name: "plain header pending", answer: types.ErrHeaderPending, accept: true},
		{name: "over the decode limit", answer: decodeLimitAnswer(), accept: true},
		{name: "storage busy", answer: busyAnswer(), accept: false, wantErr: storage.ErrStorageBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := stateWithPendingFull(1, 1)
			executor := &mockExecutorClient{challengeReceiptErr: tc.answer}

			accept, err := VerifyRefusedTimeout(context.Background(), st, 1, st.Inferences[1], testPayload(), nil, executor, nil, due(newEvidenceGroup(t).sm))

			require.Equal(t, tc.accept, accept)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

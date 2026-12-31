package host

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// scriptedProgressPeer answers each challenge with stepErr, and each tip read with the next of headErrs, where nil is nonce 1 at root.
func scriptedProgressPeer(root []byte, stepErr error, headErrs ...error) *progressPeer {
	peer := &progressPeer{}
	peer.steps = slices.Grow(peer.steps, 1)[:1]
	peer.steps[0].err = stepErr
	peer.heads = slices.Grow(peer.heads, len(headErrs))[:len(headErrs)]
	for i, err := range headErrs {
		peer.heads[i].err = err
		if err == nil {
			peer.heads[i].nonce, peer.heads[i].root = 1, root
		}
	}
	return peer
}

// Test flow:
// 1. The verifier's own peer is released at the first tip read, at the challenge, or at the tip read after an answered challenge.
// 2. A refused timeout returns that error instead of a yes vote.
func TestRefusalReturnsAReleasedPeer(t *testing.T) {
	root := bytes.Repeat([]byte{1}, 32)
	for name, peer := range map[string]*progressPeer{
		"first tip read": scriptedProgressPeer(root, errAnswered, ErrPeerReleased),
		"challenge":      scriptedProgressPeer(root, ErrPeerReleased, nil),
		"retry tip read": scriptedProgressPeer(root, errAnswered, nil, ErrPeerReleased),
	} {
		t.Run(name, func(t *testing.T) {
			accept, err := runProgress(t, progressState(3), peer, &progressJournal{diffs: progressDiffs(3, root)}, newEvidenceGroup(t).sm)
			require.ErrorIs(t, err, ErrPeerReleased)
			require.False(t, accept)
		})
	}
}

// Test flow:
// 1. The verifier's own peer is released when the execution challenge goes out.
// 2. An execution timeout returns that error instead of a yes vote.
func TestExecutionTimeoutReturnsAReleasedPeer(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	m := &scriptMap{now: now, stamp: now.Add(-time.Hour), interval: time.Minute}
	st := stateWithStarted(1, 1)
	st.Inferences[1].ConfirmedAtTimeMs = now.Add(-2 * time.Hour).UnixMilli()
	exec := scriptedProgressPeer(nil, ErrPeerReleased)

	accept, err := VerifyExecutionTimeout(context.Background(), st, 1, st.Inferences[1], nil, exec, nil, m)
	require.ErrorIs(t, err, ErrPeerReleased)
	require.False(t, accept)
}

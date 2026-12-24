package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"

	"connectrpc.com/connect"

	"devshard/cmd/devshardd/video"
	"devshard/host"
	"devshard/logging"
	"devshard/storage"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcserver"
	"devshard/types"
)

// SetVideoSteps lets members of a group check this host's videos. Without it every such call is refused.
func (m *HostManager) SetVideoSteps(runner *video.Runner) {
	m.videoSteps = runner
}

// resumeVideos goes on with the videos an earlier process left unfinished, before the session can answer anybody.
func (m *HostManager) resumeVideos(escrowHost *host.Host) {
	if m.videoSteps == nil {
		return
	}
	prompts, err := m.videoSteps.Prompts(escrowHost.EscrowID())
	if err != nil {
		logging.Warn("some videos were not resumed", "escrow_id", escrowHost.EscrowID(), "error", err)
	}
	for nonce, prompt := range prompts {
		escrowHost.ResumeVideo(context.Background(), nonce, prompt)
	}
}

// ServeOpenVideo opens one step of a finished video of this host. PayloadHandler already checked that the caller is in the group. FailedPrecondition means that this host has not seen the finish in a diff yet, so the caller may try again. OutOfRange means video.ErrTooOld.
func (m *HostManager) ServeOpenVideo(ctx context.Context, core rpcserver.SessionCore, req *rpcpb.OpenVideoRequest, send func(piece []byte) error) error {
	srv, isServer := core.(*transport.Server)
	if !isServer {
		return connect.NewError(connect.CodeUnimplemented, errors.New("method is not implemented"))
	}
	if length := len(req.GetAnswerHash()); length != 0 && length != sha256.Size {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("answer_hash is not a SHA-256"))
	}
	escrowHost, inferenceID := srv.Host(), req.GetInferenceId()
	if err := checkOpenable(escrowHost, inferenceID); err != nil {
		return err
	}
	randomness, err := host.DeriveCheckRandomness(m.store, escrowHost.EscrowID(), inferenceID, escrowHost.LatestNonce())
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("this host has no diff with the finish"))
	}
	if !bytes.Equal(req.GetRandomness(), randomness) {
		return connect.NewError(connect.CodePermissionDenied, errors.New("the random value is not the one of this inference"))
	}

	err = m.videoSteps.OpenStep(ctx, escrowHost.EscrowID(), inferenceID, randomness, req.GetAnswerHash(), send)
	if errors.Is(err, video.ErrTooOld) {
		return connect.NewError(connect.CodeOutOfRange, video.ErrTooOld)
	}
	if errors.Is(err, video.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, video.ErrNotFound)
	}
	if err != nil {
		logging.Warn("a video was not opened to another host", "escrow_id", escrowHost.EscrowID(), "inference_id", inferenceID, "error", err)
		return connect.NewError(connect.CodeUnavailable, errors.New("the video was not opened"))
	}
	return nil
}

func checkOpenable(escrowHost *host.Host, inferenceID uint64) error {
	_, record, isKnown := escrowHost.SnapshotForTimeout(inferenceID)
	if isKnown && !escrowHost.SlotIDs()[record.ExecutorSlot] {
		return connect.NewError(connect.CodeNotFound, errors.New("another host executed the inference"))
	}
	if !isKnown || record.Status == types.StatusPending || record.Status == types.StatusStarted {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("the inference is not finished here"))
	}
	if record.Status != types.StatusFinished && record.Status != types.StatusChallenged {
		return connect.NewError(connect.CodeNotFound, errors.New("the inference is past its checks"))
	}
	return nil
}

// VideoRandomness returns the value that picks the step of a video this host checks. It is the same on every host that has the diff with the finish.
func (m *HostManager) VideoRandomness(escrowID string, inferenceID uint64) ([]byte, error) {
	srv, isLoaded := m.existingServer(escrowID)
	if !isLoaded {
		return nil, storage.ErrSessionNotFound
	}
	return host.DeriveCheckRandomness(m.store, escrowID, inferenceID, srv.Host().LatestNonce())
}

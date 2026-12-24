package videos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/store"
	"devshard/logging"
	"devshard/types"
	"devshard/user"
)

// How long one exchange with a host may take. The host makes the video whether or not the gateway stays connected, so the gateway stays only for the receipt and what comes right after it.
const (
	receiptTimeout = 50 * time.Second
	afterReceipt   = 5 * time.Second
	maxRecordBytes = 2 << 20
)

// sendFunc delivers the video's nonce; isTaken holds once the escrow has the host's valid receipt for it.
type sendFunc func(ctx context.Context, sent sentVideo, answer io.Writer, onReceipt func()) (isTaken bool, err error)

type sentVideo struct {
	video      store.VideoRecord
	prepared   *user.PreparedInference
	params     user.InferenceParams
	session    registry.EscrowSession
	refusalDue time.Time
	sentOnce   func()
	release    func()
}

type ending struct {
	status  store.VideoStatus
	failure store.VideoFailure
	err     error
}

func dispatch(ctx context.Context, sent sentVideo, answer io.Writer, onReceipt func()) (isTaken bool, err error) {
	_, err = registry.SendAndApply(ctx, sent.session, sent.prepared, answer, onReceipt)
	owed, _ := sent.session.UserSession().TimeoutDeadline(sent.video.Nonce, sent.video.CreatedAt)
	return engine.TimeoutKind(owed) == engine.TimeoutKindExecution, err
}

func (s *Service) make(sent sentVideo) {
	defer sent.release()
	state, isTaken, err := s.exchange(sent)
	sent.sentOnce()
	for !isTaken && s.deps.Now().Before(sent.refusalDue) && s.waitForNextPoll() {
		state, isTaken, err = s.exchange(sent)
	}
	if s.lifetime.Err() != nil {
		return
	}
	if !isTaken && s.isRefunded(sent) {
		s.finish(sent.video, ending{store.VideoFailed, store.VideoFailureHostSilent, err}, isTaken)
		return
	}
	if state.isOver() {
		s.finish(sent.video, endingOf(state), isTaken)
		return
	}
	s.follow(sent.video, func(state HostState) (ending, bool) {
		// A settled escrow takes no finish, so there the state the host reports ends the video.
		if sent.session.Phase() != types.PhaseSettlement {
			state, _, _ = s.exchange(sent)
		}
		return endingOf(state), state.isOver()
	})
}

func (s *Service) isRefunded(sent sentVideo) bool {
	s.deps.Voter.Settle(s.lifetime, sent.video.EscrowID, sent.video.Model, sent.params, sent.video.Nonce, false)
	sent.session.ArmQuietSettle()
	record, isKept := sent.session.Inference(sent.video.Nonce)
	return isKept && record.Status == types.StatusTimedOut
}

func (s *Service) followUnprompted(video store.VideoRecord) {
	if _, release, held := s.deps.Escrows.HoldForVote(video.EscrowID); held {
		defer release()
	}
	s.follow(video, func(state HostState) (ending, bool) {
		if state.isOver() {
			return endingOf(state), true
		}
		return ending{status: store.VideoFailed, failure: store.VideoFailureInterrupted}, true
	})
}

func (s *Service) follow(video store.VideoRecord, collect func(HostState) (ending, bool)) {
	var last HostState
	silentAt := s.deps.Now().Add(hostSilence)
	for {
		state, err := s.deps.Hosts.State(s.lifetime, video)
		hasAnswered := err == nil || errors.Is(err, ErrNotOnHost)
		if hasAnswered {
			last = state
		}
		switch {
		case hasAnswered && state.isRunning():
			silentAt = s.deps.Now().Add(hostSilence)
			video = s.progressed(video, state)
		case hasAnswered:
			if end, isOver := collect(state); isOver {
				s.finish(video, end, true)
				return
			}
		}
		if s.lifetime.Err() == nil && s.deps.Now().After(silentAt) {
			s.finish(video, overdue(last, err), true)
			return
		}
		if !s.waitForNextPoll() {
			return
		}
	}
}

func (s *Service) waitForNextPoll() bool {
	select {
	case <-s.lifetime.Done():
		return false
	case <-time.After(pollInterval):
		return true
	}
}

func overdue(last HostState, err error) ending {
	if last.isOver() {
		return endingOf(last)
	}
	return ending{store.VideoFailed, store.VideoFailureHostSilent, err}
}

func endingOf(state HostState) ending {
	return ending{status: state.Status, failure: state.failure()}
}

func (s *Service) exchange(sent sentVideo) (state HostState, isTaken bool, err error) {
	ctx, cancel := context.WithTimeout(s.lifetime, receiptTimeout)
	defer cancel()
	var record recordReader
	isTaken, err = s.send(ctx, sent, &record, func() { time.AfterFunc(afterReceipt, cancel) })
	sent.session.ArmQuietSettle()
	return record.state(), isTaken, withoutHostWords(err)
}

// withoutHostWords leaves only how a host's refusal is classed: its text may quote the prompt, and this error is logged.
func withoutHostWords(err error) error {
	if status, refused := engine.UpstreamStatus(err); refused {
		return fmt.Errorf("the host refused the nonce with status %d", status)
	}
	var callError *connect.Error
	if errors.As(err, &callError) {
		return fmt.Errorf("the call to the host ended as %s", callError.Code())
	}
	return err
}

func (s *Service) progressed(video store.VideoRecord, state HostState) store.VideoRecord {
	if video.Status == state.Status && video.Progress == state.Progress {
		return video
	}
	video.Status, video.Progress = state.Status, state.Progress
	s.mu.Lock()
	s.making[video.ID] = video
	s.mu.Unlock()
	s.save(video)
	return video
}

func (s *Service) finish(video store.VideoRecord, end ending, isTaken bool) {
	video.Status, video.Failure = end.status, end.failure
	attempt := accounting.Attempt{
		Nonce: video.Nonce, RequestID: video.ID, Sent: true, Acknowledged: isTaken,
		Usage: accounting.UsageLoser, Phase: accounting.PhaseNormal, Terminal: accounting.TerminalVideo,
		Media: accounting.MediaTotals{FailedVideos: 1},
	}
	if end.status == store.VideoCompleted {
		video.Progress = maxProgress
		attempt.Usage, attempt.OutputTokens = accounting.UsageWinner, int64(video.Tokens)
		attempt.Media = accounting.MediaTotals{GeneratedVideos: 1, GeneratedVideoSeconds: video.Seconds}
	}
	// Before the save: who reads that the video is over may order the same one at once and must not get this one.
	s.mu.Lock()
	delete(s.making, video.ID)
	s.mu.Unlock()
	s.save(video)
	s.deps.Events.ProbeRecorded(video.EscrowID, attempt)
	s.deps.Events.VideoFinished(Result{
		ID: video.ID, Escrow: video.EscrowID, Participant: video.Participant, Model: video.Model, Nonce: video.Nonce,
		Status: video.Status, Failure: video.Failure, Tokens: video.Tokens, Total: s.deps.Now().Sub(video.CreatedAt), Err: end.err,
	})
}

func (s *Service) save(video store.VideoRecord) {
	if err := s.deps.Records.SaveVideo(context.WithoutCancel(s.lifetime), video); err != nil {
		logging.Error("a video's state was not saved", logkey.Escrow, video.EscrowID, logkey.Nonce, video.Nonce, logkey.Error, err)
	}
}

type recordReader struct{ kept bytes.Buffer }

func (r *recordReader) Write(data []byte) (int, error) {
	r.kept.Write(data[:min(len(data), maxRecordBytes-r.kept.Len())])
	return len(data), nil
}

func (r *recordReader) state() (found HostState) {
	filters.EachSSEDataPayload(r.kept.Bytes(), func(payload []byte) bool {
		var record struct {
			Object string `json:"object"`
			HostState
		}
		isRecord := json.Unmarshal(payload, &record) == nil && record.Object == recordObject
		if isRecord {
			found = record.HostState
		}
		return isRecord
	})
	return found
}

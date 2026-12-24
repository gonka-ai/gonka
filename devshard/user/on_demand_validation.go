package user

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"devshard/host"
	"devshard/logging"
	"devshard/types"
)

type mempoolReader interface {
	GetMempool(ctx context.Context) ([]*types.DevshardTx, error)
}

// ValidationRequester is implemented by host clients that can ask the host to validate another host's finished answer. A host build without the call fails with transport.ErrRequestValidationUnsupported.
type ValidationRequester interface {
	RequestValidation(ctx context.Context, inferenceID uint64, diffs []types.Diff) (host.OnDemandAnswer, error)
}

// RequestValidation brings the host up to date and asks it to validate a live inference.
func (s *Session) RequestValidation(ctx context.Context, hostIdx int, inferenceID uint64) (host.OnDemandAnswer, error) {
	if _, live := s.sm.GetInference(inferenceID); !live {
		return host.OnDemandAnswerNotFinished, nil
	}
	requester, ok := s.clients[hostIdx].(ValidationRequester)
	if !ok {
		return host.OnDemandAnswerUnspecified, fmt.Errorf("%T cannot ask for an on-demand validation", s.clients[hostIdx])
	}
	diffs, err := s.catchUpDiffsForVerifier(ctx, hostIdx)
	if err != nil {
		return host.OnDemandAnswerUnspecified, fmt.Errorf("catch up host %s: %w", s.HostLabel(hostIdx), err)
	}
	return requester.RequestValidation(ctx, inferenceID, diffs)
}

// verdictCallTimeout bounds the catch-up and the mempool read, so one host that never replies cannot use up the pass of the others.
const verdictCallTimeout = 30 * time.Second

// CollectVerdicts gives every host the diffs it has not seen, reads its mempool and sequences the validations and votes for the given inferences. In a quiet escrow nothing else does this, because a host that is up to date gets no request. It spends a nonce only for a verdict that counts. The result names the addresses that answered.
func (s *Session) CollectVerdicts(ctx context.Context, inferenceIDs map[uint64]struct{}) (map[string]bool, error) {
	if phase := s.sm.Phase(); phase != types.PhaseActive {
		return nil, fmt.Errorf("collect verdicts: session phase %d, want active", phase)
	}
	if err := s.catchUpWithin(ctx, verdictCallTimeout); err != nil {
		logging.Warn("on-demand validation: some hosts are behind", "subsystem", "sync", "escrow", s.escrowID, "error", err)
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		answered = make(map[string]bool)
		verdicts = s.countingVerdicts(s.queuedTxs(), inferenceIDs)
	)
	for _, target := range s.uniquePhysicalHosts() {
		reader, ok := s.clients[target.idx].(mempoolReader)
		if !ok {
			continue
		}
		wg.Go(func() {
			readCtx, cancel := context.WithTimeout(ctx, verdictCallTimeout)
			defer cancel()
			txs, err := reader.GetMempool(readCtx)
			if err != nil {
				logging.Debug("on-demand validation: mempool not read", "subsystem", "sync", "escrow", s.escrowID, "host", s.HostLabel(target.idx), "error", err)
				return
			}
			s.mu.Lock()
			s.noteContactLocked(target.idx, s.nowLocked())
			s.mu.Unlock()
			counting := s.countingVerdicts(txs, inferenceIDs)
			mu.Lock()
			defer mu.Unlock()
			answered[target.addr] = true
			maps.Copy(verdicts, counting)
		})
	}
	wg.Wait()
	if len(verdicts) == 0 {
		return answered, nil
	}
	s.queueVerdicts(verdicts)
	return answered, s.DrainUnpinnedPending(ctx)
}

func (s *Session) catchUpWithin(ctx context.Context, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return s.CatchUpAllHosts(ctx)
}

func (s *Session) queuedTxs() []*types.DevshardTx {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.pendingTxs)
}

// countingVerdicts returns, by dedup key, the validations and votes for the given inferences that the state machine would count now. It tries each key once, which bounds the signature checks one host can cause.
func (s *Session) countingVerdicts(txs []*types.DevshardTx, inferenceIDs map[uint64]struct{}) map[string]*types.DevshardTx {
	tried := make(map[string]struct{})
	counting := make(map[string]*types.DevshardTx)
	for _, tx := range txs {
		if tx.GetValidation() == nil && tx.GetValidationVote() == nil {
			continue
		}
		id, _ := hostTxInferenceID(tx)
		key := devshardTxKey(tx)
		if _, wanted := inferenceIDs[id]; !wanted {
			continue
		}
		if _, again := tried[key]; again {
			continue
		}
		tried[key] = struct{}{}
		if s.sm.VerdictCounts(id, tx) {
			counting[key] = tx
		}
	}
	return counting
}

// queueVerdicts puts the verdicts in place of queued copies with the same key, because a copy that does not count would keep the real one out.
func (s *Session) queueVerdicts(verdicts map[string]*types.DevshardTx) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var others []*types.DevshardTx
	for _, tx := range s.pendingTxs {
		key := devshardTxKey(tx)
		if _, replaced := verdicts[key]; replaced {
			delete(s.pendingTxKeys, key)
			continue
		}
		others = append(others, tx)
	}
	s.pendingTxs = others
	for _, tx := range verdicts {
		s.addPendingTx(tx)
	}
}

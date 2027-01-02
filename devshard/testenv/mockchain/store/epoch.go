package store

import inferencetypes "github.com/productscience/inference/x/inference/types"

const defaultTestenvEpochLength = int64(400)

const DefaultTestenvEpochLength = defaultTestenvEpochLength

type EpochAdvancePlan struct {
	FromHeight int64
	ToHeight   int64
	NewEpoch   inferencetypes.Epoch
	NewNextPoc int64
}

func (s *Store) GetNextPocStartBlockHeight() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nextPocStartBlockHeightLocked()
}

func (s *Store) SetNextPocStartBlockHeight(height int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.NextPocStartBlockHeight = height
}

func (s *Store) epochLengthLocked() int64 {
	if ep := s.Params.EpochParams; ep != nil && ep.EpochLength > 0 {
		return ep.EpochLength
	}
	return defaultTestenvEpochLength
}

func (s *Store) nextPocStartBlockHeightLocked() int64 {
	if s.NextPocStartBlockHeight > 0 {
		return s.NextPocStartBlockHeight
	}
	length := s.epochLengthLocked()
	next := s.Epoch.PocStartBlockHeight + length
	if next <= s.BlockHeight {
		next = s.BlockHeight + length
	}
	return next
}

func (s *Store) initNextPocStartLocked() {
	s.NextPocStartBlockHeight = s.nextPocStartBlockHeightLocked()
}

func (s *Store) InitNextPocStart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initNextPocStartLocked()
}

func (s *Store) PlanEpochAdvance() EpochAdvancePlan {
	s.mu.Lock()
	defer s.mu.Unlock()

	from := s.BlockHeight
	to := s.nextPocStartBlockHeightLocked()
	if to <= from {
		to = from + s.epochLengthLocked()
	}

	idx := s.Epoch.Index
	if idx == 0 {
		idx = 1
	}
	idx++

	length := s.epochLengthLocked()
	return EpochAdvancePlan{
		FromHeight: from,
		ToHeight:   to,
		NewEpoch: inferencetypes.Epoch{
			Index:               idx,
			PocStartBlockHeight: to,
		},
		NewNextPoc: to + length,
	}
}

func (s *Store) ApplyEpochAdvance(plan EpochAdvancePlan) inferencetypes.Epoch {
	s.mu.Lock()
	defer s.mu.Unlock()
	if plan.ToHeight > 0 {
		s.BlockHeight = plan.ToHeight
	}
	s.carryEpochGroupsForwardLocked(plan.NewEpoch.Index-1, plan.NewEpoch.Index)
	s.Epoch = plan.NewEpoch
	s.NextPocStartBlockHeight = plan.NewNextPoc
	s.publishParamsAtLocked(plan.ToHeight)
	return s.Epoch
}

func (s *Store) AdvanceEpochWithoutCatchUp() inferencetypes.Epoch {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Epoch.Index == 0 {
		s.Epoch.Index = 1
	}
	s.carryEpochGroupsForwardLocked(s.Epoch.Index, s.Epoch.Index+1)
	s.Epoch.Index++
	s.Epoch.PocStartBlockHeight = s.BlockHeight
	if s.Epoch.PocStartBlockHeight <= 0 {
		s.Epoch.PocStartBlockHeight = 1
	}
	s.NextPocStartBlockHeight = s.Epoch.PocStartBlockHeight + s.epochLengthLocked()
	s.publishParamsAtLocked(s.BlockHeight)
	return s.Epoch
}

func (s *Store) carryEpochGroupsForwardLocked(from, to uint64) {
	for key, group := range s.EpochGroupData {
		next := EpochGroupKey{EpochIndex: to, ModelID: key.ModelID}
		if key.EpochIndex != from || group == nil || s.EpochGroupData[next] != nil {
			continue
		}
		carried := *group
		carried.EpochIndex = to
		if group.ModelSnapshot != nil {
			snapshot := *group.ModelSnapshot
			carried.ModelSnapshot = &snapshot
		}
		s.EpochGroupData[next] = &carried
	}
}

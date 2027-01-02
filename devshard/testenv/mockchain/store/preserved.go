package store

import (
	"sort"

	"github.com/cosmos/gogoproto/proto"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

func clonePreservedSnapshot(snapshot *inferencetypes.PreservedNodesSnapshot) *inferencetypes.PreservedNodesSnapshot {
	if snapshot == nil {
		return nil
	}
	return proto.Clone(snapshot).(*inferencetypes.PreservedNodesSnapshot)
}

func (s *Store) SetPreservedNodesSnapshot(snapshot *inferencetypes.PreservedNodesSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.preservedSnapshot = clonePreservedSnapshot(snapshot)
}

func (s *Store) GetPreservedNodesSnapshot() *inferencetypes.PreservedNodesSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clonePreservedSnapshot(s.preservedSnapshot)
}

func (s *Store) EpochModelIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var models []string
	for key := range s.EpochGroupData {
		if key.EpochIndex == s.Epoch.Index {
			models = append(models, key.ModelID)
		}
	}
	sort.Strings(models)
	return models
}

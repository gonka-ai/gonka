package store

import (
	"maps"
	"slices"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// SetOpenPoCChallenge installs a record for the target, including decided records.
func (s *Store) SetOpenPoCChallenge(target string, generating bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openPoCChallenges == nil {
		s.openPoCChallenges = make(map[string]bool)
	}
	s.openPoCChallenges[target] = generating
}

func (s *Store) GetOpenPoCChallenges() []*inferencetypes.OpenPoCChallenge {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var challenges []*inferencetypes.OpenPoCChallenge
	for _, target := range slices.Sorted(maps.Keys(s.openPoCChallenges)) {
		challenges = append(challenges, &inferencetypes.OpenPoCChallenge{
			Challenge:  &inferencetypes.PoCChallenge{Target: target, EpochIndex: s.Epoch.Index},
			Generating: s.openPoCChallenges[target],
		})
	}
	return challenges
}

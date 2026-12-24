package store

import (
	"maps"
	"slices"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// SetOpenPoCChallenge records generation status and reports whether the target is a configured participant.
func (s *Store) SetOpenPoCChallenge(target string, generating bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Participants[target] == nil {
		return false
	}
	if s.openPoCChallenges == nil {
		s.openPoCChallenges = make(map[string]bool)
	}
	s.openPoCChallenges[target] = generating
	return true
}

// GetOpenPoCChallenges returns current epoch records sorted by target.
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

package store

import (
	"sort"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

func (s *Store) SetHeightsyncTimeoutClock(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Params.DevshardEscrowParams == nil {
		s.Params.DevshardEscrowParams = &inferencetypes.DevshardEscrowParams{}
	}
	s.Params.DevshardEscrowParams.HeightsyncTimeoutClock = on
	for _, escrow := range s.Escrows {
		if escrow != nil {
			escrow.HeightsyncTimeoutClock = on
		}
	}
}

func (s *Store) PatchDevshardEscrowParams(patch func(*inferencetypes.DevshardEscrowParams)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Params.DevshardEscrowParams == nil {
		s.Params.DevshardEscrowParams = &inferencetypes.DevshardEscrowParams{}
	}
	patch(s.Params.DevshardEscrowParams)
	s.publishParamsAtLocked(s.BlockHeight)
}

func (s *Store) SetGrantees(granter, messageTypeURL string, grantees []inferencetypes.Grantee) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := GranteeKey{GranterAddress: granter, MessageTypeURL: messageTypeURL}
	if len(grantees) == 0 {
		delete(s.Grantees, key)
	} else {
		s.Grantees[key] = append([]inferencetypes.Grantee(nil), grantees...)
	}
	s.syncWarmKeyLogLocked(granter)
}

func (s *Store) syncWarmKeyLogLocked(granter string) {
	live := make(map[string]bool)
	for key, grantees := range s.Grantees {
		if key.GranterAddress != granter {
			continue
		}
		for _, g := range grantees {
			live[g.Address] = true
		}
	}
	if s.WarmKeyLog == nil {
		s.WarmKeyLog = make(map[string][]*inferencetypes.WarmKeyLogEntry)
	}
	logged := make(map[string]bool)
	for _, e := range s.WarmKeyLog[granter] {
		if e.RevokedAtHeight != 0 {
			continue
		}
		if live[e.Grantee] {
			logged[e.Grantee] = true
			continue
		}
		e.RevokedAtHeight = s.BlockHeight
		e.End = inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED
	}
	var fresh []string
	for addr := range live {
		if !logged[addr] {
			fresh = append(fresh, addr)
		}
	}
	sort.Strings(fresh)
	for _, addr := range fresh {
		s.WarmKeyLog[granter] = append(s.WarmKeyLog[granter], &inferencetypes.WarmKeyLogEntry{
			Granter:         granter,
			Id:              uint64(len(s.WarmKeyLog[granter]) + 1),
			Grantee:         addr,
			GrantedAtHeight: s.BlockHeight,
		})
	}
}

func (s *Store) SetEpoch(epoch inferencetypes.Epoch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := s.Epoch.Index != epoch.Index || s.Epoch.PocStartBlockHeight != epoch.PocStartBlockHeight
	s.Epoch = epoch
	if changed {
		s.publishParamsAtLocked(s.BlockHeight)
	}
}

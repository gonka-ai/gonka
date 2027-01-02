package store

import (
	"sort"
	"sync"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

type GranteeKey struct {
	GranterAddress string
	MessageTypeURL string
}

type EpochGroupKey struct {
	EpochIndex uint64
	ModelID    string
}

// See devshard/docs/testenv.md#admin-routes-and-store.
type Store struct {
	mu sync.RWMutex

	ChainID                 string
	BlockHeight             int64
	ParamsBlockHeight       int64
	NextPocStartBlockHeight int64
	Params                  inferencetypes.Params
	Epoch                   inferencetypes.Epoch

	Participants   map[string]*inferencetypes.Participant
	Escrows        map[uint64]*inferencetypes.DevshardEscrow
	Grantees       map[GranteeKey][]inferencetypes.Grantee
	WarmKeyLog     map[string][]*inferencetypes.WarmKeyLogEntry
	EpochGroupData map[EpochGroupKey]*inferencetypes.EpochGroupData
	Pubkeys        map[string]string

	Accounts     map[string]*Account
	nextEscrowID uint64

	escrowQueryFault      bool
	escrowQueryAbsent     bool
	participantQueryFault bool
	participantModes      map[string]ParticipantMode
}

type Account struct {
	AccountNumber uint64
	Sequence      uint64
}

func New() *Store {
	return &Store{
		Participants:   make(map[string]*inferencetypes.Participant),
		Escrows:        make(map[uint64]*inferencetypes.DevshardEscrow),
		Grantees:       make(map[GranteeKey][]inferencetypes.Grantee),
		EpochGroupData: make(map[EpochGroupKey]*inferencetypes.EpochGroupData),
		Pubkeys:        make(map[string]string),
		Accounts:       make(map[string]*Account),
		nextEscrowID:   1,
	}
}

func (s *Store) InitAfterLoad() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reinitEscrowCounterLocked()
}

func (s *Store) Replace(other *Store) {
	if other == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ChainID = other.ChainID
	s.BlockHeight = other.BlockHeight
	s.ParamsBlockHeight = other.ParamsBlockHeight
	s.NextPocStartBlockHeight = other.NextPocStartBlockHeight
	s.Params = other.Params
	s.Epoch = other.Epoch
	s.Participants = cloneParticipantMap(other.Participants)
	s.Escrows = cloneEscrowMap(other.Escrows)
	s.Grantees = cloneGranteeMap(other.Grantees)
	s.EpochGroupData = cloneEpochGroupMap(other.EpochGroupData)
	if other.Pubkeys != nil {
		s.Pubkeys = cloneStringMap(other.Pubkeys)
	} else {
		s.Pubkeys = make(map[string]string)
	}
	if other.Accounts != nil {
		s.Accounts = cloneAccountMap(other.Accounts)
	} else {
		s.Accounts = make(map[string]*Account)
	}
	s.reinitEscrowCounterLocked()
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneParticipantMap(in map[string]*inferencetypes.Participant) map[string]*inferencetypes.Participant {
	out := make(map[string]*inferencetypes.Participant, len(in))
	for k, v := range in {
		if v == nil {
			continue
		}
		c := *v
		out[k] = &c
	}
	return out
}

func cloneEscrowMap(in map[uint64]*inferencetypes.DevshardEscrow) map[uint64]*inferencetypes.DevshardEscrow {
	out := make(map[uint64]*inferencetypes.DevshardEscrow, len(in))
	for k, v := range in {
		if v == nil {
			continue
		}
		c := *v
		if v.Slots != nil {
			c.Slots = append([]string(nil), v.Slots...)
		}
		out[k] = &c
	}
	return out
}

func cloneGranteeMap(in map[GranteeKey][]inferencetypes.Grantee) map[GranteeKey][]inferencetypes.Grantee {
	out := make(map[GranteeKey][]inferencetypes.Grantee, len(in))
	for k, v := range in {
		out[k] = append([]inferencetypes.Grantee(nil), v...)
	}
	return out
}

func cloneEpochGroupMap(in map[EpochGroupKey]*inferencetypes.EpochGroupData) map[EpochGroupKey]*inferencetypes.EpochGroupData {
	out := make(map[EpochGroupKey]*inferencetypes.EpochGroupData, len(in))
	for k, v := range in {
		if v == nil {
			continue
		}
		c := *v
		if v.ModelSnapshot != nil {
			ms := *v.ModelSnapshot
			c.ModelSnapshot = &ms
		}
		out[k] = &c
	}
	return out
}

func (s *Store) GetChainID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ChainID
}

func (s *Store) GetBlockHeight() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.BlockHeight
}

func (s *Store) GetParams() inferencetypes.Params {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Params
}

func (s *Store) GetEpoch() inferencetypes.Epoch {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Epoch
}

func (s *Store) GetPubkey(address string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Pubkeys == nil {
		return ""
	}
	return s.Pubkeys[address]
}

func (s *Store) GetParticipant(address string) *inferencetypes.Participant {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.Participants[address]
	if !ok || p == nil {
		return nil
	}
	c := *p
	return &c
}

func (s *Store) ListParticipants() []inferencetypes.Participant {
	s.mu.RLock()
	defer s.mu.RUnlock()
	listed := make([]inferencetypes.Participant, 0, len(s.Participants))
	for _, participant := range s.Participants {
		if participant != nil {
			listed = append(listed, *participant)
		}
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].Address < listed[j].Address })
	return listed
}

func (s *Store) GetEscrow(id uint64) *inferencetypes.DevshardEscrow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.Escrows[id]
	if !ok || e == nil {
		return nil
	}
	c := *e
	if e.Slots != nil {
		c.Slots = append([]string(nil), e.Slots...)
	}
	return &c
}

func (s *Store) SyncWarmKeyLog() {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool)
	for key := range s.Grantees {
		if !seen[key.GranterAddress] {
			seen[key.GranterAddress] = true
			s.syncWarmKeyLogLocked(key.GranterAddress)
		}
	}
}

func (s *Store) GetWarmKeyLog(granter string) []*inferencetypes.WarmKeyLogEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*inferencetypes.WarmKeyLogEntry, 0, len(s.WarmKeyLog[granter]))
	for _, e := range s.WarmKeyLog[granter] {
		cp := *e
		out = append(out, &cp)
	}
	return out
}

func (s *Store) GetWarmKeyEntry(granter string, id uint64) *inferencetypes.WarmKeyLogEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.WarmKeyLog[granter] {
		if e.Id == id {
			cp := *e
			return &cp
		}
	}
	return nil
}

func (s *Store) GetGrantees(granter, messageTypeURL string) []inferencetypes.Grantee {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := GranteeKey{GranterAddress: granter, MessageTypeURL: messageTypeURL}
	return append([]inferencetypes.Grantee(nil), s.Grantees[key]...)
}

func (s *Store) GetEpochGroupData(epochIndex uint64, modelID string) *inferencetypes.EpochGroupData {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := EpochGroupKey{EpochIndex: epochIndex, ModelID: modelID}
	egd, ok := s.EpochGroupData[key]
	if !ok || egd == nil {
		return nil
	}
	c := *egd
	if egd.ModelSnapshot != nil {
		ms := *egd.ModelSnapshot
		c.ModelSnapshot = &ms
	}
	return &c
}

func (s *Store) PutEscrow(e *inferencetypes.DevshardEscrow) {
	if e == nil || e.Id == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := *e
	if e.Slots != nil {
		c.Slots = append([]string(nil), e.Slots...)
	}
	s.Escrows[e.Id] = &c
}

func (s *Store) SetEscrowQueryFault(faulted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.escrowQueryFault = faulted
}

func (s *Store) SetEscrowQueryAbsent(absent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.escrowQueryAbsent = absent
}

func (s *Store) EscrowQueryAbsent() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.escrowQueryAbsent
}

func (s *Store) EscrowQueryFaulted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.escrowQueryFault
}

func (s *Store) ParticipantQueryFaulted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.participantQueryFault
}

func (s *Store) SetParticipantQueryFault(faulted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.participantQueryFault = faulted
}

type ParticipantMode string

const (
	ParticipantModeOK          ParticipantMode = "ok"
	ParticipantModeUnavailable ParticipantMode = "unavailable"
	ParticipantModeAbsent      ParticipantMode = "absent"
)

func (s *Store) SetParticipantMode(address string, mode ParticipantMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mode == ParticipantModeOK {
		delete(s.participantModes, address)
		return
	}
	if s.participantModes == nil {
		s.participantModes = make(map[string]ParticipantMode)
	}
	s.participantModes[address] = mode
}

func (s *Store) GetParticipantMode(address string) ParticipantMode {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if mode, ok := s.participantModes[address]; ok {
		return mode
	}
	return ParticipantModeOK
}

func (s *Store) AdvanceBlock() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.BlockHeight == 0 {
		s.BlockHeight = 1
	} else {
		s.BlockHeight++
	}
	return s.BlockHeight
}

func (s *Store) SetBlockHeight(height int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.BlockHeight = height
}

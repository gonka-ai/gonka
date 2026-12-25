package store

import (
	"context"
	mockoracle "devshard/chainoracle/blocks/observer"
	"sort"
	"sync"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// GranteeKey identifies warm-key grant lookups.
type GranteeKey struct {
	GranterAddress string
	MessageTypeURL string
}

// EpochGroupKey identifies epoch group data by epoch + model.
type EpochGroupKey struct {
	EpochIndex uint64
	ModelID    string
}

// Store is the shared in-memory chain state for mock-chain (3a/3b/3c).
type Store struct {
	mu sync.RWMutex

	MainnetProofs bool
	mainnet       *mockoracle.Mock
	ChainID       string
	BlockHeight   int64
	// ParamsBlockHeight is the chain height at which DevshardEscrowParams were last
	// published (mock-chain analogue of dapi params_block_height).
	ParamsBlockHeight int64
	// NextPocStartBlockHeight is the upcoming epoch PoC anchor (EpochContext.NextPoCStart).
	NextPocStartBlockHeight int64
	Params                  inferencetypes.Params
	Epoch                   inferencetypes.Epoch

	Participants map[string]*inferencetypes.Participant
	Escrows      map[uint64]*inferencetypes.DevshardEscrow
	Grantees     map[GranteeKey][]inferencetypes.Grantee
	// WarmKeyLog mirrors the chain's append-only warm-key log per granter:
	// SetGrantees appends an entry for every new grantee of the warm-key
	// marker and ends the entries of grantees it drops.
	WarmKeyLog     map[string][]*inferencetypes.WarmKeyLogEntry
	EpochGroupData map[EpochGroupKey]*inferencetypes.EpochGroupData
	// Pubkeys maps bech32 address → base64-encoded compressed secp256k1 pubkey
	// for AccountByAddress (payload auth during validation).
	Pubkeys map[string]string

	Accounts     map[string]*Account
	nextEscrowID uint64

	// escrowQueryFault, when true, makes DevshardEscrow gRPC queries fail. It
	// lets citest simulate an unavailable request-time escrow fetch path so the
	// devshardd escrow long-poll warm cache is exercised.
	escrowQueryFault      bool
	escrowQueryAbsent     bool
	participantQueryFault bool
	// participantModes overrides the Participant query per address; a missing
	// entry means ParticipantModeOK.
	participantModes map[string]ParticipantMode
}

// Account holds Cosmos auth sequence state for LCD tx signing (Phase 3c).
type Account struct {
	AccountNumber uint64
	Sequence      uint64
}

// New returns an empty store.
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

// InitAfterLoad recomputes counters after YAML seed or Replace.
func (s *Store) InitAfterLoad() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reinitEscrowCounterLocked()
}

// Replace installs a full snapshot (used by seed loader).
func (s *Store) Replace(other *Store) {
	if other == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.MainnetProofs = other.MainnetProofs
	s.mainnet = other.mainnet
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
		c.MainnetAnchorHash = append([]byte(nil), v.MainnetAnchorHash...)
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

// ChainID returns the configured chain id.
func (s *Store) GetChainID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ChainID
}

// BlockHeight returns the latest block height.
func (s *Store) GetBlockHeight() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.BlockHeight
}

// Params returns module params.
func (s *Store) GetParams() inferencetypes.Params {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Params
}

// Epoch returns the current epoch.
func (s *Store) GetEpoch() inferencetypes.Epoch {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Epoch
}

// GetPubkey returns the base64 compressed secp256k1 pubkey for address, or "".
func (s *Store) GetPubkey(address string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Pubkeys == nil {
		return ""
	}
	return s.Pubkeys[address]
}

// Participant returns a participant by address or nil.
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

// ListParticipants returns every participant, sorted by address for a stable render order.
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

// Escrow returns an escrow by id or nil.
func (s *Store) GetEscrow(id uint64) *inferencetypes.DevshardEscrow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.Escrows[id]
	if !ok || e == nil {
		return nil
	}
	c := *e
	c.MainnetAnchorHash = append([]byte(nil), e.MainnetAnchorHash...)
	if e.Slots != nil {
		c.Slots = append([]string(nil), e.Slots...)
	}
	return &c
}

// SyncWarmKeyLog brings the warm-key log in step with the Grantees map for
// every granter, for seeds that write Grantees directly.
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

// GetWarmKeyLog returns every warm-key log entry of granter in id order.
func (s *Store) GetWarmKeyLog(granter string) []*inferencetypes.WarmKeyLogEntry {
	entries, _ := s.GetWarmKeyLogWithHeight(granter)
	return entries
}

// GetWarmKeyLogWithHeight reads the log and its coverage height under one lock.
func (s *Store) GetWarmKeyLogWithHeight(granter string) ([]*inferencetypes.WarmKeyLogEntry, int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*inferencetypes.WarmKeyLogEntry, 0, len(s.WarmKeyLog[granter]))
	for _, e := range s.WarmKeyLog[granter] {
		cp := *e
		out = append(out, &cp)
	}
	return out, s.BlockHeight
}

// GetWarmKeyEntry returns warm-key log entry id of granter, or nil.
func (s *Store) GetWarmKeyEntry(granter string, id uint64) *inferencetypes.WarmKeyLogEntry {
	entry, _ := s.GetWarmKeyEntryWithHeight(granter, id)
	return entry
}

// GetWarmKeyEntryWithHeight snapshots one grant and the query height together.
func (s *Store) GetWarmKeyEntryWithHeight(granter string, id uint64) (*inferencetypes.WarmKeyLogEntry, int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.WarmKeyLog[granter] {
		if e.Id == id {
			cp := *e
			return &cp, s.BlockHeight
		}
	}
	return nil, s.BlockHeight
}

// Grantees returns grantees for a granter + message type.
func (s *Store) GetGrantees(granter, messageTypeURL string) []inferencetypes.Grantee {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := GranteeKey{GranterAddress: granter, MessageTypeURL: messageTypeURL}
	return append([]inferencetypes.Grantee(nil), s.Grantees[key]...)
}

// EpochGroupData returns epoch group data for epoch + model or nil.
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

// PutEscrow inserts or replaces an escrow record (used by RPC event injection and Phase 3c).
func (s *Store) PutEscrow(e *inferencetypes.DevshardEscrow) {
	if e == nil || e.Id == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := *e
	if s.mainnet != nil {
		anchor, err := s.mainnetAtLocked(context.Background(), s.BlockHeight)
		if err != nil {
			panic(err)
		}
		c.MainnetAnchorHeight = anchor.Height
		c.MainnetAnchorHash = append([]byte(nil), anchor.BlockHash...)
	}
	if e.Slots != nil {
		c.Slots = append([]string(nil), e.Slots...)
	}
	s.Escrows[e.Id] = &c
}

// SetEscrowQueryFault toggles DevshardEscrow query failures (citest fault injection).
func (s *Store) SetEscrowQueryFault(faulted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.escrowQueryFault = faulted
}

// SetEscrowQueryAbsent toggles DevshardEscrow answering found=false (citest fault injection).
func (s *Store) SetEscrowQueryAbsent(absent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.escrowQueryAbsent = absent
}

// EscrowQueryAbsent reports whether DevshardEscrow should answer found=false.
func (s *Store) EscrowQueryAbsent() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.escrowQueryAbsent
}

// EscrowQueryFaulted reports whether DevshardEscrow queries should fail.
func (s *Store) EscrowQueryFaulted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.escrowQueryFault
}

// ParticipantQueryFaulted reports whether Participant queries should fail.
func (s *Store) ParticipantQueryFaulted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.participantQueryFault
}

// SetParticipantQueryFault toggles Participant query failures (test injection).
func (s *Store) SetParticipantQueryFault(faulted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.participantQueryFault = faulted
}

// ParticipantMode is how the Participant query answers for one address.
type ParticipantMode string

const (
	ParticipantModeOK          ParticipantMode = "ok"
	ParticipantModeUnavailable ParticipantMode = "unavailable" // codes.DeadlineExceeded
	ParticipantModeAbsent      ParticipantMode = "absent"      // codes.NotFound
)

// SetParticipantMode sets the Participant query mode for address. ok clears it.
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

// GetParticipantMode returns the Participant query mode for address.
func (s *Store) GetParticipantMode(address string) ParticipantMode {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if mode, ok := s.participantModes[address]; ok {
		return mode
	}
	return ParticipantModeOK
}

// AdvanceBlock increments the latest block height and returns the new value.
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

// SetBlockHeight sets the block height explicitly (tests).
func (s *Store) SetBlockHeight(height int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.BlockHeight = height
}

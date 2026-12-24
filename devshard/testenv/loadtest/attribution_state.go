package loadtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"time"

	"devshard/gatewayprotocol/settlement"
	"devshard/state"
	"devshard/testenv/mockchain/ledgerface"
	"devshard/types"
	"devshard/user"
)

const attributionSignaturesPath = "/v1/debug/signatures"

// The host stats endpoint reports a protocol version, not a state hash. The
// gateway's signature view counts verified host signatures over its state root.
// Only the latest nonce of an unchanged state read can use its cumulative
// signature weight as proof of signatures at that exact nonce.
type attributionCurrentProof struct {
	Nonce     uint64                    `json:"nonce"`
	Weight    uint32                    `json:"sig_weight"`
	Threshold uint32                    `json:"quorum_threshold"`
	Total     uint32                    `json:"total_slots"`
	HostStats []settlement.FileHostStat `json:"host_stats"`
}

func (proof attributionCurrentProof) slot(nonce uint64, slot uint32) (ledgerface.SettleHostStatView, string) {
	if nonce == 0 || proof.Nonce != nonce || proof.Total == 0 || proof.Threshold != proof.Total*2/3+1 || proof.Weight < proof.Threshold || proof.Weight > proof.Total {
		return ledgerface.SettleHostStatView{}, "current state not signed by a quorum at the inference nonce"
	}
	var matching []settlement.FileHostStat
	for _, row := range proof.HostStats {
		if row.SlotID == slot {
			matching = append(matching, row)
		}
	}
	if len(matching) != 1 {
		return ledgerface.SettleHostStatView{}, "missing or duplicate current executor rows"
	}
	row := matching[0]
	return ledgerface.SettleHostStatView{SlotID: slot, Cost: row.Cost, Missed: row.Missed, Invalid: row.Invalid}, ""
}

func readCurrentInferenceList(id string, read func(string, any) error) (map[string]DebugInference, *attributionCurrentProof, error) {
	var before, after struct {
		EscrowID         string     `json:"escrow_id"`
		Nonce            uint64     `json:"nonce"`
		Phase            string     `json:"phase"`
		LiveInferences   int        `json:"live_inferences"`
		SealedInferences int        `json:"sealed_inferences"`
		Group            []HostSlot `json:"group"`
		HostStats        []struct {
			SlotID  *uint32 `json:"slot"`
			Missed  *uint32
			Invalid *uint32
			Cost    *uint64
		} `json:"host_stats"`
	}
	if err := read(attributionStatePath, &before); err != nil {
		return nil, nil, err
	}
	var list struct {
		EscrowID   string          `json:"escrow_id"`
		Inferences json.RawMessage `json:"inferences"`
	}
	if err := read(attributionInferencesPath, &list); err != nil {
		return nil, nil, err
	}
	var signatures struct {
		EscrowID      string `json:"escrow_id"`
		HighestQuorum uint64 `json:"highest_quorum_nonce"`
		HasQuorum     bool   `json:"has_quorum"`
		Nonces        []struct {
			Nonce     uint64 `json:"nonce"`
			Weight    uint32 `json:"sig_weight"`
			Threshold uint32 `json:"quorum_threshold"`
			Total     uint32 `json:"total_slots"`
			HasQuorum bool   `json:"has_quorum"`
		} `json:"nonces"`
	}
	if err := read(attributionSignaturesPath, &signatures); err != nil {
		return nil, nil, err
	}
	if err := read(attributionStatePath, &after); err != nil {
		return nil, nil, err
	}
	if before.EscrowID != id || after.EscrowID != id || list.EscrowID != id || signatures.EscrowID != id || before.Nonce == 0 || !reflect.DeepEqual(before, after) || (before.Phase != "active" && before.Phase != "finalizing") {
		return nil, nil, fmt.Errorf("resident escrow changed during signed inference read")
	}
	if !signatures.HasQuorum || signatures.HighestQuorum != before.Nonce {
		return nil, nil, errors.New(currentPenaltyQuorumUnavailable)
	}
	proof := &attributionCurrentProof{Nonce: before.Nonce}
	matches := 0
	for _, entry := range signatures.Nonces {
		if entry.Nonce > before.Nonce {
			return nil, nil, fmt.Errorf("signature view advanced during inference read")
		}
		if entry.Nonce == before.Nonce {
			matches++
			if !entry.HasQuorum {
				return nil, nil, fmt.Errorf("current nonce has no quorum")
			}
			proof.Weight, proof.Threshold, proof.Total = entry.Weight, entry.Threshold, entry.Total
		}
	}
	if matches != 1 || int(proof.Total) != len(before.Group) || proof.Total == 0 || proof.Threshold != proof.Total*2/3+1 || proof.Weight < proof.Threshold || proof.Weight > proof.Total {
		return nil, nil, fmt.Errorf("invalid current signature quorum")
	}
	group := map[uint32]bool{}
	for _, member := range before.Group {
		if member.ValidatorAddress == "" || group[member.SlotID] {
			return nil, nil, fmt.Errorf("invalid current slot group")
		}
		group[member.SlotID] = true
	}
	seen := map[uint32]bool{}
	for _, row := range before.HostStats {
		if row.SlotID == nil || seen[*row.SlotID] || !group[*row.SlotID] || row.Missed == nil || row.Invalid == nil || row.Cost == nil {
			return nil, nil, fmt.Errorf("invalid current host stats")
		}
		seen[*row.SlotID] = true
		proof.HostStats = append(proof.HostStats, settlement.FileHostStat{SlotID: *row.SlotID, Missed: *row.Missed, Invalid: *row.Invalid, Cost: *row.Cost})
	}
	inferences, err := decodeInferenceRecords(list.Inferences)
	if err != nil {
		return nil, nil, err
	}
	if before.LiveInferences < 0 || before.SealedInferences < 0 || len(inferences) != before.LiveInferences+before.SealedInferences || len(inferences) > attributionRecordLimit {
		return nil, nil, fmt.Errorf("current inference list does not match signed state")
	}
	for id, record := range inferences {
		nonce, err := strconv.ParseUint(id, 10, 64)
		if err != nil || nonce == 0 || nonce > proof.Nonce || !group[record.ExecutorSlot] {
			return nil, nil, fmt.Errorf("inference outside current signed state")
		}
	}
	return inferences, proof, nil
}

// The settled record drop removes the key lookup used by the inspection API,
// but the session DB is retained until the storage retention horizon. Recover
// from a private copy, reusing the gateway's local recovery path. Recovery can
// rebuild SQLite indexes, so it must never open the running gateway's DB.
func (r *invariantRun) readDroppedInferenceList(ctx context.Context, id string, committed ledgerface.SettleTxView) (map[string]DebugInference, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	workDir := filepath.Dir(r.compose)
	key := os.Getenv("TESTENV_USER_PRIVATE_KEY")
	if key == "" {
		var err error
		key, err = envValue(filepath.Join(workDir, ".env"), "TESTENV_USER_PRIVATE_KEY")
		if err != nil {
			return nil, err
		}
	}
	copyDir, err := os.MkdirTemp(workDir, "attribution-session-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(copyDir)
	if id != strconv.FormatUint(committed.EscrowID, 10) {
		return nil, fmt.Errorf("settled escrow identity mismatch")
	}
	source := filepath.Join(workDir, "data", "gateway", "escrow-"+id)
	if err := os.CopyFS(copyDir, os.DirFS(source)); err != nil {
		return nil, fmt.Errorf("copy retained gateway session: %w", err)
	}
	session, machine, err := user.NewLocalSession(user.LocalSessionConfig{PrivateKeyHex: key, EscrowID: id, StoragePath: copyDir})
	if err != nil {
		return nil, err
	}
	records, readErr := recoveredSealedInferenceList(id, session.Nonce(), machine, committed)
	if err := errors.Join(readErr, session.Close()); err != nil {
		return nil, err
	}
	return records, nil
}

func recoveredSealedInferenceList(id string, nonce uint64, machine *state.StateMachine, committed ledgerface.SettleTxView) (map[string]DebugInference, error) {
	snapshot := machine.SnapshotState()
	if snapshot.EscrowID != id || snapshot.Phase != types.PhaseSettlement || snapshot.FinalizeNonce == 0 || len(snapshot.Inferences) != 0 || nonce != committed.Nonce || snapshot.LatestNonce != nonce {
		return nil, fmt.Errorf("retained session does not match finalized state")
	}
	payload, err := state.BuildSettlement(id, snapshot, nil, nonce)
	if err != nil {
		return nil, err
	}
	payload.HostStats = settlement.PresentStats(payload.HostStats)
	root, err := settlement.Root(*payload)
	if err != nil {
		return nil, err
	}
	file := settlement.NewFile(settlement.Message{EscrowID: committed.EscrowID, Nonce: nonce, Version: payload.StateRootAndProtocolVersion, Fees: payload.Fees, RestHash: payload.RestHash, StateRoot: root, HostStats: settlement.HostStatsBySlot(payload.HostStats)})
	if err := matchCommittedSettlement(file, committed); err != nil {
		return nil, err
	}
	sealed := machine.ExportSealedNonces()
	if len(sealed) > attributionRecordLimit {
		return nil, fmt.Errorf("sealed inference evidence exceeds record limit")
	}
	all := machine.ExportAllInferenceRecords()
	if len(all) != len(sealed) {
		return nil, fmt.Errorf("retained sealed inference list is incomplete")
	}
	inferences := make(map[string]DebugInference, len(all))
	for inferenceID, sealNonce := range sealed {
		record, ok := all[inferenceID]
		if !ok || inferenceID == 0 || sealNonce < inferenceID || sealNonce > nonce {
			return nil, fmt.Errorf("missing or inconsistent retained inference %d", inferenceID)
		}
		var status string
		switch record.Status {
		case types.StatusFinished:
			status = statusFinished
		case types.StatusValidated:
			status = statusValidated
		case types.StatusInvalidated:
			status = statusInvalidated
		case types.StatusTimedOut:
			status = statusTimedOut
		case types.StatusChallenged:
			status = statusChallenged
		default:
			return nil, fmt.Errorf("unexpected retained sealed inference status %d", record.Status)
		}
		inferences[strconv.FormatUint(inferenceID, 10)] = DebugInference{Status: status, VotesInvalid: record.VotesInvalid, ExecutorSlot: record.ExecutorSlot, Model: record.Model, ActualCost: record.ActualCost, ReservedCost: record.ReservedCost, StartedAt: startedAtSeconds(record.StartedAtTimeMs)}
	}
	return inferences, nil
}

// Heartbeat diffs continue after the journal marker. Read a consistent
// post-marker state and its verified signatures, retrying transient nonce
// changes within the collection budget instead of requiring a frozen heartbeat.
func (r *invariantRun) readCurrentPenaltyState(ctx context.Context, id string) (map[string]DebugInference, attributionInferenceRead) {
	ctx, cancel := context.WithTimeout(ctx, attributionBarrierTimeout)
	defer cancel()
	base := scopedGatewayURL(r.gatewayURL, id)
	for {
		at := time.Now().UTC()
		inferences, proof, err := readCurrentInferenceList(id, func(path string, out any) error {
			return getJSON(ctx, base+path, r.apiKey, out, attributionResponseLimit)
		})
		if err == nil {
			return inferences, attributionInferenceRead{At: at, Nonce: proof.Nonce, Current: proof, Source: "gateway_signed_state"}
		}
		select {
		case <-ctx.Done():
			return nil, attributionInferenceRead{At: at, Error: err.Error()}
		case <-time.After(attributionBarrierPoll):
		}
	}
}

package host

import (
	"context"
	"time"

	"common/chainoracle/blocks"
	"devshard/heightsync"
	"devshard/logging"
	"devshard/types"
)

type heartbeatTarget struct {
	nonce uint64
	slot  uint32
	hb    *types.MsgHeartbeat
}

func (h *Host) maybeAckHeartbeatsLocked(diffs []types.Diff, hdr *blocks.Header, hdrErr error) {
	if len(diffs) == 0 {
		return
	}
	if h.sm.Phase() != types.PhaseActive {
		return
	}
	if h.peerSeen == nil {
		h.peerSeen = heightsync.NewPeerSeen(uint32(len(h.group)), 0)
	}

	slotsNum := uint64(len(h.group))
	now := time.Now()
	var mine []heartbeatTarget
	for _, diff := range diffs {
		for _, tx := range diff.Txs {
			if tx == nil {
				continue
			}
			if hb := tx.GetHeartbeat(); hb != nil {
				slot := heightsync.SlotForNonce(diff.Nonce, slotsNum)
				if h.slotIDs[slot] {
					mine = append(mine, heartbeatTarget{nonce: diff.Nonce, slot: slot, hb: hb})
				}
			}
			if ack := tx.GetHeightAck(); ack != nil {
				h.peerSeen.MarkFresh(ack.SlotId, ack.ObservedHeight, now)
			}
		}
	}
	if len(mine) == 0 {
		return
	}

	for _, item := range mine {
		ack := h.buildHeightAckLocked(item, hdr, hdrErr, now)
		if ack == nil {
			continue
		}
		if err := heightsync.SignAck(h.signer, ack); err != nil {
			logging.Warn("height ack sign failed", "subsystem", "heightsync",
				"escrow", h.escrowID, "nonce", item.nonce, "slot", item.slot, "error", err)
			continue
		}
		h.mempool.Add(MempoolEntry{
			Tx:         &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}},
			ProposedAt: h.sm.LatestNonce(),
		})
	}
}

func (h *Host) latestHeader(ctx context.Context) (*blocks.Header, error) {
	if h.oracle == nil {
		return nil, ErrNoChainOracle
	}
	return h.oracle.Latest(ctx)
}

func (h *Host) latestHeaderIf(ctx context.Context, need bool) (*blocks.Header, error) {
	if !need {
		return nil, nil
	}
	return h.latestHeader(ctx)
}

func headerStamp(hdr *blocks.Header, err error) (uint64, []byte) {
	if err != nil || hdr == nil || hdr.Height <= 0 || !heightsync.StampPresent(hdr.BlockHash) {
		return 0, nil
	}
	return uint64(hdr.Height), append([]byte(nil), hdr.BlockHash...)
}

func headerStampTime(hdr *blocks.Header, err error) int64 {
	if err != nil || hdr == nil {
		return 0
	}
	return heightsync.HeaderTimeMs(hdr.Time)
}

func (h *Host) stampTimeSource() heightsync.StoredStampTime {
	if h == nil || h.sm == nil {
		return nil
	}
	src, _ := h.sm.HeaderTimes().(heightsync.StoredStampTime)
	return src
}

func (h *Host) floorStampCandidate(producingNonce, height uint64) int64 {
	if h == nil || h.sm == nil || height == 0 {
		return 0
	}
	p, ok := h.sm.HeightSyncFloorPointAsOf(producingNonce)
	if !ok || p.Height != height || p.TimeMs <= 0 {
		return 0
	}
	return p.TimeMs
}

func (h *Host) resolveStampTime(height uint64, hash []byte, candidate int64) (int64, error) {
	return heightsync.ResolveObservedTimeMs(h.stampTimeSource(), height, hash, candidate)
}

func (h *Host) oracleNeededLocked(req HostRequest, newlyApplied []types.Diff) bool {
	if h.hasOwnHeartbeatLocked(newlyApplied) {
		return true
	}
	if h.closeReady != nil && len(newlyApplied) > 0 {
		var claim uint64
		for _, d := range newlyApplied {
			for _, tx := range d.Txs {
				if th := contactHeight(tx); th > claim {
					claim = th
				}
			}
		}
		if claim == 0 {
			return true
		}
	}
	return h.receiptWantsOracleLocked(req)
}

func (h *Host) hasOwnHeartbeatLocked(diffs []types.Diff) bool {
	slotsNum := uint64(len(h.group))
	for _, diff := range diffs {
		for _, tx := range diff.Txs {
			if tx == nil {
				continue
			}
			if hb := tx.GetHeartbeat(); hb != nil {
				slot := heightsync.SlotForNonce(diff.Nonce, slotsNum)
				if h.slotIDs[slot] {
					return true
				}
			}
		}
	}
	return false
}

func (h *Host) receiptWantsOracleLocked(req HostRequest) bool {
	if req.Payload == nil || h.findDiff(req.Diffs, req.Nonce) == nil || len(h.group) == 0 {
		return false
	}
	executorSlot := h.group[req.Nonce%uint64(len(h.group))].SlotID
	return h.slotIDs[executorSlot]
}

// See docs/host.md, "Height-sync duties".
func (h *Host) buildHeightAckLocked(item heartbeatTarget, hdr *blocks.Header, hdrErr error, now time.Time) *types.MsgHeightAck {
	st := heightsync.EvaluateSyncStateFromHeader(h.oracle, hdr, hdrErr, item.hb.ObservedHeight, h.heartbeatCfg)
	var height uint64
	var hash []byte
	if st != types.SyncState_ORACLE_UNAVAILABLE && hdr != nil {
		if hdr.Height > 0 {
			height = uint64(hdr.Height)
		}
		hash = append([]byte(nil), hdr.BlockHash...)
		h.peerSeen.MarkFresh(item.slot, height, now)
	}
	refH, refHash := h.referenceStamp(item.nonce+1, height, hash)
	candidate := int64(0)
	if refH == height {
		candidate = headerStampTime(hdr, hdrErr)
	}
	if candidate <= 0 {
		candidate = h.floorStampCandidate(item.nonce+1, refH)
	}
	refTime, err := h.resolveStampTime(refH, refHash, candidate)
	if err != nil {
		logging.Warn("height ack stamp time rejected", "subsystem", "heightsync",
			"escrow", h.escrowID, "slot", item.slot, "height", refH, "error", err)
		return nil
	}
	return &types.MsgHeightAck{
		RefNonce:          item.nonce,
		SlotId:            item.slot,
		ObservedHeight:    refH,
		ObservedBlockHash: refHash,
		ObservedTimeMs:    refTime,
		SyncState:         st,
		PeerSeen:          h.peerSeen.Bytes(),
	}
}

// See docs/host.md, "Height-sync duties".
func (h *Host) referenceStamp(producingNonce, height uint64, hash []byte) (uint64, []byte) {
	if !h.sm.HeightSyncFloorReady() {
		return 0, nil
	}
	floor, floorHash, known := h.sm.HeightSyncFloorAsOf(producingNonce)
	if !known || floor <= height || !heightsync.StampPresent(floorHash) {
		return height, hash
	}
	return floor, floorHash
}

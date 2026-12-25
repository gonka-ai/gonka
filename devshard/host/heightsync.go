package host

import (
	"bytes"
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

// maybeAckHeartbeatsLocked emits one MsgHeightAck per newly applied heartbeat
// addressed to a slot this host owns. Caller holds h.mu.
//
// The oracle is read once for the whole request so ack stamps match the
// response-leg Anchor of this exchange (honest L4). An ack is required even
// when Latest() fails (ORACLE_UNAVAILABLE); silence is worse for the roster.
// After MsgFinalizeRound the host is no longer Active and must not emit acks.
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
				if h.SlotIDs()[slot] {
					mine = append(mine, heartbeatTarget{nonce: diff.Nonce, slot: slot, hb: hb})
				}
			}
			// peer_seen is claims *from* a slot (§11.2): host-signed acks and
			// repair HEIGHT. Sequencer-composed heartbeats are not.
			if ack := tx.GetHeightAck(); ack != nil {
				h.peerSeen.MarkFresh(ack.SlotId, ack.ObservedHeight, now)
			}
		}
	}
	if len(mine) == 0 {
		return
	}

	for _, item := range mine {
		if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) && !h.CanSignSlot(item.slot) {
			continue
		}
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
	if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		if oracle, ok := h.oracle.(interface {
			LatestForProof(context.Context) (*blocks.Header, error)
		}); ok {
			return oracle.LatestForProof(ctx)
		}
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

// stampTimeSource is the host's non-fetching header-time map, if installed.
func (h *Host) stampTimeSource() heightsync.StoredStampTime {
	if h == nil || h.sm == nil {
		return nil
	}
	src, _ := h.sm.HeaderTimes().(heightsync.StoredStampTime)
	return src
}

// floorStampCandidate returns F(m).TimeMs when stamp height is exactly that
// floor height. Optimistic ResolveObservedTimeMs candidate on map miss so a
// floor carry does not stamp time 0.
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

// resolveStampTime applies the optimistic map rule for a stamp the host is
// about to sign. candidate is the tip/event time when the stamp height is that
// tip, or floor TimeMs when carrying F without a tip time. Caller holds h.mu
// when the map may race with apply; StoredAt itself is concurrency-safe.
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
				if h.SlotIDs()[slot] {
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
	return h.SlotIDs()[executorSlot]
}

// buildHeightAckLocked produces the ack for one heartbeat addressed to this host.
//
// The height it puts in Diff is a *reference* height — max(own tip, floor) —
// exactly like an executor receipt, because the log has one height semantics
// (spec §14). The host's own oracle reading stays first-party in two places that
// do not enter the log: the response-leg Anchor of this exchange, which L4 binds
// to the ack through that same max(), and sync_state, which labels divergence
// for the gateway's monitoring surface.
//
// The floor is read at ref_nonce+1, matching RefProducingNonce: the host has
// applied through ref_nonce inclusive, so the soliciting heartbeat's own stamp
// is part of the bar it must clear. Reading F(ref_nonce) instead — excluding
// that heartbeat, since AsOf is exclusive — leaves a lagging host stamping below
// the floor the verifier will judge it against, which is L0-invalid.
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

// referenceStamp is the producer side of L0: a reference height must be
// max(own_tip, F(m)) for producing nonce m, or absent. It is never below F(m).
//
// Lifting to the floor is not a false claim. The floor is a height already in
// the log, so a stamp equal to it is self-evidently a carry: the verifier can
// see which earlier tx established that floor and who signed it, so blame for a
// bad height stays with its originator rather than with the carrier (L6). The
// host's own view stays first-party in the response-leg Anchor and in sync_state.
//
// Carrying has no plausibility escape, and used to. The rule was "omit if F is
// more than W_conf above my own tip", which sounded like refusing to repeat a
// poisoned height and was in practice the opposite: the first participant to
// stamp a height nobody else could reach silenced every honest host's stamp for
// the rest of the session, since none of them could carry a floor that far away
// and none could lower it. A height is judged where it enters the log — envelope
// admission, |Δ| > D, Strong (§8/§15) — not by the carriers downstream of it.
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

// HeightAckMatchesAnchor checks the producer's reference stamp for this ACK.
func (h *Host) HeightAckMatchesAnchor(ack *types.MsgHeightAck, height uint64, hash []byte) bool {
	wantHeight, wantHash := h.referenceStamp(ack.RefNonce+1, height, hash)
	return ack.ObservedHeight == wantHeight && bytes.Equal(ack.ObservedBlockHash, wantHash)
}

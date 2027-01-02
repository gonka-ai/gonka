package heightsync

import (
	"strings"
	"time"

	"common/chainoracle/blocks"
)

// See devshard/docs/height-sync-implementation.md#a-carried-anchor-expires.
const DefaultOriginatorFreshness = 120 * time.Second

type AnchorCadenceTag string

const (
	TagCadence AnchorCadenceTag = "cadence"
	TagLazy    AnchorCadenceTag = "lazy"
)

type InboundAnchorResult string

const (
	ResultOmit                InboundAnchorResult = "omit"
	ResultValidAnchor         InboundAnchorResult = "valid_anchor"
	ResultValidLazyAnchor     InboundAnchorResult = "valid_lazy_anchor"
	ResultInvalidStaleOrigin  InboundAnchorResult = "invalid_stale_origin"
	ResultInvalidSyncTurnOmit InboundAnchorResult = "invalid_sync_turn_omit"
)

type InboundValidateParams struct {
	Nonce     uint64
	K         uint64
	Slots     uint64
	Escrow    *EscrowHeightSyncHints
	Now       time.Time
	Freshness time.Duration
	OracleHdr *blocks.Header
}

type InboundValidation struct {
	Result InboundAnchorResult
	Tag    AnchorCadenceTag
	Reason string
	Trust  AttestationTrust
}

func NonceInSyncTurn(nonce, k, slots uint64, escrow *EscrowHeightSyncHints) bool {
	if inEscrowForcedWindow(DecideHints{Nonce: nonce, Escrow: escrow}) {
		return true
	}
	if nonce == 0 {
		return false
	}
	if slots == 0 {
		slots = defaultSlotsNum
	}
	if k == 0 {
		k = defaultAnchorK
	}
	if nonce <= slots {
		return true
	}
	if nonce >= k && nonce%k < slots {
		if escrow != nil && escrow.CadenceSwallowUntil != 0 {
			if nonce > escrow.SwallowFe && nonce <= escrow.CadenceSwallowUntil {
				return false
			}
		}
		return true
	}
	return false
}

func isCarryForwardAnchor(hs *HeightSyncSection) bool {
	if hs == nil {
		return false
	}
	return strings.TrimSpace(hs.OriginatorSenderID) != "" || hs.OriginatorTimestampMs > 0
}

func originatorObservedAt(hs *HeightSyncSection) int64 {
	if hs == nil {
		return 0
	}
	if hs.OriginatorTimestampMs > 0 {
		return hs.OriginatorTimestampMs
	}
	return hs.TimestampUnixMs
}

func freshnessOK(hs *HeightSyncSection, now time.Time, freshness time.Duration) bool {
	if freshness <= 0 {
		freshness = DefaultOriginatorFreshness
	}
	ts := originatorObservedAt(hs)
	if ts <= 0 {
		return false
	}
	return now.Sub(time.UnixMilli(ts)) <= freshness
}

// See devshard/docs/height-sync-implementation.md#a-carried-anchor-expires.
func ClassifyInboundRequestAnchor(hs *HeightSyncSection, p InboundValidateParams) InboundValidation {
	if !IsAnchorSection(hs) {
		if NonceInSyncTurn(p.Nonce, p.K, p.Slots, p.Escrow) {
			return InboundValidation{Result: ResultInvalidSyncTurnOmit, Reason: "sync_turn_anchor_missing"}
		}
		return InboundValidation{Result: ResultOmit}
	}

	if isCarryForwardAnchor(hs) {
		if !freshnessOK(hs, p.Now, p.Freshness) {
			return InboundValidation{
				Result: ResultInvalidStaleOrigin,
				Reason: "stale_origin",
				Trust:  TrustDisputeCarrier,
			}
		}
	}

	trust := InboundTrust(hs, p.OracleHdr)
	if NonceInSyncTurn(p.Nonce, p.K, p.Slots, p.Escrow) {
		return InboundValidation{
			Result: ResultValidAnchor,
			Tag:    TagCadence,
			Trust:  trust,
		}
	}
	if isCarryForwardAnchor(hs) {
		return InboundValidation{
			Result: ResultValidLazyAnchor,
			Tag:    TagLazy,
			Trust:  trust,
		}
	}
	return InboundValidation{
		Result: ResultValidAnchor,
		Tag:    TagLazy,
		Trust:  trust,
	}
}

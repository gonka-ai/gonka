package headertime

import "time"

const LegacyShadowEpsilon = 5 * time.Second

type LegacyShadow struct {
	Cause    string
	StampDue bool
	Mismatch bool
}

// See devshard/docs/header-time-map.md#legacy-shadow.
func CompareLegacyShadow(now, wallAnchor, wallDeadline time.Time, stampMs int64, missing bool) LegacyShadow {
	if missing || stampMs <= 0 {
		return LegacyShadow{Cause: "stamp_missing"}
	}
	stampDeadline := time.UnixMilli(stampMs).Add(wallDeadline.Sub(wallAnchor))
	stampDue := !now.Before(stampDeadline)
	delta := wallDeadline.Sub(stampDeadline)
	if delta < 0 {
		delta = -delta
	}
	if delta <= LegacyShadowEpsilon {
		return LegacyShadow{StampDue: stampDue}
	}
	later := wallDeadline
	if stampDeadline.After(later) {
		later = stampDeadline
	}
	if stampDue && now.Sub(later) > LegacyShadowEpsilon {
		return LegacyShadow{Cause: "both_due", StampDue: true, Mismatch: true}
	}
	if stampDeadline.After(wallDeadline) {
		return LegacyShadow{Cause: "stamp_late", StampDue: stampDue, Mismatch: true}
	}
	return LegacyShadow{Cause: "stamp_early", StampDue: stampDue, Mismatch: true}
}

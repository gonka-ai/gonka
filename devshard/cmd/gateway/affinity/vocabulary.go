package affinity

type Key string

type Status int

const (
	StatusHit Status = iota
	StatusNew
	StatusExpired
	StatusPinAged
	StatusShareCapped
	StatusBelowMinCached
	NoKey         Key    = ""
	NoParticipant string = ""
	NoSession     string = ""
)

type Exception string

const (
	ExceptionNone           Exception = ""
	ExceptionNewKey         Exception = "new_key"
	ExceptionExpired        Exception = "expired"
	ExceptionGateBlocked    Exception = "gate_blocked"
	ExceptionNotInGroup     Exception = "not_in_group"
	ExceptionPinAged        Exception = "pin_aged"
	ExceptionShareCapped    Exception = "share_capped"
	ExceptionMaxBurns       Exception = "max_burns"
	ExceptionBelowMinCached Exception = "below_min_cached"
)

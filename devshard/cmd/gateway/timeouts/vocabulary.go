package timeouts

// Kind identifies scheduled work independently of the wire timeout reasons.
type Kind uint8

const (
	Refused Kind = iota + 1
	Execution
	UsageChallenge

	DetailSessionClosed  = "session_closed"
	DetailGatewayStopped = "gateway_stopped"
	DetailPanic          = "panic"
	noCancellationDetail = ""
)

// IsScheduleDetail reports a word the schedule itself ends an action with.
func IsScheduleDetail(detail string) bool {
	switch detail {
	case DetailSessionClosed, DetailGatewayStopped, DetailPanic:
		return true
	default:
		return false
	}
}

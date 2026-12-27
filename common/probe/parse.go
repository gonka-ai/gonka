package probe

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Unix ms for ~2001..~2286. Values in this band in an *_unix_ns / *-Ns field
// are almost certainly milliseconds mislabeled as nanoseconds.
const (
	unixMilliMin int64 = 1_000_000_000_000  // ~2001-09-09
	unixMilliMax int64 = 10_000_000_000_000 // ~2286-11-20
)

// Unix ns for ~2001-09-09. A smaller nonzero value in an *_unix_ns / *-Ns
// field is not a nanosecond wall clock: a negative "unset" sentinel, or
// seconds or microseconds written into a nanosecond field.
const unixNanoMin int64 = 1_000_000_000_000_000_000

// pingJSON uses pointers so absent and null timestamps stay distinct from a
// present number. A present 0 is still unset: see unixNsOrUnset.
type pingJSON struct {
	RecvUnixNs *int64 `json:"recv_unix_ns"`
	SendUnixNs *int64 `json:"send_unix_ns"`
}

// unixNsOrUnset treats 0 as an unset timestamp. Unix epoch is not a wall clock
// in this contract, and encoding/json emits 0 for an int64 the server never set.
func unixNsOrUnset(n int64) (int64, bool) {
	if n == 0 {
		return 0, false
	}
	return n, true
}

func parsePingTimestamps(h http.Header, body []byte) (recv, send int64, hasRecv, hasSend bool, err error) {
	if v := h.Get(HeaderServerRecvNs); v != "" {
		n, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil {
			return 0, 0, false, false, fmt.Errorf("probe: parse %s: %w", HeaderServerRecvNs, perr)
		}
		if n, ok := unixNsOrUnset(n); ok {
			if err := rejectImplausibleNanos(n); err != nil {
				return 0, 0, false, false, err
			}
			recv, hasRecv = n, true
		}
	}
	if v := h.Get(HeaderServerSendNs); v != "" {
		n, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil {
			return 0, 0, false, false, fmt.Errorf("probe: parse %s: %w", HeaderServerSendNs, perr)
		}
		if n, ok := unixNsOrUnset(n); ok {
			if err := rejectImplausibleNanos(n); err != nil {
				return 0, 0, false, false, err
			}
			send, hasSend = n, true
		}
	}
	if hasRecv && hasSend {
		if send < recv {
			return 0, 0, false, false, fmt.Errorf("probe: send_ns < recv_ns")
		}
		return recv, send, true, true, nil
	}
	if hasRecv || hasSend {
		// Partial headers are unusable for four-timestamp math.
		return 0, 0, false, false, fmt.Errorf("probe: incomplete ping timestamp headers")
	}

	if len(body) == 0 || body[0] != '{' {
		return 0, 0, false, false, nil
	}
	var pj pingJSON
	if jerr := json.Unmarshal(body, &pj); jerr != nil {
		return 0, 0, false, false, nil // not JSON ping; ignore
	}
	if pj.RecvUnixNs != nil {
		if n, ok := unixNsOrUnset(*pj.RecvUnixNs); ok {
			recv, hasRecv = n, true
		}
	}
	if pj.SendUnixNs != nil {
		if n, ok := unixNsOrUnset(*pj.SendUnixNs); ok {
			send, hasSend = n, true
		}
	}
	if !hasRecv && !hasSend {
		// Absent, null, or explicit 0 on both sides: no usable timestamps.
		return 0, 0, false, false, nil
	}
	if !hasRecv || !hasSend {
		// Partial JSON pairs are unusable for four-timestamp math.
		return 0, 0, false, false, fmt.Errorf("probe: incomplete ping timestamp json")
	}
	if err := rejectImplausibleNanos(recv); err != nil {
		return 0, 0, false, false, err
	}
	if err := rejectImplausibleNanos(send); err != nil {
		return 0, 0, false, false, err
	}
	if send < recv {
		return 0, 0, false, false, fmt.Errorf("probe: send_unix_ns < recv_unix_ns")
	}
	return recv, send, true, true, nil
}

func rejectMillisAsNanos(v int64) error {
	if v >= unixMilliMin && v <= unixMilliMax {
		return fmt.Errorf("probe: timestamp %d looks like unix milliseconds in a nanosecond field", v)
	}
	return nil
}

func rejectImplausibleNanos(v int64) error {
	if err := rejectMillisAsNanos(v); err != nil {
		return err
	}
	if v < unixNanoMin {
		return fmt.Errorf("probe: timestamp %d is not a unix nanosecond wall clock", v)
	}
	return nil
}

func parseDateHeader(h http.Header) (time.Time, bool) {
	v := h.Get("Date")
	if v == "" {
		return time.Time{}, false
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

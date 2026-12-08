package probe_test

// A nonzero timestamp below ~2001-09-09 in nanoseconds is not a wall clock:
// a server that uses -1 as "unset", or that writes Unix seconds or
// microseconds into a nanosecond field, would otherwise produce a clock
// sample decades off.

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"common/probe"

	"github.com/stretchr/testify/require"
)

func TestImplausibleClock_HeaderNegativeSentinel(t *testing.T) {
	n := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).UnixNano()
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{
			probe.HeaderServerRecvNs: {"-1"},
			probe.HeaderServerSendNs: {strconv.FormatInt(n, 10)},
		},
	})
	require.True(t, r.Up)
	require.False(t, r.HasDivergence, "recv header -1 became a clock sample: %+v", r)
	require.Error(t, r.Err)
	require.Contains(t, r.Err.Error(), "not a unix nanosecond wall clock")
}

func TestImplausibleClock_HeaderUnixSeconds(t *testing.T) {
	s := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).Unix()
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{
			probe.HeaderServerRecvNs: {strconv.FormatInt(s, 10)},
			probe.HeaderServerSendNs: {strconv.FormatInt(s+1, 10)},
		},
	})
	require.True(t, r.Up)
	require.False(t, r.HasDivergence, "unix seconds in the ns headers became a clock sample: %+v", r)
	require.Error(t, r.Err)
	require.Contains(t, r.Err.Error(), "not a unix nanosecond wall clock")
}

func TestImplausibleClock_JSONMicroseconds(t *testing.T) {
	us := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).UnixMicro()
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{"Content-Type": {"application/json"}},
		body:   `{"recv_unix_ns":` + strconv.FormatInt(us, 10) + `,"send_unix_ns":` + strconv.FormatInt(us+1, 10) + `}`,
	})
	require.True(t, r.Up)
	require.False(t, r.HasDivergence, "unix microseconds in the ns json fields became a clock sample: %+v", r)
	require.Error(t, r.Err)
	require.Contains(t, r.Err.Error(), "not a unix nanosecond wall clock")
}

func TestImplausibleClock_JSONNegativeFallsBackToDate(t *testing.T) {
	n := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).UnixNano()
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{
			"Content-Type": {"application/json"},
			"Date":         {"Fri, 09 Oct 2026 12:00:00 GMT"},
		},
		body: `{"recv_unix_ns":-1,"send_unix_ns":` + strconv.FormatInt(n, 10) + `}`,
	})
	require.True(t, r.Up)
	require.True(t, r.HasDivergence)
	require.Equal(t, probe.KindDate, r.DivergenceSource)
}

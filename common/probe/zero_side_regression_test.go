package probe_test

// Explicit 0 is an unset timestamp, same as a missing or null field.
// A server that json-encodes an int64 without omitempty emits 0 for a
// clock it never set.

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"common/probe"

	"github.com/stretchr/testify/require"
)

type zeroSideTransport struct {
	header http.Header
	body   string
}

func (t zeroSideTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	h := http.Header{}
	for k, v := range t.header {
		h[k] = v
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(t.body)),
		Request:    req,
	}, nil
}

func probeOnceZeroSide(t *testing.T, tr zeroSideTransport) probe.Result {
	t.Helper()
	fixed := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	p, err := probe.New(probe.Config{
		Interval:  time.Second,
		Timeout:   200 * time.Millisecond,
		Clock:     func() time.Time { return fixed },
		Transport: tr,
	})
	require.NoError(t, err)
	return p.ProbeOnce(context.Background(), probe.Target{
		Key:      "fixture",
		ClockURL: "http://fixture.invalid/clock",
	})
}

func TestZeroSide_JSONRecvZero(t *testing.T) {
	n := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).UnixNano()
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{"Content-Type": {"application/json"}},
		body:   `{"recv_unix_ns":0,"send_unix_ns":` + strconv.FormatInt(n, 10) + `}`,
	})
	require.True(t, r.Up)
	require.False(t, r.HasDivergence, "explicit recv_unix_ns=0 became a clock sample: %+v", r)
	require.Error(t, r.Err)
	require.Contains(t, r.Err.Error(), "incomplete ping timestamp json")
}

func TestZeroSide_JSONRecvZeroFallsBackToDate(t *testing.T) {
	n := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).UnixNano()
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{
			"Content-Type": {"application/json"},
			"Date":         {"Fri, 09 Oct 2026 12:00:00 GMT"},
		},
		body: `{"recv_unix_ns":0,"send_unix_ns":` + strconv.FormatInt(n, 10) + `}`,
	})
	require.True(t, r.Up)
	require.True(t, r.HasDivergence)
	require.Equal(t, probe.KindDate, r.DivergenceSource)
}

func TestZeroSide_HeaderRecvZero(t *testing.T) {
	n := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).UnixNano()
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{
			probe.HeaderServerRecvNs: {"0"},
			probe.HeaderServerSendNs: {strconv.FormatInt(n, 10)},
		},
	})
	require.True(t, r.Up)
	require.False(t, r.HasDivergence, "explicit recv header 0 became a clock sample: %+v", r)
	require.Error(t, r.Err)
	require.Contains(t, r.Err.Error(), "incomplete ping timestamp headers")
}

func TestZeroSide_HeaderBothZero(t *testing.T) {
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{
			probe.HeaderServerRecvNs: {"0"},
			probe.HeaderServerSendNs: {"0"},
		},
	})
	require.True(t, r.Up)
	require.False(t, r.HasDivergence, "header pair 0/0 became a clock sample: %+v", r)
	require.NoError(t, r.Err)
}

func TestZeroSide_JSONSendZero(t *testing.T) {
	n := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).UnixNano()
	r := probeOnceZeroSide(t, zeroSideTransport{
		header: http.Header{"Content-Type": {"application/json"}},
		body:   `{"recv_unix_ns":` + strconv.FormatInt(n, 10) + `,"send_unix_ns":0}`,
	})
	require.True(t, r.Up)
	require.False(t, r.HasDivergence, "explicit send_unix_ns=0 became a clock sample: %+v", r)
	require.Error(t, r.Err)
	require.Contains(t, r.Err.Error(), "incomplete ping timestamp json")
}

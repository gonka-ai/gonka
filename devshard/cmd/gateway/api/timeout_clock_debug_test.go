package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/types"
)

// timeoutClockSession is the debug route's escrow: a session whose only read
// the handler needs is the frozen config's clock mode.
type timeoutClockSession struct {
	registry.EscrowSession
	header bool
}

func (s timeoutClockSession) SessionConfig() types.SessionConfig {
	cfg := types.SessionConfig{}
	cfg.HeightsyncTimeoutClock = s.header
	return cfg
}

func registerTimeoutClockEscrows(live *harness, escrows ...struct {
	id     string
	header bool
}) {
	for _, escrow := range escrows {
		live.escrows.escrows = append(live.escrows.escrows, scheduler.Escrow{ID: escrow.id, Model: "qwen"})
		live.escrows.sessions[escrow.id] = timeoutClockSession{header: escrow.header}
	}
}

func TestDebugTimeoutClockAfterMismatch(t *testing.T) {
	live := newHarness(t)
	registerTimeoutClockEscrows(live, struct {
		id     string
		header bool
	}{"escrow-b7", false})

	before := headertime.TimeoutClockDebug().MismatchTotal
	headertime.RecordClockMismatch("gateway", "execution", "escrow-b7", 15, headertime.DueEval{
		Active:    headertime.DueSide{Due: true, Wall: true},
		Shadow:    headertime.DueSide{Due: false},
		HasShadow: true,
		Mismatch:  true,
	}, 1_700_000_100, 1_700_100_000_000, 77)

	recorder := live.request(t, http.MethodGet, "/v1/debug/timeout-clock", "", adminHeaders())
	require.Equal(t, http.StatusOK, recorder.Code)

	var body struct {
		MismatchTotal          float64                         `json:"mismatch_total"`
		HeightsyncTimeoutClock *bool                           `json:"heightsync_timeout_clock"`
		LastMismatch           *headertime.ClockMismatchSample `json:"last_mismatch"`
		Escrows                []struct {
			Escrow                 string                          `json:"escrow"`
			HeightsyncTimeoutClock bool                            `json:"heightsync_timeout_clock"`
			LastMismatch           *headertime.ClockMismatchSample `json:"last_mismatch"`
		} `json:"escrows"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.NotNil(t, body.HeightsyncTimeoutClock)
	require.False(t, *body.HeightsyncTimeoutClock)
	require.GreaterOrEqual(t, body.MismatchTotal, before+1)
	require.GreaterOrEqual(t, body.MismatchTotal, 1.0)
	require.NotNil(t, body.LastMismatch)
	require.True(t, body.LastMismatch.WallDue)
	require.False(t, body.LastMismatch.StampDue)
	require.Equal(t, "escrow-b7", body.LastMismatch.Escrow)
	require.Equal(t, uint64(15), body.LastMismatch.Nonce)
	require.Equal(t, "execution", body.LastMismatch.Reason)
	require.Equal(t, int64(1_700_000_100), body.LastMismatch.WallAnchor)
	require.Equal(t, int64(1_700_100_000_000), body.LastMismatch.StampMs)
	require.Len(t, body.Escrows, 1)
	require.Equal(t, "escrow-b7", body.Escrows[0].Escrow)
	require.False(t, body.Escrows[0].HeightsyncTimeoutClock)
	require.NotNil(t, body.Escrows[0].LastMismatch)
	require.Equal(t, uint64(15), body.Escrows[0].LastMismatch.Nonce)
}

func TestDebugTimeoutClockOmitsModeWhenSeveralEscrows(t *testing.T) {
	live := newHarness(t)
	registerTimeoutClockEscrows(live,
		struct {
			id     string
			header bool
		}{"a", false},
		struct {
			id     string
			header bool
		}{"b", true},
	)
	recorder := live.request(t, http.MethodGet, "/v1/debug/timeout-clock", "", adminHeaders())
	require.Equal(t, http.StatusOK, recorder.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	_, ok := body["heightsync_timeout_clock"]
	require.False(t, ok, "one process mode is only present for a single escrow")
	escrows, ok := body["escrows"].([]any)
	require.True(t, ok)
	require.Len(t, escrows, 2)
}

// The latest sample is attached only to the escrow it names. Another escrow
// keeps its own clock mode and does not inherit that sample.
func TestDebugTimeoutClockKeepsLastMismatchOnItsEscrow(t *testing.T) {
	live := newHarness(t)
	registerTimeoutClockEscrows(live,
		struct {
			id     string
			header bool
		}{"escrow-a", true},
		struct {
			id     string
			header bool
		}{"escrow-b", false},
	)
	headertime.RecordClockMismatch("gateway", "refused", "escrow-b", 4, headertime.DueEval{
		Active:    headertime.DueSide{Due: true, Wall: true},
		Shadow:    headertime.DueSide{Due: false},
		HasShadow: true,
		Mismatch:  true,
		Cause:     "stamp_late",
	}, 1_700_000_000, 1_800_000_000_000, 9)

	recorder := live.request(t, http.MethodGet, "/v1/debug/timeout-clock", "", adminHeaders())
	require.Equal(t, http.StatusOK, recorder.Code)

	var body struct {
		LastMismatch *headertime.ClockMismatchSample `json:"last_mismatch"`
		Escrows      []struct {
			Escrow                 string                          `json:"escrow"`
			HeightsyncTimeoutClock bool                            `json:"heightsync_timeout_clock"`
			LastMismatch           *headertime.ClockMismatchSample `json:"last_mismatch"`
		} `json:"escrows"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.NotNil(t, body.LastMismatch)
	require.Equal(t, "escrow-b", body.LastMismatch.Escrow)
	require.Len(t, body.Escrows, 2)
	require.Equal(t, "escrow-a", body.Escrows[0].Escrow)
	require.True(t, body.Escrows[0].HeightsyncTimeoutClock)
	require.Nil(t, body.Escrows[0].LastMismatch)
	require.Equal(t, "escrow-b", body.Escrows[1].Escrow)
	require.False(t, body.Escrows[1].HeightsyncTimeoutClock)
	require.NotNil(t, body.Escrows[1].LastMismatch)
	require.Equal(t, uint64(4), body.Escrows[1].LastMismatch.Nonce)
	require.Equal(t, "stamp_late", body.Escrows[1].LastMismatch.MismatchCause)
}

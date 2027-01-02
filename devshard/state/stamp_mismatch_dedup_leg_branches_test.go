package state

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestStampMismatchDedupLegBranches pins stampMismatchDedupLeg's collapse of
// the apply-path legs "start"/"confirm" onto the scanner's qualified legs
// ("started_at:<id>"/"confirmed_at:<id>") and that every other leg keys
// unchanged.
//
// Test flow:
//  1. Call stampMismatchDedupLeg for the apply legs, the qualified scanner legs, and the unqualified legs.
//  2. Assert apply legs collapse onto the scanner's identity and every other leg keys unchanged.
func TestStampMismatchDedupLegBranches(t *testing.T) {
	tests := []struct {
		name        string
		leg         string
		inferenceID uint64
		want        string
	}{
		{name: "start resolves to started_at with id", leg: "start", inferenceID: 7, want: "started_at:7"},
		{name: "confirm resolves to confirmed_at with id", leg: "confirm", inferenceID: 7, want: "confirmed_at:7"},
		{name: "started_at with id is preserved", leg: "started_at:7", inferenceID: 0, want: "started_at:7"},
		{name: "confirmed_at with id is preserved", leg: "confirmed_at:7", inferenceID: 0, want: "confirmed_at:7"},
		{name: "floor is unchanged", leg: "floor", inferenceID: 0, want: "floor"},
		{name: "finish is unchanged", leg: "finish", inferenceID: 0, want: "finish"},
		{name: "heartbeat is unchanged", leg: "heartbeat", inferenceID: 0, want: "heartbeat"},
		{name: "height_ack is unchanged", leg: "height_ack", inferenceID: 0, want: "height_ack"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, stampMismatchDedupLeg(tt.leg, tt.inferenceID))
		})
	}
}

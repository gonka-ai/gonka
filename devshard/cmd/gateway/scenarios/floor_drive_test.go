package scenarios

import "context"

// driveFloor raises an escrow's height floor to the chain tip once, as production's quiet-session heartbeat does: the harness runs no heartbeat, so an idle escrow's floor moves only with traffic or this step, and a finalize needs it settled some blocks past a carried point to drain a live record.
type driveFloor struct{ escrowID func(*gatewayHarness) string }

func (step driveFloor) apply(harness *gatewayHarness) {
	escrowID := step.escrowID(harness)
	harness.fleet.escrowsMu.Lock()
	built, known := harness.fleet.escrows[escrowID]
	harness.fleet.escrowsMu.Unlock()
	if !known || built.session == nil {
		harness.t.Fatalf("driveFloor(%s): no open fleet session", escrowID)
	}
	if err := built.session.DriveTimeoutFloor(context.Background()); err != nil {
		harness.t.Logf("driveFloor(%s) = %v", escrowID, err)
	}
}

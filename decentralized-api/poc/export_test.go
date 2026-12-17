package poc

import (
	"context"
	"time"

	"decentralized-api/broker"
)

// DispatchVerdictForTest starts the same MLNode job that the worker submits
// after proof verification. The callback test provides the validatee's key.
func (v *OffChainValidator) DispatchVerdictForTest(ctx context.Context, height int64, address, pubKey string, nodes []broker.NodeResponse, counter *int) bool {
	work := verdictWork(address)
	work.pubKey = pubKey
	return v.dispatchToMLNode(ctx, &work, nodes, counter, height, "stage-hash", testModelPocParams()) == validateDispatched
}

func (v *OffChainValidator) CheckVerdictsForTest(ctx context.Context, height int64, now time.Time) {
	v.redispatchOverdue(ctx, height, now)
}

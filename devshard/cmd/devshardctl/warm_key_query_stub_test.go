package main

import (
	"context"
	"fmt"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc"
)

// The phase-gate stub implements chain.InferenceClient. These two queries
// were added with the warm-key log, so the stub has to answer them. They
// live here so phase_gate_snapshot_stub_test.go stays the 0.2.17 file.

func (s *preservedSnapshotStub) WarmKeyEntry(context.Context, *inferencetypes.QueryWarmKeyEntryRequest, ...grpc.CallOption) (*inferencetypes.QueryWarmKeyEntryResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *preservedSnapshotStub) WarmKeyLog(context.Context, *inferencetypes.QueryWarmKeyLogRequest, ...grpc.CallOption) (*inferencetypes.QueryWarmKeyLogResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

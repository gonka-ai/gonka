package inference

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestDevshardHostStatsProto_RoundTripsLaterCounters(t *testing.T) {
	in := &DevshardHostStatsProto{
		SlotId: 1, Validated: 7, Finished: 8, Cancelled: 9, Failed: 10,
	}
	raw, err := proto.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out := &DevshardHostStatsProto{}
	if err := proto.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	if out.Validated != 7 || out.Finished != 8 || out.Cancelled != 9 || out.Failed != 10 {
		t.Fatalf("decoded %+v", out)
	}
	fields := out.ProtoReflect().Descriptor().Fields()
	for _, name := range []protoreflect.Name{"validated", "finished", "cancelled", "failed"} {
		if fields.ByName(name) == nil {
			t.Fatalf("descriptor missing %s", name)
		}
	}
}

func TestDevshardSettlementHostStats_RoundTripsLaterCounters(t *testing.T) {
	in := &DevshardSettlementHostStats{
		SlotId: 2, Validated: 3, Finished: 4, Cancelled: 5, Failed: 6,
	}
	raw, err := proto.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out := &DevshardSettlementHostStats{}
	if err := proto.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	if out.Validated != 3 || out.Finished != 4 || out.Cancelled != 5 || out.Failed != 6 {
		t.Fatalf("decoded %+v", out)
	}
}

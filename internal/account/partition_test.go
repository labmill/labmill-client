package account

import (
	"testing"

	"labmill-client/internal/store"
)

func TestReportUsesSchedulerPartition(t *testing.T) {
	j := store.Job{State: store.StateCompleted, RemoteID: "9",
		Facts: store.Facts{RemoteID: "9", Partition: "gpu-long"}}
	in, ok := BuildReport(j, nil, "ref")
	if !ok || in.Partition != "gpu-long" {
		t.Errorf("ok=%v partition=%q", ok, in.Partition)
	}
	j.Facts.Partition = "bad partition; name"
	if in, _ = BuildReport(j, nil, "ref"); in.Partition != "" {
		t.Errorf("odd name sent: %q", in.Partition)
	}
	j.Facts = store.Facts{RemoteID: "1", Partition: "old"} // an earlier run
	if in, _ = BuildReport(j, nil, "ref"); in.Partition != "" {
		t.Errorf("earlier run sent: %q", in.Partition)
	}
}

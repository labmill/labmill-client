package account

import (
	"strings"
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

func TestReportResultsStayed(t *testing.T) {
	ev := func(remote string) []store.Event {
		return []store.Event{{Kind: EventResultsStayed, Text: `{"remote_id":"` + remote + `","files":3,"bytes":6000}`}}
	}
	for _, private := range []bool{false, true} {
		j := store.Job{State: store.StateCompleted, RemoteID: "9"}
		evs := ev("9")
		if private {
			evs = append(evs, store.Event{Kind: EventPrivate})
		}
		in, ok := BuildReport(j, evs, "ref")
		if !ok {
			t.Fatal("no report")
		}
		if got := string(in.Used); !strings.Contains(got, `"results_stayed":{"bytes":6000,"files":3}`) {
			t.Errorf("private=%v used = %s", private, got)
		}
		if !in.ResultsStayed {
			t.Errorf("private=%v: flag not set", private)
		}
	}
	in, _ := BuildReport(store.Job{State: store.StateCompleted, RemoteID: "10"}, ev("9"), "ref")
	if strings.Contains(string(in.Used), "results_stayed") {
		t.Errorf("an earlier run counted: %s", in.Used)
	}
}

// A failed job with results that stayed still reports its Slurm reason.
func TestReportFailedKeepsCategoryWithResultsStayed(t *testing.T) {
	j := store.Job{State: store.StateFailed, RemoteID: "9", Message: "TIMEOUT"}
	evs := []store.Event{{Kind: EventResultsStayed, Text: `{"remote_id":"9","files":3,"bytes":6000}`}}
	in, ok := BuildReport(j, evs, "ref")
	if !ok || in.State != "TIMEOUT" || in.FailureCategory != "timeout" {
		t.Errorf("ok=%v state=%q category=%q", ok, in.State, in.FailureCategory)
	}
}

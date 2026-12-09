package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"labmill-client/internal/agent"
	"labmill-client/internal/backend"
	"labmill-client/internal/rules"
	"labmill-client/internal/store"
)

func paidHarness(t *testing.T) (*harness, int64) {
	t.Helper()
	h := newHarness(t)
	h.env.Site = SiteInfo{Clusters: map[string]ClusterHints{"hpcone": {Slurm: rules.SlurmHints{
		Cost: &rules.Cost{Unit: "USD", PerCoreHour: 0.05, PerGPUHour: 2}}}}}
	id, _ := h.env.Store.CreateJob(context.Background(), store.Job{Name: "seg"})
	return h, id
}

// A job on a paid cluster shows its cost, and "Approve everything
// automatically" does not approve it.
func TestPaidJobShowsCostAndNeedsApproval(t *testing.T) {
	h, id := paidHarness(t)
	out, err := h.run(t, "draft_job", map[string]any{"job_id": id, "cluster": "hpcone",
		"spec": map[string]any{"name": "seg", "work_dir": "/home/alice/seg", "command": "python train.py",
			"cpus": 4, "gpus": 1, "time_minutes": 120}})
	if err != nil {
		t.Fatal(err)
	}
	// (4 cores x 0.05 + 1 GPU x 2) x 2 h = 4.40
	if !strings.Contains(out, "Cost: at most 4.40 USD") || !strings.Contains(out, "nothing is submitted until you approve") {
		t.Errorf("draft answer lacks the cost:\n%s", out)
	}
	sp, err := h.tools["submit_job"].Propose(mustJSON(map[string]any{"job_id": id}))
	if err != nil {
		t.Fatal(err)
	}
	if !sp.Paid || !strings.Contains(sp.Summary, "at most 4.40 USD") {
		t.Errorf("proposal %+v", sp)
	}
	next := &countApprover{}
	a := &agent.AutoApprover{Next: next, On: func() bool { return true }}
	if d, _ := a.Approve(context.Background(), sp); d.Auto || next.n != 1 {
		t.Errorf("a paid job was approved automatically: %+v, asked %d", d, next.n)
	}
}

type countApprover struct{ n int }

func (c *countApprover) Approve(context.Context, agent.Proposal) (agent.Decision, error) {
	c.n++
	return agent.Decision{}, nil
}

// A free cluster is not marked paid; a paid job without a time limit says that
// the cost is not known, and still asks.
func TestPaidJobWithoutTimeLimit(t *testing.T) {
	h, id := paidHarness(t)
	out, err := h.run(t, "draft_job", map[string]any{"job_id": id, "cluster": "hpcone",
		"spec": map[string]any{"name": "seg", "work_dir": "/home/alice/seg", "command": "python train.py"}})
	if err != nil || !strings.Contains(out, "Cost: not known") {
		t.Fatalf("%v\n%s", err, out)
	}
	if sp, _ := h.tools["submit_job"].Propose(mustJSON(map[string]any{"job_id": id})); !sp.Paid {
		t.Error("not marked paid")
	}
	h2 := newHarness(t)
	id2, _ := h2.env.Store.CreateJob(context.Background(), store.Job{Name: "seg"})
	if _, err := h2.run(t, "draft_job", map[string]any{"job_id": id2, "cluster": "hpcone",
		"spec": map[string]any{"name": "seg", "work_dir": "/home/alice/seg", "command": "python train.py"}}); err != nil {
		t.Fatal(err)
	}
	if sp, _ := h2.tools["submit_job"].Propose(mustJSON(map[string]any{"job_id": id2})); sp.Paid || strings.Contains(sp.Summary, "Cost:") {
		t.Errorf("free cluster: %+v", sp)
	}
}

func TestCostMax(t *testing.T) {
	c := rules.Cost{Unit: "SU", PerCoreHour: 1, PerGPUHour: 10, PerGBHour: 0.5}
	// 2 nodes x (8 cores + 1 GPU x 10 + 16 GB x 0.5) x 3 h = 156
	if got := c.Max(2, 8, 1, 16, 3*time.Hour); got != 156 {
		t.Errorf("Max = %v", got)
	}
	if got := c.Max(0, 0, 0, 0, time.Hour); got != 1 { // one node, one core
		t.Errorf("defaults = %v", got)
	}
}

// Resources left to the scheduler defaults give no estimate: "at most" would be a guess.
func TestCostLineUnsetResources(t *testing.T) {
	c := rules.Cost{Unit: "SU", PerCoreHour: 1, PerGBHour: 0.5}
	for name, spec := range map[string]backend.JobSpec{
		"no memory": {CPUs: 4, Time: time.Hour},
		"no cores":  {MemoryGB: 8, Time: time.Hour},
	} {
		if got := costLine(c, spec); !strings.Contains(got, "Cost: not known") || strings.Contains(got, "at most") {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := costLine(rules.Cost{Unit: "SU", PerCoreHour: 1}, backend.JobSpec{CPUs: 4, Time: time.Hour}); !strings.Contains(got, "at most 4.00 SU") {
		t.Errorf("memory is free: %q", got)
	}
}

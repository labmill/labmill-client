package app

import (
	"context"
	"strings"
	"testing"

	"labmill-client/internal/agent"
	"labmill-client/internal/rules"
	"labmill-client/internal/store"
)

// A job that runs in a purged scratch gets the warning when it is submitted.
func TestSubmitWarnsOnPurgedScratch(t *testing.T) {
	h := newHarness(t)
	h.env.Site = SiteInfo{Clusters: map[string]ClusterHints{"hpcone": {Slurm: rules.SlurmHints{
		GlobalScratch: &rules.GlobalScratch{Path: "/scratch/<user>", PurgeDays: 30}}}}}
	ctx := context.Background()
	id, _ := h.env.Store.CreateJob(ctx, store.Job{Name: "seg"})
	if _, err := h.run(t, "draft_job", map[string]any{"job_id": id, "cluster": "hpcone",
		"spec": map[string]any{"name": "seg", "work_dir": "/scratch/alice/seg", "command": "python train.py"}}); err != nil {
		t.Fatalf("draft_job: %v", err)
	}
	sp, err := h.tools["submit_job"].Propose(mustJSON(map[string]any{"job_id": id}))
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.tools["submit_job"].Run(ctx, mustJSON(map[string]any{"job_id": id}), agent.Decision{Approved: true, Proposal: sp})
	if err != nil || !strings.Contains(res, "purged after 30 days") {
		t.Errorf("submit = %q, %v", res, err)
	}
}

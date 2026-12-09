package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"labmill-client/internal/agent"
	"labmill-client/internal/rules"
	"labmill-client/internal/store"
)

func recurringJob(t *testing.T, h *harness) int64 {
	t.Helper()
	id, err := h.env.Store.CreateJob(context.Background(), store.Job{Name: "Nightly Report", Cluster: "hpcone", Backend: "slurm",
		Script: "#!/bin/bash\n#SBATCH --time=10\necho hi\n", RemoteDir: "/data/mygroup/job"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestValidCron(t *testing.T) {
	for _, ok := range []string{"30 2 * * 1", "0 */6 * * *", "15 3 1,15 * mon-fri", "@daily", "@weekly"} {
		if err := validCron(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "* * * * *", "@reboot", "0 2 * *", "0 2 * * * *", "0 2 * * $(x)", "0 2 * * 1; rm", "0 2 * * 1\n* * * * *"} {
		if err := validCron(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Add asks first and shows the script and the line; the login node gets one script on stdin; list needs no
// approval; remove asks again.
func TestRecurringJobAddListRemove(t *testing.T) {
	fr := &fakeRunner{allowStdin: true}
	h := remoteHarness(t, fr)
	id := recurringJob(t, h)
	in := map[string]any{"cluster": "hpcone", "action": "add", "job_id": id, "schedule": "30 2 * * 1"}
	p, err := h.tools["recurring_job"].Propose(mustJSON(in))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"30 2 * * 1 cd /data/mygroup/job && sbatch", "# labmill:nightly-report", "echo hi", "your own crontab"} {
		if !strings.Contains(p.Details, want) {
			t.Errorf("approval lacks %q:\n%s", want, p.Details)
		}
	}
	if p.Paid {
		t.Error("free cluster marked paid")
	}
	// An approval for another schedule does not carry over.
	in2 := map[string]any{"cluster": "hpcone", "action": "add", "job_id": id, "schedule": "0 3 * * *"}
	p2, _ := h.tools["recurring_job"].Propose(mustJSON(in2))
	if _, err := h.tools["recurring_job"].Run(context.Background(), mustJSON(in), agent.Decision{Approved: true, Proposal: p2}); err == nil {
		t.Error("ran with the approval of another request")
	}
	if len(fr.calls) != 0 {
		t.Fatalf("login node touched without approval: %v", fr.calls)
	}
	out, err := h.run(t, "recurring_job", in)
	if err != nil || !strings.Contains(out, "nightly-report is set") {
		t.Fatalf("%q %v", out, err)
	}
	if len(fr.stdins) != 1 || !strings.Contains(fr.stdins[0], "crontab -") || !strings.Contains(fr.stdins[0], "echo hi") {
		t.Fatalf("stdin %q", fr.stdins)
	}
	if _, err := h.tools["recurring_job"].Propose(mustJSON(map[string]any{"cluster": "hpcone", "action": "list"})); err != agent.ErrNoApproval {
		t.Errorf("list asks: %v", err)
	}
	if _, err := h.tools["recurring_job"].Propose(mustJSON(map[string]any{"cluster": "hpcone", "action": "remove", "name": "nightly-report"})); err != nil {
		t.Errorf("remove must ask: %v", err)
	}
	for _, bad := range []map[string]any{
		{"cluster": "hpcone", "action": "add", "job_id": id, "schedule": "* * * * *"},
		{"cluster": "second", "action": "add", "job_id": id, "schedule": "@daily"},
		{"cluster": "hpcone", "action": "remove", "name": "x; rm"},
		{"cluster": "hpcone", "action": "later"},
	} {
		if _, err := h.tools["recurring_job"].Propose(mustJSON(bad)); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

// A paid cluster never auto-approves a recurring job.
func TestRecurringJobPaidNeedsApproval(t *testing.T) {
	h := remoteHarness(t, &fakeRunner{allowStdin: true})
	h.env.Site = SiteInfo{Clusters: map[string]ClusterHints{"hpcone": {Slurm: rules.SlurmHints{Cost: &rules.Cost{Unit: "USD", PerCoreHour: 1}}}}}
	id := recurringJob(t, h)
	p, err := h.tools["recurring_job"].Propose(mustJSON(map[string]any{"cluster": "hpcone", "action": "add", "job_id": id, "schedule": "@weekly"}))
	if err != nil || !p.Paid {
		t.Fatalf("%+v %v", p, err)
	}
}

// The generated script runs under real bash with a fake crontab: it saves the job script, adds one line, keeps a
// backup, replaces its own line on a second add and leaves the user's other lines alone.
func TestRecurringScriptWithFakeCrontab(t *testing.T) {
	requireTools(t, "bash", "grep", "mkdir", "chmod", "cat")
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	tabFile := filepath.Join(home, "tab")
	fake := "#!/bin/bash\nif [ \"$1\" = -l ]; then cat " + tabFile + " 2>/dev/null || exit 1; else d=$(cat); printf '%s\n' \"$d\" > " + tabFile + "; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "crontab"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tabFile, []byte("5 5 * * * mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := remoteHarness(t, &fakeRunner{})
	id := recurringJob(t, h)
	run := func(in map[string]any) string {
		p, err := (&toolset{env: h.env}).recurringPlan(context.Background(), mustJSON(in))
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-s")
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":" + os.Getenv("PATH")}
		cmd.Stdin = strings.NewReader(p.script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("script failed: %v\n%s\n%s", err, out, p.script)
		}
		b, _ := os.ReadFile(tabFile)
		return string(b)
	}
	add := map[string]any{"cluster": "hpcone", "action": "add", "job_id": id, "schedule": "30 2 * * 1"}
	tab := run(add)
	if !strings.Contains(tab, "5 5 * * * mine\n") || strings.Count(tab, "# labmill:nightly-report") != 1 {
		t.Fatalf("crontab:\n%s", tab)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".labmill/recurring/nightly-report.sh")); err != nil || !strings.Contains(string(b), "echo hi") {
		t.Errorf("saved script: %q %v", b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".labmill/recurring/crontab.backup")); string(b) != "5 5 * * * mine\n" {
		t.Errorf("backup %q", b)
	}
	add["schedule"] = "0 4 * * *"
	if tab = run(add); strings.Count(tab, "# labmill:nightly-report") != 1 || !strings.Contains(tab, "0 4 * * * ") {
		t.Fatalf("second add:\n%s", tab)
	}
	if tab = run(map[string]any{"cluster": "hpcone", "action": "remove", "name": "nightly-report"}); tab != "5 5 * * * mine\n" {
		t.Fatalf("after remove:\n%s", tab)
	}
}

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
	for _, ok := range []string{"30 2 * * 1", "0 */6 * * *", "* * * * *", "@reboot", "0-59 * * * *", "15 3 1,15 * mon-fri", "@daily", "@weekly"} {
		if err := validCron(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "0 2 * *", "0 2 * * * *", "0 2 * * $(x)", "0 2 * * 1; rm", "0 2 * * 1\n* * * * *"} {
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
	requireTools(t, "bash", "grep", "mkdir", "chmod", "cat", "date", "tail", "hostname")
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	tabFile := filepath.Join(home, "tab")
	fake := "#!/bin/bash\nif [ \"$1\" = -l ]; then cat " + tabFile + " 2>/dev/null || { echo \"no crontab for u\" >&2; exit 1; }; else d=$(cat); printf '%s\\n' \"$d\" > " + tabFile + "; fi\n"
	for name, body := range map[string]string{"crontab": fake, "sbatch": "#!/bin/bash\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(tabFile, []byte("5 5 * * * mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := remoteHarness(t, &fakeRunner{})
	id := recurringJob(t, h)
	// try runs the script of a request as bash -s does and returns the crontab, the output and the error.
	try := func(in map[string]any) (string, string, error) {
		p, err := (&toolset{env: h.env}).recurringPlan(context.Background(), mustJSON(in))
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-s")
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":" + os.Getenv("PATH")}
		cmd.Stdin = strings.NewReader(p.script)
		out, err := cmd.CombinedOutput()
		b, _ := os.ReadFile(tabFile)
		return string(b), string(out), err
	}
	run := func(in map[string]any) string {
		tab, out, err := try(in)
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}
		return tab
	}
	add := map[string]any{"cluster": "hpcone", "action": "add", "job_id": id, "schedule": "30 2 * * 1"}
	tab := run(add)
	if !strings.Contains(tab, "5 5 * * * mine\n") || strings.Count(tab, "# labmill:nightly-report") != 1 {
		t.Fatalf("crontab:\n%s", tab)
	}
	// sbatch has its full path in the line: cron's PATH is short.
	if !strings.Contains(tab, "&& "+filepath.Join(bin, "sbatch")+` "$HOME/.labmill/recurring/nightly-report.sh" >> "$HOME/.labmill/recurring/nightly-report.log"`) {
		t.Errorf("line:\n%s", tab)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".labmill/recurring/nightly-report.sh")); err != nil || !strings.Contains(string(b), "echo hi") {
		t.Errorf("saved script: %q %v", b, err)
	}
	if m, _ := filepath.Glob(filepath.Join(home, ".labmill/recurring/crontab.backup.*")); len(m) != 1 {
		t.Errorf("backups %v", m)
	} else if b, _ := os.ReadFile(m[0]); string(b) != "5 5 * * * mine\n" {
		t.Errorf("backup %q", b)
	}
	// The same name again is refused and changes nothing.
	add["schedule"] = "0 4 * * *"
	if tab2, out, err := try(add); err == nil || tab2 != tab || !strings.Contains(out, "already exists") {
		t.Fatalf("second add: %v %q\n%s", err, out, tab2)
	}
	if _, out, err := try(map[string]any{"cluster": "hpcone", "action": "list"}); err != nil || !strings.Contains(out, "# labmill:nightly-report") {
		t.Errorf("list: %v %q", err, out)
	}
	// Removing a name that is not there fails, and says so.
	if tab2, out, err := try(map[string]any{"cluster": "hpcone", "action": "remove", "name": "nightly-reports"}); err == nil || tab2 != tab || !strings.Contains(out, "no recurring job named") {
		t.Fatalf("remove of a wrong name: %v %q", err, out)
	}
	if tab = run(map[string]any{"cluster": "hpcone", "action": "remove", "name": "nightly-report"}); tab != "5 5 * * * mine\n" {
		t.Fatalf("after remove:\n%s", tab)
	}
	// A crontab that can't be read stops the script before anything is written; no crontab at all is fine.
	if err := os.WriteFile(filepath.Join(bin, "crontab"), []byte("#!/bin/bash\necho boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if tab2, out, err := try(add); err == nil || tab2 != tab || !strings.Contains(out, "cannot read the crontab") {
		t.Fatalf("unreadable crontab: %v %q", err, out)
	}
	if err := os.WriteFile(filepath.Join(bin, "crontab"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tabFile, tabFile+".old"); err != nil {
		t.Fatal(err)
	}
	if tab = run(add); strings.Count(tab, "# labmill:nightly-report") != 1 {
		t.Fatalf("no crontab before:\n%s", tab)
	}
}

func TestRunsPerDayAndFrequent(t *testing.T) {
	for s, want := range map[string]int{"30 2 * * 1": 1, "0 */6 * * *": 4, "*/5 * * * *": 288, "0/1 * * * *": 1440, "5/10 * * * *": 144, "* * * * *": 1440, "0-59 * * * *": 1440, "0,30 8-17 * * *": 20, "@hourly": 24, "@daily": 1, "@reboot": 0, "x y * * *": 0} {
		if got := runsPerDay(s); got != want {
			t.Errorf("%q: %d, want %d", s, got, want)
		}
	}
	h := remoteHarness(t, &fakeRunner{})
	id := recurringJob(t, h)
	for s, frequent := range map[string]bool{"*/1 * * * *": true, "0/1 * * * *": true, "x y * * *": true, "@reboot": true, "@hourly": false, "0 2 * * *": false} {
		p, err := h.tools["recurring_job"].Propose(mustJSON(map[string]any{"cluster": "hpcone", "action": "add", "job_id": id, "schedule": s}))
		if err != nil || p.Paid != frequent {
			t.Errorf("%q: paid %v, want %v (%v)", s, p.Paid, frequent, err)
		}
		if frequent && !strings.Contains(p.Details, "This is often") && s != "@reboot" {
			t.Errorf("%q: no warning:\n%s", s, p.Details)
		}
	}
}

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"labmill-client/internal/agent"
	"labmill-client/internal/backend"
)

// recurring_job (49 c): a recurring job is one line in the user's own crontab on the login node, never a
// server timer. The approved script is kept in ~/.labmill/recurring/<name>.sh; the cron line runs sbatch on it
// and appends the output to <name>.log. Adding and removing show the exact script and line first; listing is
// read-only. Labmill refuses no schedule on the cluster: a frequent one is shown with its runs per day and is
// never approved automatically.

const (
	recurringDir     = "$HOME/.labmill/recurring"
	recurringMarker  = "# labmill:"
	recurringTimeout = 60 * time.Second
	// frequentPerDay is the number of runs a day above which the approval is never automatic.
	frequentPerDay = 24
)

var (
	recurringNameRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	cronFieldRE      = regexp.MustCompile(`^[0-9*/,A-Za-z-]+$`)
	cronNamedRE      = regexp.MustCompile(`^@(reboot|hourly|daily|weekly|monthly|yearly|annually)$`)
	errRecurringTool = errors.New("Recurring jobs aren't available right now.")
)

type recurringInput struct {
	Cluster  string `json:"cluster"`
	Action   string `json:"action"` // add, remove or list
	JobID    int64  `json:"job_id"`
	Name     string `json:"name"`
	Schedule string `json:"schedule"`
}

// recurringPlan is a validated request: what runs on the login node and what the user is shown.
type recurringPlan struct {
	in       recurringInput
	script   string // stdin of bash -s
	line     string // the cron line (add)
	body     string // the job script (add)
	cost     string // the cost line of the job's plan, on a paid cluster
	perDay   int    // runs a day at most; 0 when not known
	reboot   bool
	frequent bool
}

// validCron accepts five fields of digits, names, '*', '/', ',' and '-', or @reboot, @hourly, @daily, @weekly,
// @monthly, @yearly. It checks the characters only: it is a guard against shell and cron injection, not a limit.
func validCron(s string) error {
	s = strings.TrimSpace(s)
	if cronNamedRE.MatchString(s) {
		return nil
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return errors.New("The schedule must be five cron fields (minute hour day month weekday), for example \"30 2 * * 1\", or @daily, @weekly, @monthly.")
	}
	for _, x := range f {
		if !cronFieldRE.MatchString(x) {
			return fmt.Errorf("The schedule field %q is not valid cron.", sanitize(x))
		}
	}
	return nil
}

// cronCount is how many values a minute or hour field of at most max+1 values selects; ok is false when it can't
// be read.
func cronCount(field string, max int) (int, bool) {
	seen := map[int]bool{}
	for _, part := range strings.Split(field, ",") {
		rng, step := part, 1
		r, s, found := strings.Cut(part, "/")
		if found {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 {
				return 0, false
			}
			rng, step = r, n
		}
		lo, hi := 0, max
		if rng != "*" {
			a, b, isRange := strings.Cut(rng, "-")
			x, err := strconv.Atoi(a)
			if err != nil {
				return 0, false
			}
			lo, hi = x, x
			if found && !isRange {
				hi = max // cron reads N/step as N-max/step
			}
			if isRange {
				if hi, err = strconv.Atoi(b); err != nil {
					return 0, false
				}
			}
		}
		if lo < 0 || hi > max || lo > hi {
			return 0, false
		}
		for v := lo; v <= hi; v += step {
			seen[v] = true
		}
	}
	return len(seen), len(seen) > 0
}

// runsPerDay is an upper bound of the runs a day (day, month and weekday fields are ignored); 0 when not known.
func runsPerDay(s string) int {
	s = strings.TrimSpace(s)
	switch s {
	case "@hourly":
		return 24
	case "@daily", "@weekly", "@monthly", "@yearly", "@annually":
		return 1
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return 0
	}
	m, ok1 := cronCount(f[0], 59)
	h, ok2 := cronCount(f[1], 23)
	if !ok1 || !ok2 {
		return 0
	}
	return m * h
}

func (t *toolset) recurringPlan(ctx context.Context, input json.RawMessage) (recurringPlan, error) {
	var in recurringInput
	if err := decode(input, &in); err != nil {
		return recurringPlan{}, err
	}
	if _, err := t.cluster(in.Cluster); err != nil {
		return recurringPlan{}, err
	}
	p := recurringPlan{in: in}
	switch in.Action {
	case "list":
		p.script = "echo \"login node: $(hostname -f 2>/dev/null || hostname)\"\n" +
			"crontab -l 2>/dev/null | grep -e ' " + recurringMarker + "' || true\n" +
			"for f in \"" + recurringDir + "\"/*.log; do [ -f \"$f\" ] && echo \"last output of $(basename \"$f\" .log): $(tail -n 1 \"$f\")\"; done 2>/dev/null || true\n"
		return p, nil
	case "remove":
		if !recurringNameRE.MatchString(in.Name) {
			return p, errors.New("name must be the name of a recurring job (lowercase letters, digits and '-'); use action list to see them.")
		}
		p.script = "set -e\n" + recurringRead() + cronHas(in.Name, true) + cronEdit(in.Name, "") +
			"echo \"Removed from the crontab of $(hostname -f 2>/dev/null || hostname). The saved script ~/.labmill/recurring/" + in.Name + ".sh stays.\"\n"
		return p, nil
	case "add":
	default:
		return p, errors.New("action must be add, remove or list.")
	}
	j, err := t.job(ctx, in.JobID)
	if err != nil {
		return p, err
	}
	if j.Backend != "slurm" || !strings.EqualFold(j.Cluster, in.Cluster) {
		return p, fmt.Errorf("Job %d (%s) is not a Slurm job on %s.", j.ID, j.Name, sanitize(in.Cluster))
	}
	if strings.TrimSpace(j.Script) == "" {
		return p, fmt.Errorf("Job %d (%s) has no saved script.", j.ID, j.Name)
	}
	if err := validCron(in.Schedule); err != nil {
		return p, err
	}
	name := in.Name
	if name == "" {
		name = slugify(j.Name)
	}
	if !recurringNameRE.MatchString(name) {
		return p, errors.New("name must be lowercase letters, digits and '-', at most 40 characters.")
	}
	if strings.ContainsAny(j.RemoteDir, "%\n\r\x00") {
		return p, errors.New("The job folder has a character that cron can't carry (% or a line break).")
	}
	const end = "LABMILL_SCRIPT_END"
	if strings.Contains(j.Script, end) {
		return p, errors.New("The script contains a reserved word and can't be saved for cron.")
	}
	in.Name = name
	file := recurringDir + "/" + name + ".sh"
	dir := "\"$HOME\""
	if j.RemoteDir != "" {
		dir = backend.Quote([]string{j.RemoteDir})
	}
	// "&& sbatch " is replaced by the full path of sbatch on the login node when the line is written: cron's PATH is short.
	prefix := "" // set below with the schedule
	rest := " \"" + file + "\" >> \"" + recurringDir + "/" + name + ".log\" 2>&1 " + recurringMarker + name
	sched := strings.TrimSpace(in.Schedule)
	p.in, p.body = in, strings.ReplaceAll(j.Script, "\r\n", "\n")
	prefix = sched + " cd " + dir + " && "
	p.line = prefix + "sbatch" + rest // as shown; the script puts the full path of sbatch in
	p.perDay = runsPerDay(sched)
	p.reboot = sched == "@reboot"
	p.frequent = p.perDay == 0 || p.perDay > frequentPerDay || p.reboot // an unknown count is never automatic
	if pl, ok := t.jobPlan(ctx, j.ID); ok && pl.Paid {
		p.cost = pl.Cost
	}
	if !strings.HasSuffix(p.body, "\n") {
		p.body += "\n"
	}
	p.script = "set -e\nsb=$(command -v sbatch) || { echo 'sbatch is not on the PATH of this login node' >&2; exit 4; }\n" +
		recurringRead() + cronHas(name, false) +
		"cat > \"" + file + "\" <<'" + end + "'\n" + p.body + end + "\n" +
		"chmod 700 \"" + file + "\"\n" +
		"line=" + backend.Quote([]string{prefix}) + "\"$sb\"" + backend.Quote([]string{rest}) + "\n" +
		cronEdit(name, "$line") +
		"echo \"Set on login node $(hostname -f 2>/dev/null || hostname).\"\n"
	return p, nil
}

// recurringRead reads the crontab into $cur once (no crontab is empty; any other failure stops the script before it
// changes anything) and keeps a copy of it in a file of its own per edit.
func recurringRead() string {
	return "mkdir -p \"" + recurringDir + "\"\n" +
		"cur=$(crontab -l 2>&1) || case \"$cur\" in *\"no crontab\"*) cur= ;; *) echo \"cannot read the crontab: $cur\" >&2; exit 5 ;; esac\n" +
		"[ -z \"$cur\" ] || printf '%s\\n' \"$cur\" > \"" + recurringDir + "/crontab.backup.$(date +%Y%m%d-%H%M%S)\"\n"
}

// cronHas stops the script (exit 3) when the entry name is there and must not be (add), or is not there and must be
// (remove).
func cronHas(name string, want bool) string {
	n := "$(printf '%s\n' \"$cur\" | grep -c -e ' " + recurringMarker + name + "$' || true)"
	if want {
		return "if [ \"" + n + "\" = 0 ]; then echo \"no recurring job named " + name + " in the crontab of $(hostname -f 2>/dev/null || hostname); it may be on another login node (use list)\" >&2; exit 3; fi\n"
	}
	return "if [ \"" + n + "\" != 0 ]; then echo \"a recurring job named " + name + " already exists on this login node; remove it first or choose another name\" >&2; exit 3; fi\n"
}

// cronEdit drops the entry named name from the crontab and adds line (a shell word such as "$line"; not when empty).
func cronEdit(name, line string) string {
	s := "{ printf '%s\n' \"$cur\" | grep -v -e ' " + recurringMarker + name + "$' || true\n"
	if line != "" {
		s += "printf '%s\\n' \"" + line + "\"\n"
	}
	return s + "} | crontab -\n"
}

func slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.TrimRight(b.String(), "-")
	if len(out) > 40 {
		out = strings.TrimRight(out[:40], "-")
	}
	return out
}

func (p recurringPlan) proposal(t *toolset) agent.Proposal {
	c := sanitize(p.in.Cluster)
	var b strings.Builder
	fmt.Fprintf(&b, "Where: a login node of %s. This changes your own crontab there (a crontab belongs to one login node); nothing runs on a Labmill server.\n", c)
	if p.in.Action == "remove" {
		fmt.Fprintf(&b, "Removes the crontab line marked %q. The old crontab is saved in ~/.labmill/recurring/crontab.backup.<date>.\n", recurringMarker+p.in.Name)
		return agent.Proposal{Tool: "recurring_job", Summary: fmt.Sprintf("Stop recurring job %s on %s", p.in.Name, c), Details: b.String()}
	}
	fmt.Fprintf(&b, "Schedule: %s\n", sanitize(p.in.Schedule))
	switch {
	case p.reboot:
		b.WriteString("It runs each time the login node starts.\n")
	case p.perDay > 0:
		fmt.Fprintf(&b, "It runs up to %d time(s) a day.\n", p.perDay)
	}
	if p.frequent {
		b.WriteString("This is often: each run submits a new job. Check that this is what you want.\n")
	}
	if p.cost != "" {
		fmt.Fprintf(&b, "%s\nThat is the cost of each run.\n", sanitize(p.cost))
	}
	fmt.Fprintf(&b, "Cron line (sbatch gets its full path on the login node), exactly:\n%s\n\n", sanitize(p.line))
	fmt.Fprintf(&b, "The script saved as ~/.labmill/recurring/%s.sh and submitted on each run, in full:\n%s\n--- end of script ---\n", p.in.Name, approvalScript(p.body))
	b.WriteString("Each run submits a new job from this script with no further question to you, in the folder of the job, so each run can overwrite the output of the one before unless the script names its files with %j or a date. sbatch's own messages go to ~/.labmill/recurring/" + p.in.Name + ".log. A name already in use is refused. The old crontab is saved in ~/.labmill/recurring/crontab.backup.<date>.\n")
	return agent.Proposal{Tool: "recurring_job", Summary: fmt.Sprintf("Run job %s on %s on a schedule (%s)", p.in.Name, c, sanitize(p.in.Schedule)), Details: b.String(),
		Paid: t.paidCluster(p.in.Cluster) || p.frequent} // never approved automatically
}

// paidCluster says whether the cluster charges for jobs, by the site's cost rule.
func (t *toolset) paidCluster(cluster string) bool { return t.env.Site.SlurmFor(cluster).Cost != nil }

func (t *toolset) recurringJob() agent.Tool {
	return agent.Tool{
		Name: "recurring_job",
		Description: "Run a job again and again on a schedule: a line in the user's own crontab on the cluster's login node (never a server timer; a crontab belongs to one login node). " +
			"action add: job_id of a submitted Slurm job (its saved script is reused, in the job's folder), schedule as five cron fields or @daily/@weekly/@monthly, optional name (a name in use is refused). " +
			"action list: shows the recurring jobs and the last output of each, no approval. action remove: name. add and remove show the exact script and cron line and the user must approve; a frequent schedule (over 24 runs a day) and a cluster that charges for jobs are never approved automatically.",
		Schema: objSchema(map[string]any{
			"cluster":  strProp("cluster name from list_clusters"),
			"action":   strProp("add, remove or list"),
			"job_id":   intProp("add: the job whose script is reused"),
			"name":     strProp("lowercase letters, digits and '-'; add: default from the job name; remove: the name to stop"),
			"schedule": strProp("add: five cron fields, e.g. \"30 2 * * 1\", or @daily, @weekly, @monthly"),
		}, "cluster", "action"),
		NeedsApproval: true,
		Propose: func(input json.RawMessage) (agent.Proposal, error) {
			p, err := t.recurringPlan(context.Background(), input)
			if err != nil {
				return agent.Proposal{}, err
			}
			if p.in.Action == "list" {
				return agent.Proposal{}, agent.ErrNoApproval
			}
			return p.proposal(t), nil
		},
		Run: func(ctx context.Context, input json.RawMessage, d agent.Decision) (string, error) {
			p, err := t.recurringPlan(ctx, input)
			if err != nil {
				return "", err
			}
			if p.in.Action != "list" {
				if err := sameAsApproved(p.proposal(t), d.Proposal); err != nil {
					return "", err
				}
			}
			if t.env.LoginRunner == nil {
				return "", errRecurringTool
			}
			c, _ := t.cluster(p.in.Cluster)
			r, err := t.env.LoginRunner(ctx, c)
			if err != nil {
				return "", fmt.Errorf("I couldn't connect to %s: %w", c.Name, err)
			}
			cctx, cancel := context.WithTimeout(ctx, recurringTimeout)
			defer cancel()
			res, err := r.Run(cctx, []string{"timeout", "60", "bash", "-s"}, strings.NewReader(p.script))
			if err != nil {
				return "", fmt.Errorf("The crontab on %s was not changed as far as I know: %w", c.Name, err)
			}
			if res.ExitCode != 0 {
				return "", fmt.Errorf("The crontab on %s was not changed (exit %d): %s", c.Name, res.ExitCode, sanitizeLines(strings.TrimSpace(res.Stderr)))
			}
			out := strings.TrimSpace(sanitizeLines(res.Stdout))
			switch p.in.Action {
			case "add":
				return fmt.Sprintf("Recurring job %s is set on %s: %s. Each run submits the saved script as a new job. %s", p.in.Name, c.Name, sanitize(p.in.Schedule), out), nil
			case "remove":
				return fmt.Sprintf("Recurring job %s on %s: %s", p.in.Name, c.Name, out), nil
			}
			return "Recurring jobs on " + c.Name + " (cron line, then the Labmill name after # labmill:):\n" + out, nil
		},
	}
}

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"labmill-client/internal/agent"
	"labmill-client/internal/backend"
)

// recurring_job (49 c): a recurring job is one line in the user's own crontab on the login node, never a
// server timer. The approved script is kept in ~/.labmill/recurring/<name>.sh; the cron line runs sbatch on it.
// Adding and removing show the exact script and line first; listing is read-only.

const (
	recurringDir     = "$HOME/.labmill/recurring"
	recurringMarker  = "# labmill:"
	recurringTimeout = 60 * time.Second
)

var (
	recurringNameRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	cronFieldRE      = regexp.MustCompile(`^[0-9*/,A-Za-z-]+$`)
	cronNamedRE      = regexp.MustCompile(`^@(hourly|daily|weekly|monthly|yearly|annually)$`)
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
	in     recurringInput
	script string // stdin of bash -s; "" for list
	line   string // the cron line (add)
	body   string // the job script (add)
	dir    string
}

// validCron accepts five fields of digits, names, '*', '/', ',' and '-', or one of @hourly, @daily, @weekly,
// @monthly, @yearly. @reboot and everything else is refused: the entry must run on a clock the user can read.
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
	if f[0] == "*" {
		return errors.New("A job every minute is refused: choose a minute (for example \"0 * * * *\" for every hour).")
	}
	return nil
}

func (t *toolset) recurringPlan(ctx context.Context, input json.RawMessage) (recurringPlan, error) {
	var in recurringInput
	if err := decode(input, &in); err != nil {
		return recurringPlan{}, err
	}
	if _, err := t.cluster(in.Cluster); err != nil {
		return recurringPlan{}, err
	}
	p := recurringPlan{in: in, dir: recurringDir}
	switch in.Action {
	case "list":
		p.script = "crontab -l 2>/dev/null | grep -e ' " + recurringMarker + "' || true\n"
		return p, nil
	case "remove":
		if !recurringNameRE.MatchString(in.Name) {
			return p, errors.New("name must be the name of a recurring job (lowercase letters, digits and '-'); use action list to see them.")
		}
		p.script = recurringBackup() + cronEdit(in.Name, "") +
			"rm_note='The saved script ~/.labmill/recurring/" + in.Name + ".sh stays; delete it yourself if you no longer need it.'\necho \"$rm_note\"\n"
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
	run := "sbatch " + `"` + file + `"` + " >/dev/null 2>&1"
	if j.RemoteDir != "" {
		run = "cd " + backend.Quote([]string{j.RemoteDir}) + " && " + run
	}
	p.in, p.body = in, strings.ReplaceAll(j.Script, "\r\n", "\n")
	p.line = strings.TrimSpace(in.Schedule) + " " + run + " " + recurringMarker + name
	if !strings.HasSuffix(p.body, "\n") {
		p.body += "\n"
	}
	p.script = "set -e\nmkdir -p \"" + recurringDir + "\"\n" +
		"cat > \"" + file + "\" <<'" + end + "'\n" + p.body + end + "\n" +
		"chmod 700 \"" + file + "\"\n" + recurringBackup() + cronEdit(name, p.line)
	return p, nil
}

// recurringBackup keeps the crontab as it was, so an edit can be undone by hand.
func recurringBackup() string {
	return "mkdir -p \"" + recurringDir + "\"\ncrontab -l > \"" + recurringDir + "/crontab.backup\" 2>/dev/null || true\n"
}

// cronEdit drops the entry named name from the crontab and adds line (when not empty).
func cronEdit(name, line string) string {
	s := "{ crontab -l 2>/dev/null | grep -v -e ' " + recurringMarker + name + "$' || true\n"
	if line != "" {
		s += "cat <<'LABMILL_CRON_END'\n" + line + "\nLABMILL_CRON_END\n"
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
	fmt.Fprintf(&b, "Where: the login node of %s. This changes your own crontab there; nothing runs on a Labmill server.\n", c)
	if p.in.Action == "remove" {
		fmt.Fprintf(&b, "Removes the crontab line marked %q. The old crontab is kept in ~/.labmill/recurring/crontab.backup.\n", recurringMarker+p.in.Name)
		return agent.Proposal{Tool: "recurring_job", Summary: fmt.Sprintf("Stop recurring job %s on %s", p.in.Name, c), Details: b.String()}
	}
	fmt.Fprintf(&b, "Schedule: %s\nCron line, exactly:\n%s\n\n", sanitize(p.in.Schedule), sanitize(p.line))
	fmt.Fprintf(&b, "The script saved as ~/.labmill/recurring/%s.sh and submitted on each run, in full:\n%s\n--- end of script ---\n", p.in.Name, approvalScript(p.body))
	b.WriteString("Each run submits a new job from this script with no further question to you. Remove it later with this tool (action remove). The old crontab is kept in ~/.labmill/recurring/crontab.backup.\n")
	return agent.Proposal{Tool: "recurring_job", Summary: fmt.Sprintf("Run job %s on %s on a schedule (%s)", p.in.Name, c, sanitize(p.in.Schedule)), Details: b.String(), Paid: t.paidCluster(p.in.Cluster)}
}

// paidCluster says whether the cluster charges for jobs, by the site's cost rule.
func (t *toolset) paidCluster(cluster string) bool { return t.env.Site.SlurmFor(cluster).Cost != nil }

func (t *toolset) recurringJob() agent.Tool {
	return agent.Tool{
		Name: "recurring_job",
		Description: "Run a job again and again on a schedule: a line in the user's own crontab on the cluster's login node (never a server timer). " +
			"action add: job_id of a submitted Slurm job (its saved script is reused), schedule as five cron fields or @daily/@weekly/@monthly (not every minute), optional name. " +
			"action list: shows the recurring jobs, no approval. action remove: name. add and remove show the exact script and cron line, and the user must approve; on a cluster that charges for jobs the approval is never automatic.",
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
				return "", fmt.Errorf("The crontab edit on %s failed (exit %d): %s", c.Name, res.ExitCode, sanitizeLines(strings.TrimSpace(res.Stderr)))
			}
			switch p.in.Action {
			case "add":
				return fmt.Sprintf("Recurring job %s is set on %s: %s. Each run submits the saved script as a new job.", p.in.Name, c.Name, sanitize(p.in.Schedule)), nil
			case "remove":
				return fmt.Sprintf("Recurring job %s is removed from the crontab on %s. %s", p.in.Name, c.Name, strings.TrimSpace(sanitizeLines(res.Stdout))), nil
			}
			out := strings.TrimSpace(sanitizeLines(res.Stdout))
			if out == "" {
				return "No recurring jobs on " + c.Name + ".", nil
			}
			return "Recurring jobs on " + c.Name + " (cron line, then the Labmill name after # labmill:):\n" + out, nil
		},
	}
}

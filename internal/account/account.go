// Package account links the client to the user's Labmill account
// (app.labmill.org) with a program token, and sends the records of jobs
// (upload.go) and the problems a session saw (problems.go) to it. Nothing is
// sent while no token is saved. What is sent: docs/privacy.md (Notice).
//
// The token is a secret. It is kept in account.json next to clusters.yaml,
// mode 0600, written atomically (the client keeps no other secret on disk and
// uses no OS key store). It is never logged, shown, or sent anywhere but the
// account's API in the Authorization header.
package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"labmill-client/internal/config"
	"labmill-client/internal/textsafe"
)

// Notice is shown once, when the user connects an account (labmill login,
// Settings > Labmill account): what the client sends.
const Notice = "Labmill sends the job script, the job output, condensed (start, end and error lines), and error reports to your Labmill account so you and your RSE team can help; mark a job private to send only the scheduler facts."

// FirstLinkNotice is shown before the first link completes: the jobs that are sent.
const FirstLinkNotice = "When you connect for the first time, Labmill sends the jobs that ended in the last 24 hours, and then every new job. Jobs that ended earlier stay on your computer."

// DefaultURL is the Labmill web app; LABMILL_ACCOUNT_URL overrides it (tests, staging).
const DefaultURL = "https://app.labmill.org"

// tokenPrefix starts every program token (Settings > Program tokens in the web app).
const tokenPrefix = "lmt_"

// Link is the saved account link.
type Link struct {
	URL       string    `json:"url"`
	Token     string    `json:"token"`
	LinkedAt  time.Time `json:"linked_at"`            // jobs that ended before this are not sent (24 h earlier on the first link)
	FirstLink bool      `json:"first_link,omitempty"` // set by a login: the 24 h grace may apply. Old files have none.
}

// Me is the answer of GET /api/me.
type Me struct {
	PersonID    string `json:"person_id"`
	Role        string `json:"role"`
	DisplayName string `json:"display_name"`
	// Contributes is false for a fully private account (contribution off):
	// then the client sends only the scheduler's facts. nil (an older
	// server) counts as false.
	Contributes *bool `json:"contributes,omitempty"`
	// Tenants are the teams the person belongs to (ask_rse picks one).
	Tenants []Tenant `json:"tenants,omitempty"`
}

// ErrNotLinked means no token is saved.
var ErrNotLinked = errors.New("this computer is not connected to a Labmill account (run: labmill login)")

// ErrRejected means the API refused the token (revoked, expired or wrong).
var ErrRejected = errors.New("the Labmill account did not accept the token: make a new program token and connect again")

// ErrUnverified means the API refused the request because the institution email of the account is not verified.
// The token is good: queued reports wait until the user verifies.
var ErrUnverified = errors.New("the Labmill account is a guest account: verify your institution email in the Labmill account, then reports and events are sent (they stay queued)")

// ErrUnknownCluster is why a report waits when the account has no system for the cluster (the report stays queued).
var ErrUnknownCluster = errors.New("your cluster is new to Labmill")

const reasonUnverified = "institution_email_unverified"

// Path is account.json next to clusters.yaml.
func Path() (string, error) {
	cfg, err := config.DefaultPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(cfg), "account.json"), nil
}

// BaseURL is LABMILL_ACCOUNT_URL, else DefaultURL, checked by CheckURL.
func BaseURL() (string, error) {
	u := strings.TrimRight(strings.TrimSpace(os.Getenv("LABMILL_ACCOUNT_URL")), "/")
	if u == "" {
		u = DefaultURL
	}
	return u, CheckURL(u)
}

// CheckURL accepts an absolute https URL, or plain http for a loopback host
// only (as the broker does), so the token never travels in clear text.
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("account URL %q must be an absolute https URL", raw)
	}
	if u.Scheme == "http" {
		h := u.Hostname()
		ip := net.ParseIP(h)
		if h != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("account URL %q uses plain http; https is required except for loopback hosts", raw)
		}
	}
	return nil
}

// CheckToken checks the form of a pasted token (not whether it is valid).
func CheckToken(tok string) error {
	if !strings.HasPrefix(tok, tokenPrefix) || len(tok) >= 100 || len(tok) < len(tokenPrefix)+16 {
		return errors.New("that is not a Labmill program token (it starts with lmt_); copy it again from Settings > Program tokens at app.labmill.org")
	}
	for _, r := range tok {
		if r <= ' ' || r > '~' {
			return errors.New("the token has spaces or other characters a token can't have; copy it again")
		}
	}
	return nil
}

// Load reads the link at path. ok is false when there is none.
func Load(path string) (l Link, ok bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Link{}, false, nil
	}
	if err != nil {
		return Link{}, false, err
	}
	if err := json.Unmarshal(b, &l); err != nil || CheckToken(l.Token) != nil || CheckURL(l.URL) != nil {
		return Link{}, false, fmt.Errorf("%s is damaged; run labmill logout and labmill login again", path)
	}
	return l, true, nil
}

// Save writes l to path (atomic, mode 0600, folder 0700).
func Save(path string, l Link) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return config.WriteFile(path, b)
}

// Remove deletes the link (logout). No link is not an error.
func Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Client calls the account's API with the token.
type Client struct {
	URL   string
	Token string
	HTTP  *http.Client // nil: a client with a 30 s timeout
}

// StatusError is an answer other than success. Code 0 means no answer (network).
type StatusError struct {
	Code int
	Text string
}

func (e *StatusError) Error() string {
	if e.unverified() {
		return ErrUnverified.Error()
	}
	if e.Code == http.StatusUnauthorized || e.Code == http.StatusForbidden {
		return ErrRejected.Error()
	}
	if e.Code >= 500 {
		return fmt.Sprintf("the Labmill account has a problem (%d). Try again later; if it stays, tell your RSE or Labmill support", e.Code)
	}
	if t := plainText(e.Text); t != "" {
		return fmt.Sprintf("the Labmill account refused this (%d): %s", e.Code, t)
	}
	return fmt.Sprintf("the Labmill account refused this (%d)", e.Code)
}

// plainText is the message of an error answer: the "error" or "message" field of a JSON body, else the body
// itself unless it is a web page. A first-time user must not see raw JSON or HTML.
func plainText(s string) string {
	var j struct{ Error, Message string }
	if json.Unmarshal([]byte(s), &j) == nil {
		s = j.Error
		if s == "" {
			s = j.Message
		}
	}
	s = oneLine(s, 200)
	if strings.HasPrefix(s, "<") || strings.HasPrefix(s, "{") {
		return ""
	}
	return s
}

// unverified is true for the guest 403: the JSON body has reason "institution_email_unverified".
func (e *StatusError) unverified() bool {
	var j struct{ Reason string }
	return e.Code == http.StatusForbidden && json.Unmarshal([]byte(e.Text), &j) == nil && j.Reason == reasonUnverified
}

// Is makes errors.Is(err, ErrRejected) true for 401 and 403, except the guest 403 (ErrUnverified).
func (e *StatusError) Is(target error) bool {
	if target == ErrUnverified {
		return e.unverified()
	}
	if e.unverified() {
		return false
	}
	return target == ErrRejected && (e.Code == http.StatusUnauthorized || e.Code == http.StatusForbidden)
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	// No redirects: a redirect could carry the token to another host.
	cl := *hc
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := cl.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL is not secret, but keep the message short
		}
		return fmt.Errorf("can't reach the Labmill account: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &StatusError{Code: resp.StatusCode, Text: strings.TrimSpace(string(b))}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// Whoami calls GET /api/me.
func (c *Client) Whoami(ctx context.Context) (Me, error) {
	var me Me
	err := c.do(ctx, http.MethodGet, "/api/me", nil, &me)
	// Shown in both front ends: no control sequences, one line.
	me.DisplayName = oneLine(me.DisplayName, 100)
	me.PersonID = oneLine(me.PersonID, 100)
	return me, err
}

// System is one entry of GET /api/systems.
type System struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Institution string `json:"institution"`
	// AccountRequest is how a person asks for an account there; nil when the server has none.
	AccountRequest *AccountRequest `json:"account_request,omitempty"`
}

// Institution is one answer of GET /api/institutions (universities and research centres first).
type Institution struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Country string `json:"country"`
	City    string `json:"city"`
	Domain  string `json:"domain"`
}

// Institutions searches institutions by name (signed in only). q needs 2 characters or more.
func (c *Client) Institutions(ctx context.Context, q string) ([]Institution, error) {
	out := []Institution{}
	err := c.do(ctx, http.MethodGet, "/api/institutions?limit=20&q="+url.QueryEscape(q), nil, &out)
	return out, err
}

// Systems calls GET /api/systems?q= (a public route; the token is sent anyway).
func (c *Client) Systems(ctx context.Context, q string) ([]System, error) {
	var out []System
	err := c.do(ctx, http.MethodGet, "/api/systems?q="+url.QueryEscape(q), nil, &out)
	return out, err
}

// SystemRef is what the client knows of a cluster: its login host (the ssh
// HostName), its name and the site domain. Empty fields are left out.
type SystemRef struct {
	Host, Name, Domain string
}

// Resolve calls GET /api/systems/resolve. A 404 (no match, or a server
// without the route) and a 409 (more than one match) come back as
// *StatusError.
func (c *Client) Resolve(ctx context.Context, ref SystemRef) (System, error) {
	q := url.Values{}
	for k, v := range map[string]string{"host": ref.Host, "name": ref.Name, "domain": ref.Domain} {
		if v != "" {
			q.Set(k, v)
		}
	}
	var out System
	err := c.do(ctx, http.MethodGet, "/api/systems/resolve?"+q.Encode(), nil, &out)
	return out, err
}

// SendJob calls POST /api/jobs with one report.
func (c *Client) SendJob(ctx context.Context, j JobIn) error {
	return c.do(ctx, http.MethodPost, "/api/jobs", j, nil)
}

// SendEvents calls POST /api/client-events with up to 50 problem reports.
func (c *Client) SendEvents(ctx context.Context, evs []ClientEvent) error {
	return c.do(ctx, http.MethodPost, "/api/client-events", map[string]any{"events": evs}, nil)
}

// Login checks tok with the API and saves the link at path. It returns who the token belongs to.
func Login(ctx context.Context, path, baseURL, tok string, hc *http.Client, now time.Time) (Me, error) {
	tok = strings.TrimSpace(tok)
	if err := CheckToken(tok); err != nil {
		return Me{}, err
	}
	if err := CheckURL(baseURL); err != nil {
		return Me{}, err
	}
	me, err := (&Client{URL: baseURL, Token: tok, HTTP: hc}).Whoami(ctx)
	if err != nil {
		return Me{}, err
	}
	return me, Save(path, Link{URL: baseURL, Token: tok, LinkedAt: now.UTC(), FirstLink: true})
}

// Whoami loads the link at path and asks the API who it belongs to.
func Whoami(ctx context.Context, path string, hc *http.Client) (Me, Link, error) {
	l, ok, err := Load(path)
	if err != nil {
		return Me{}, Link{}, err
	}
	if !ok {
		return Me{}, Link{}, ErrNotLinked
	}
	me, err := (&Client{URL: l.URL, Token: l.Token, HTTP: hc}).Whoami(ctx)
	return me, l, err
}

// AccountRequest is the "account_request" object of GET /api/systems/resolve: facts from the site's own pages.
// Every field may be empty. The templates use only {name}, {institution} and {reason}.
type AccountRequest struct {
	URL             string `json:"url"`
	Eligibility     string `json:"eligibility"`
	Steps           string `json:"steps"`
	Approver        string `json:"approver"`
	WaitTime        string `json:"wait_time"`
	Contact         string `json:"contact"`
	To              string `json:"to"`
	SubjectTemplate string `json:"subject_template"`
	BodyTemplate    string `json:"body_template"`
	WebFormURL      string `json:"web_form_url"`
}

// oneLine is s without control sequences, on one line, cut to max runes: server text shown to the user.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(textsafe.Clean(s)), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "..."
	}
	return s
}

// Detail is err for the stored record of a failed upload: a StatusError keeps its code and the server's short
// text (also for a 5xx, which Error() hides from the user).
func Detail(err error) string {
	var se *StatusError
	if errors.As(err, &se) && se.Code >= 500 {
		if t := plainText(se.Text); t != "" {
			return se.Error() + ": " + t
		}
		return se.Error()
	}
	return err.Error()
}

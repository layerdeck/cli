package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
)

// The paths the reports go to.
const (
	HealthPath  = "/v1/bridge/health"
	CrashesPath = "/v1/bridge/crashes"
)

// The contract's limits on a health report.
const (
	MaxProblems     = 32
	MaxWorkers      = 32
	MaxHealthBytes  = 8 << 10
	defaultRetry429 = time.Minute
)

// The worker states a health report gives.
const (
	Running    = "running"
	Restarting = "restarting"
	Stopped    = "stopped"
	Failed     = "failed"
)

// Worker is one part of the daemon in a health report: its kind, the
// printer it serves (the server's id, never the serial), its state and
// how often it was started again since the daemon started.
type Worker struct {
	Name          string `json:"name"`
	PrinterID     string `json:"printer_id,omitempty"`
	State         string `json:"state"`
	Restarts      int    `json:"restarts"`
	LastFailureAt string `json:"last_failure_at,omitempty"`
}

// Health is POST /v1/bridge/health's body. Settings and Update are the
// remote update contract's additions: nil leaves them out.
type Health struct {
	ClientID string        `json:"client_id"`
	Version  string        `json:"version"`
	Problems []string      `json:"problems"`
	Workers  []Worker      `json:"workers"`
	Settings *Settings     `json:"settings,omitempty"`
	Update   *UpdateReport `json:"update,omitempty"`
	SentAt   string        `json:"sent_at"`
}

// Settings are the config's allow-listed values a health report gives:
// the update settings, the background service that runs the daemon (one
// of Services) and who manages it (layerdeck or outside, "" with no
// service), and how many printers the daemon follows.
type Settings struct {
	AutoUpdate       bool   `json:"auto_update"`
	UpdateChannel    string `json:"update_channel"`
	CrashReports     bool   `json:"crash_reports"`
	RemoteUpdate     bool   `json:"remote_update"`
	Service          string `json:"service"`
	ServiceManaged   string `json:"service_managed,omitempty"`
	PrintersFollowed int    `json:"printers_followed"`
}

// The service kinds a report names, and who manages one.
const (
	ServiceSystemdUser   = "systemd-user"
	ServiceSystemdSystem = "systemd-system"
	ServiceLaunchd       = "launchd"
	ServiceSchtasks      = "schtasks"
	ServiceNone          = "none"
	ServiceOther         = "other"
	ManagedByLayerdeck   = "layerdeck"
	ManagedOutside       = "outside"
)

// Services is every service kind a report may name.
var Services = []string{ServiceSystemdUser, ServiceSystemdSystem, ServiceLaunchd, ServiceSchtasks, ServiceNone, ServiceOther}

// UpdateReport is the last update's state: the website's request id ("" for
// an automatic update), one of UpdateStates, the versions, a reason code
// with failed and refused, and when the state last changed.
type UpdateReport struct {
	RequestID string `json:"request_id"`
	State     string `json:"state"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	Reason    string `json:"reason,omitempty"`
	At        string `json:"at"`
}

// UpdateStates is every state an update report may give.
var UpdateStates = []string{"checking", "downloading", "installing", "restarting", "done", "failed", "refused", "up_to_date"}

var (
	// ProblemRE is a problem code.
	ProblemRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	// UUIDRE is a printer's server id.
	UUIDRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	// ClientIDRE is the id the event stream's hello gives.
	ClientIDRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	// VersionRE is a version: "2.0.0-alpha.4", "dev".
	VersionRE = regexp.MustCompile(`^[0-9A-Za-z.+_-]{1,64}$`)
	states    = []string{Running, Restarting, Stopped, Failed}
)

// Unpostable are the problems that make a health report impossible to
// send (no token, or one the server refuses), or that only a command, not
// the daemon, sees: none is ever in a report.
var Unpostable = map[string]bool{
	"config_unreadable": true, "token_unreadable": true, "not_linked": true, "token_rejected": true,
	"daemon_not_running": true, "daemon_not_answering": true,
}

// healthKeys is every key a health report may hold, with the form of its
// values. Anything else is free text the contract does not allow.
var healthKeys = map[string]*regexp.Regexp{
	"client_id":                  ClientIDRE,
	"version":                    VersionRE,
	"problems[]":                 ProblemRE,
	"sent_at":                    regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`),
	"workers[].name":             NameRE,
	"workers[].state":            regexp.MustCompile(`^(running|restarting|stopped|failed)$`),
	"workers[].printer_id":       UUIDRE,
	"workers[].restarts":         regexp.MustCompile(`^\d+$`),
	"workers[].last_failure_at":  regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`),
	"settings.auto_update":       boolRE,
	"settings.update_channel":    regexp.MustCompile(`^(stable|pre-release)$`),
	"settings.crash_reports":     boolRE,
	"settings.remote_update":     boolRE,
	"settings.service":           regexp.MustCompile(`^(systemd-user|systemd-system|launchd|schtasks|none|other)$`),
	"settings.service_managed":   regexp.MustCompile(`^(layerdeck|outside)$`),
	"settings.printers_followed": regexp.MustCompile(`^\d{1,4}$`),
	"update.request_id":          regexp.MustCompile(`^(|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`),
	"update.state":               regexp.MustCompile(`^(checking|downloading|installing|restarting|done|failed|refused|up_to_date)$`),
	"update.from":                VersionRE,
	"update.to":                  VersionRE,
	"update.reason":              ProblemRE,
	"update.at":                  regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`),
}

var boolRE = regexp.MustCompile(`^(true|false)$`)

// FreeText walks a health report's JSON and lists every key outside the
// contract and every value that does not have its key's form: the daemon
// sends nothing it lists (and its tests fail on it).
func FreeText(raw []byte) []string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return []string{err.Error()}
	}
	var bad []string
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				name := k
				if key != "" {
					name = key + "." + k
				}
				walk(name, val)
			}
		case []any:
			for _, val := range x {
				walk(key+"[]", val)
			}
		default:
			re, ok := healthKeys[key]
			if !ok {
				bad = append(bad, fmt.Sprintf("%s is not in the contract", key))
				return
			}
			s := fmt.Sprint(x)
			if f, isNum := x.(float64); isNum {
				s = fmt.Sprint(int64(f))
			}
			if key == "client_id" && s == "" {
				return
			}
			if !re.MatchString(s) {
				bad = append(bad, fmt.Sprintf("%s = %q is free text", key, s))
			}
		}
	}
	walk("", v)
	return bad
}

// Problems is ids as a report gives them: codes only, the unpostable
// ones left out, each once, sorted, at most MaxProblems.
func Problems(ids []string) []string {
	out := []string{}
	for _, id := range ids {
		if ProblemRE.MatchString(id) && !Unpostable[id] && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	if len(out) > MaxProblems {
		out = out[:MaxProblems]
	}
	return out
}

// Clean is h with everything outside the contract left out: a client id,
// a version, a worker name or a printer id that does not match its form,
// an unknown state, and anything past the caps. A report is cleaned
// before it is sent, so no free text can reach the server.
func Clean(h Health) Health {
	if !ClientIDRE.MatchString(h.ClientID) {
		h.ClientID = ""
	}
	if !VersionRE.MatchString(h.Version) {
		h.Version = "unknown"
	}
	h.Problems = Problems(h.Problems)
	ws := []Worker{}
	for _, w := range h.Workers {
		if !NameRE.MatchString(w.Name) || !slices.Contains(states, w.State) {
			continue
		}
		if !UUIDRE.MatchString(w.PrinterID) {
			w.PrinterID = ""
		}
		if _, err := time.Parse(time.RFC3339, w.LastFailureAt); err != nil {
			w.LastFailureAt = ""
		}
		w.Restarts = max(0, w.Restarts)
		ws = append(ws, w)
		if len(ws) == MaxWorkers {
			break
		}
	}
	h.Workers = ws
	h.Settings = cleanSettings(h.Settings)
	h.Update = cleanUpdate(h.Update)
	if _, err := time.Parse(time.RFC3339, h.SentAt); err != nil {
		h.SentAt = ""
	}
	return h
}

// cleanSettings is s with a value outside the allow-list left out: an
// unknown channel or service kind is dropped, as the server drops it.
func cleanSettings(s *Settings) *Settings {
	if s == nil {
		return nil
	}
	c := *s
	if !healthKeys["settings.update_channel"].MatchString(c.UpdateChannel) {
		c.UpdateChannel = ""
	}
	if !slices.Contains(Services, c.Service) {
		c.Service = ServiceOther
	}
	if c.ServiceManaged != ManagedByLayerdeck && c.ServiceManaged != ManagedOutside {
		c.ServiceManaged = ""
	}
	c.PrintersFollowed = min(max(0, c.PrintersFollowed), 9999)
	if c.UpdateChannel == "" {
		return nil // a report never names a channel it does not know
	}
	return &c
}

// cleanUpdate is u with what does not have its form left out, and nil
// when its state is not one of UpdateStates. A reason goes only with
// failed and refused.
func cleanUpdate(u *UpdateReport) *UpdateReport {
	if u == nil || !slices.Contains(UpdateStates, u.State) {
		return nil
	}
	c := *u
	if !healthKeys["update.request_id"].MatchString(c.RequestID) {
		c.RequestID = ""
	}
	if !VersionRE.MatchString(c.From) {
		c.From = ""
	}
	if !VersionRE.MatchString(c.To) {
		c.To = ""
	}
	if !ProblemRE.MatchString(c.Reason) || (c.State != "failed" && c.State != "refused") {
		c.Reason = ""
	}
	t, err := time.Parse(time.RFC3339, c.At)
	if err != nil {
		return nil
	}
	c.At = t.UTC().Format(time.RFC3339)
	return &c
}

// Fingerprint is what a change of health is measured by: the client id
// (the first report may go before the event stream gave one), the
// problems, and each worker's name, printer, state and restarts, so a
// worker that failed and came back within the debounce is reported too.
func Fingerprint(h Health) string {
	var b strings.Builder
	b.WriteString(h.ClientID + "|" + strings.Join(h.Problems, ","))
	for _, w := range h.Workers {
		b.WriteString("|" + w.Name + "/" + w.PrinterID + "=" + w.State + "#" + strconv.Itoa(w.Restarts))
	}
	if st := h.Settings; st != nil {
		fmt.Fprintf(&b, "|settings=%t,%s,%t,%t,%s,%s,%d", st.AutoUpdate, st.UpdateChannel, st.CrashReports, st.RemoteUpdate,
			st.Service, st.ServiceManaged, st.PrintersFollowed)
	}
	if u := h.Update; u != nil {
		b.WriteString("|update=" + u.RequestID + "," + u.State + "," + u.From + "," + u.To + "," + u.Reason)
	}
	return b.String()
}

// The outcomes of a send, as status shows them: the control.Health*
// values (control imports this package, so they are repeated there).
const (
	Accepted    = "ok"
	TooOld      = "server_too_old"
	Unreachable = "unreachable"
	Refused     = "refused"
	Limited     = "limited"
)

// Outcome is how the server took a report.
type Outcome struct {
	Kind string
	// Status is the HTTP status, 0 when none came back.
	Status int
	// RetryAfter is a 429's wait.
	RetryAfter time.Duration
}

// Post sends body to path with token and says how it went: Accepted (2xx),
// TooOld (404: this server does not know the route), Limited (429, with
// its Retry-After), Refused (any other answer) or Unreachable (none).
func Post(ctx context.Context, client *api.Client, server, path, token string, body any) Outcome {
	raw, err := json.Marshal(body)
	if err != nil {
		return Outcome{Kind: Refused}
	}
	_, _, err = client.Do(ctx, http.MethodPost, server, path, json.RawMessage(raw), token)
	var he *api.HTTPError
	switch {
	case err == nil:
		return Outcome{Kind: Accepted, Status: http.StatusNoContent}
	case errors.As(err, &he) && he.Status == http.StatusNotFound:
		return Outcome{Kind: TooOld, Status: he.Status}
	case errors.As(err, &he) && he.Status == http.StatusTooManyRequests:
		return Outcome{Kind: Limited, Status: he.Status, RetryAfter: retryAfter(he.Header.Get("Retry-After"))}
	case errors.As(err, &he):
		return Outcome{Kind: Refused, Status: he.Status}
	}
	return Outcome{Kind: Unreachable}
}

// retryAfter is a Retry-After in seconds, else a minute, at most a day.
func retryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return min(time.Duration(n)*time.Second, day)
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return min(d, day)
		}
	}
	return defaultRetry429
}

// PostHealth cleans h, checks that it holds no free text, and posts it. A
// report the check finds free text in is never sent: Refused, logged by
// the key alone.
func PostHealth(ctx context.Context, client *api.Client, server, token string, h Health) Outcome {
	h = Clean(h)
	raw, err := json.Marshal(h)
	if err != nil {
		return Outcome{Kind: Refused}
	}
	if bad := FreeText(raw); len(bad) > 0 || len(raw) > MaxHealthBytes {
		return Outcome{Kind: Refused}
	}
	return Post(ctx, client, server, HealthPath, token, json.RawMessage(raw))
}

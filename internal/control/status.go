package control

// Presence is how a secret shows on the socket and in status: whether it
// is set, never what it is.
type Presence string

const (
	Set    Presence = "set"
	NotSet Presence = "not set"
)

// PresenceOf is Set for a value that is not empty.
func PresenceOf(value string) Presence {
	if value == "" {
		return NotSet
	}
	return Set
}

// The daemon's state in Status.Daemon.
const (
	Running    = "running"
	NotRunning = "not running"
)

// Status is what `layerdeck status --json` prints and what the daemon
// answers to status.get. Every field is plain text, a number or a struct
// of those: nothing in it can hold a token or an access code
// (TestNoMessageCanCarryASecret).
type Status struct {
	Daemon  string `json:"daemon"`
	Version string `json:"version"`
	RunID   string `json:"run_id,omitempty"`
	PID     int    `json:"pid,omitempty"`
	// Executable is the binary the daemon runs, so that update restarts
	// only a daemon that runs the binary it replaced.
	Executable string       `json:"executable,omitempty"`
	StartedAt  string       `json:"started_at,omitempty"`
	Config     string       `json:"config"`
	StateDir   string       `json:"state_dir"`
	Socket     string       `json:"socket"`
	Service    Service      `json:"service"`
	Server     string       `json:"server"`
	Token      Presence     `json:"token"`
	Listener   Part         `json:"listener"`
	Outbox     OutboxStatus `json:"outbox"`
	Printers   []Part       `json:"printers"`
	Update     UpdateStatus `json:"update"`
	Reports    Reports      `json:"reports"`
	Problems   []Problem    `json:"problems"`
}

// The health outcomes in Reports.Health: how the server took the last
// health report. "" is none sent yet.
const (
	HealthOK          = "ok"
	HealthTooOld      = "server_too_old"
	HealthUnreachable = "unreachable"
	HealthRefused     = "refused"
	HealthLimited     = "limited"
)

// Reports is what the client tells the server about itself: whether
// crash reports are on, and how the server took the last health report
// (one of the Health* outcomes), and when.
type Reports struct {
	CrashReports bool   `json:"crash_reports"`
	Health       string `json:"health,omitempty"`
	HealthAt     string `json:"health_at,omitempty"`
}

// Part is one supervised part of the daemon: the listener, or a printer's
// watcher.
type Part struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Detail   string `json:"detail,omitempty"`
	Since    string `json:"since,omitempty"`
	LastTest string `json:"last_test,omitempty"`
	// Job and Slots are a printer's, as its last report left them: the job
	// on it (nil for none), and what each slot holds.
	Job   *Job   `json:"job,omitempty"`
	Slots []Slot `json:"slots,omitempty"`
}

// Job is the job on a printer now. A nil number is one the printer has
// not said.
type Job struct {
	Name         string `json:"name"`
	Phase        string `json:"phase"`
	Percent      *int   `json:"percent,omitempty"`
	Layer        *int   `json:"layer,omitempty"`
	TotalLayers  *int   `json:"total_layers,omitempty"`
	RemainingMin *int   `json:"remaining_min,omitempty"`
}

// Slot is what one slot (an AMS tray or the external spool) holds, as the
// printer reports it: loaded, unidentified or empty, and for a loaded
// one its material, name, colour (RRGGBB) and how much is left (percent).
type Slot struct {
	Slot      int    `json:"slot"`
	State     string `json:"state"`
	Material  string `json:"material,omitempty"`
	Name      string `json:"name,omitempty"`
	Colour    string `json:"colour,omitempty"`
	Remaining *int   `json:"remaining,omitempty"`
}

// OutboxStatus is what waits to be sent.
type OutboxStatus struct {
	Waiting   int    `json:"waiting"`
	Rejected  int    `json:"rejected"`
	NextTry   string `json:"next_try,omitempty"`
	LastError string `json:"last_error,omitempty"`
}

// Problem is something wrong, with its fix: a command built by
// hint.Command, or a sentence.
type Problem struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Fix     string `json:"fix"`
}

// Service is the background service that runs the daemon: its manager
// (systemd, launchd, task scheduler, or none here), its unit, whether it
// is installed (a file Layerdeck wrote), managed (a file managed
// elsewhere, such as by home-manager) or missing, and whether its manager
// says it runs.
type Service struct {
	Manager string `json:"manager"`
	Unit    string `json:"unit,omitempty"`
	Path    string `json:"path,omitempty"`
	State   string `json:"state"`
	Running bool   `json:"running"`
}

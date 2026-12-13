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
	Daemon    string       `json:"daemon"`
	Version   string       `json:"version"`
	RunID     string       `json:"run_id,omitempty"`
	PID       int          `json:"pid,omitempty"`
	StartedAt string       `json:"started_at,omitempty"`
	Config    string       `json:"config"`
	StateDir  string       `json:"state_dir"`
	Socket    string       `json:"socket"`
	Service   Service      `json:"service"`
	Server    string       `json:"server"`
	Token     Presence     `json:"token"`
	Listener  Part         `json:"listener"`
	Outbox    OutboxStatus `json:"outbox"`
	Printers  []Part       `json:"printers"`
	Problems  []Problem    `json:"problems"`
}

// Part is one supervised part of the daemon: the listener, or a printer's
// watcher.
type Part struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Detail   string `json:"detail,omitempty"`
	Since    string `json:"since,omitempty"`
	LastTest string `json:"last_test,omitempty"`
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

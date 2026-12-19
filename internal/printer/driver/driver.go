// Package driver is what the watcher needs from a printer family: finding
// printers, connecting to one, and what it reports, in words that are the
// same for every family. Bambu Lab (package bambu) is the first driver.
package driver

import (
	"context"
	"errors"
	"time"
)

// Phase is where a job is, in the words the watcher's tracker reads. A
// driver maps its own states onto these; one it cannot place is Unknown,
// which the tracker ignores.
type Phase string

const (
	PhaseUnknown   Phase = ""
	PhaseIdle      Phase = "idle"
	PhasePreparing Phase = "preparing"
	PhaseRunning   Phase = "running"
	PhasePaused    Phase = "paused"
	PhaseFinished  Phase = "finished"
	PhaseFailed    Phase = "failed"
)

// Active is true while a job is on the printer.
func (p Phase) Active() bool {
	return p == PhasePreparing || p == PhaseRunning || p == PhasePaused
}

// Ended is true for a job's last phase.
func (p Phase) Ended() bool { return p == PhaseFinished || p == PhaseFailed }

// CancelledError is the print_error a printer reports when a person stopped
// the job (Bambu's 0x0300400C, as ha-bambulab reads it).
const CancelledError = 50348044

// Job is the job a printer reports, as one report left it. A nil number is
// one the printer has not said.
type Job struct {
	Phase Phase
	// Key is the server's per-printer task key (at most 64 bytes), or ""
	// when the job cannot be told apart from another; then nothing about it
	// is reported.
	Key string
	// StartedAt is when the job began, as well as the driver can tell at
	// this report. The tracker reads it once, when it first sees the job.
	StartedAt time.Time
	// Name and File are the printer's own words for the job, unchanged.
	Name, File   string
	Percent      *int
	Layer        *int
	TotalLayers  *int
	RemainingMin *int
	// PrintError is the printer's error code, 0 for none.
	PrintError int
	// Mapping is the flat slot feeding each of the slicer's filaments, nil
	// where the printer said the filament is unused. Nil when the printer
	// sent no mapping.
	Mapping []*int
	// Tray is the flat slot feeding the nozzle now, nil for none.
	Tray *int
}

// TrayState is what a slot holds, as the server takes it.
type TrayState string

const (
	TrayLoaded       TrayState = "loaded"
	TrayUnidentified TrayState = "unidentified"
	TrayEmpty        TrayState = "empty"
)

// Filament is what a loaded tray says about its spool. Every field is sent
// for a loaded tray, empty or not.
type Filament struct {
	Material   string `json:"material"`
	Name       string `json:"name"`
	ColourHex  string `json:"colour_hex"`
	FilamentID string `json:"filament_id"`
	TrayUUID   string `json:"tray_uuid"`
	TagUID     string `json:"tag_uid"`
}

// Tray is one slot of POST /v1/printers/{id}/ams
// (docs/contracts/ams-sync.md in layerdeck/material).
type Tray struct {
	Slot     int       `json:"slot"`
	AMSModel string    `json:"ams_model"`
	State    TrayState `json:"state"`
	// Reloaded is the watcher's: the slot was seen empty since its last
	// sync. A driver leaves it false.
	Reloaded bool `json:"reloaded"`
	// Filament is set for a loaded tray only.
	*Filament
	KValue    *float64 `json:"k_value,omitempty"`
	RemainPct *int     `json:"remain_pct,omitempty"`
}

// TrayReport is every slot the printer knows. Complete is true once the
// driver has seen a full report, not only changes.
type TrayReport struct {
	Complete bool
	Trays    []Tray
}

// Event is the printer's state after one report.
type Event struct {
	At  time.Time
	Job Job
	// Trays is every slot, after this report.
	Trays TrayReport
	// TraysChanged is true when what a slot holds changed with this report.
	TraysChanged bool
	// Snapshot is true for a connection's first event: a full report.
	Snapshot bool
	// Loads is what the reports up to this one say about filament loaded
	// into the extruders. A driver that cannot tell leaves it empty.
	Loads LoadReport
	// Firmware is the version of the firmware the printer runs, as it
	// reported it on this connection; "" while it has not.
	Firmware string
}

// LoadReport is the filament loads a printer reports, for the watcher's
// POST /v1/printers/{id}/filament-loads (Python 1.6.13's LoadDetector).
// The driver finds each load; the watcher waits out its settle time, in
// which a job that starts claims it, and reports it.
type LoadReport struct {
	// Finished are the loads that finished with this report, or with an
	// earlier one of the session that gave no event, while no job held
	// the printer: the tray feeding an extruder changed to another tray,
	// and the change is over. An unload (to no tray) is never one. A
	// session's first report is a baseline: a tray already loaded is not
	// a load.
	Finished []Load
	// InJob is true while a job may hold the printer: it does not say it
	// is idle or that its last job ended. A load still settling then
	// belongs to that job, which loaded its own filament.
	InJob bool
}

// Load is one filament load into an extruder.
type Load struct {
	// Extruder is the extruder loaded, 0 on a single-nozzle printer.
	Extruder int
	// Slot is the flat slot of the tray now feeding the extruder.
	Slot int
	// PreviousSlot is the slot that fed it before, nil when none did or
	// the session began during the change.
	PreviousSlot *int
	// Unit is the AMS unit of Slot, nil for an external holder.
	Unit *int
	// At is when the tray feeding the extruder last changed.
	At time.Time
	// Filament is what the tray said when the load finished, each field
	// without surrounding spaces and not yet cut to the server's lengths.
	Filament Filament
}

// Printer is one printer's settings, as the driver needs them.
type Printer struct {
	Serial, Address, AccessCode string
	// CertSHA256 is the pinned certificate fingerprint (hex), "" when none
	// is trusted yet. CAFile, when set, replaces pinning; "~/" in it is the
	// home folder, as in access_code_file.
	CertSHA256, FTPSCertSHA256, CAFile string
	// AMSModel names an AMS unit the printer does not name itself.
	AMSModel string
}

// Found is a printer that announced itself.
type Found struct {
	Serial, Model, Address, Name string
	// Connection is how the printer says it reaches its maker's service:
	// "lan" (LAN-only mode) or "cloud". "" when it did not say, or said
	// something else.
	Connection string
	// Bound is whether the printer says it is bound to an account with its
	// maker: "yes" or "no". "" when it did not say, or said something else.
	Bound string
	// Firmware is the firmware version the printer announces, "" when none.
	Firmware string
}

// Level is how a Check came out.
type Level string

const (
	LevelOK   Level = "ok"
	LevelWarn Level = "warn"
	LevelFail Level = "fail"
)

// Check is one connection check, for init and doctor.
type Check struct {
	ID     string
	Level  Level
	Detail string
}

// Session is one connection to a printer.
type Session interface {
	// Events gives one Event per report, the first a Snapshot. It is
	// closed when the connection ends; Err says why.
	Events() <-chan Event
	// Err is why Events was closed: ErrResnapshot, a lost connection, or
	// nil after Close.
	Err() error
	// Close ends the connection. It is safe to call twice. After it
	// returns, Events is closed; events already queued may still be
	// received.
	Close() error
}

// Preview is a job's plate image and the grams of filament the plate uses,
// as read from the printer or the local slicer cache.
type Preview struct {
	// PNG is the preview image bytes, nil when the job's file holds no usable
	// one (FilamentG is set then).
	PNG []byte
	// ContentType is the image's MIME type; empty defaults to "image/png".
	ContentType string
	// Kind is the preview kind ("plate", "thumbnail" or "rendered"); empty
	// defaults to "plate".
	Kind string
	// FilamentG is the grams of each of the slicer's filaments, index =
	// filament id - 1; nil when the file does not say.
	FilamentG []float64
	// Path is the file on the printer or local disk, and Member the image in
	// it ("" for none): for the log.
	Path, Member string
	// Frames is the print drawn as it grows, from the job's G-code; nil when
	// the G-code could not be read or drawn.
	Frames *Frames
	// Match is how surely the file read is the job's (MatchFile and so on),
	// for the server to keep the best of what several bridges send.
	Match string
	// GCodeHash is gcode.HashFile of the plate's G-code, the print hook's
	// gcode_hash: "" when the G-code was not read whole.
	GCodeHash string
}

// How surely a preview's file is the job's, best first. The server ranks
// what several bridges send for one job by it.
const (
	// MatchFile is the job's own 3MF on the printer.
	MatchFile = "file"
	// MatchLayers is a local slice of the job's name whose layer count is
	// the printer's.
	MatchLayers = "layers"
	// MatchName is a local slice of the job's name, its layer count unknown.
	MatchName = "name"
	// MatchRecent is the one slice made in the last minutes, of another name.
	MatchRecent = "recent"
)

// Frames is a job's print drawn as it grows: Count frames of Size × Size
// stacked top to bottom in one PNG, frame i showing the print up to layer
// Layers[i] solid and the rest faint; the last is the whole print.
type Frames struct {
	PNG         []byte
	Size        int
	Layers      []int
	TotalLayers int
}

// Previewer is a Session that reads a job's plate preview. Preview opens
// a connection of its own: it may run beside the session's events, and
// after Close.
type Previewer interface {
	Preview(ctx context.Context, job Job) (Preview, error)
}

// Listener is a Driver that listens for printers announcing themselves
// until ctx ends, and calls heard for each announcement. A port it cannot
// listen on is an error; so is a listener that stops before ctx ends.
type Listener interface {
	Listen(ctx context.Context, heard func(Found)) error
}

// Driver is one printer family.
type Driver interface {
	// Family names the driver: "bambu".
	Family() string
	// Discover listens for printers announcing themselves for up to wait,
	// and returns the ones it heard (none is not an error).
	Discover(ctx context.Context, wait time.Duration) ([]Found, error)
	// Connect opens a session once the printer has sent a full report.
	Connect(ctx context.Context, p Printer) (Session, error)
	// Checks probes the printer without opening a session.
	Checks(ctx context.Context, p Printer) []Check
}

// Errors a retry cannot fix: a person has to change the printer's settings.
var (
	ErrNoAddress    = errors.New("no address for the printer")
	ErrNoAccessCode = errors.New("no LAN access code for the printer")
	// ErrNotTrusted: no certificate is pinned yet (see TrustError).
	ErrNotTrusted = errors.New("the printer's certificate is not trusted yet")
	// ErrCertificateChanged: the pinned certificate is not the one
	// presented (see TrustError). The access code was not sent.
	ErrCertificateChanged = errors.New("the printer presented a different certificate than the pinned one")
	ErrAccessRefused      = errors.New("the printer refused the LAN access code")
	// ErrCAFile: the CA file that replaces the pin cannot be read or holds
	// no PEM certificate, or the certificate presented is not signed by it
	// or does not name the printer's serial. The access code was not sent.
	ErrCAFile = errors.New("the CA file check failed")
	// ErrWrongPrinter: the certificate presented is signed by the CA file
	// but names another serial, so the address reaches another printer or
	// the serial is wrong. It is an ErrCAFile too.
	ErrWrongPrinter error = wrongPrinter{}
	// ErrResnapshot ends a session on purpose, for a fresh full report: a
	// change report never says that a unit was unplugged.
	ErrResnapshot = errors.New("time for a fresh full report")
)

type wrongPrinter struct{}

func (wrongPrinter) Error() string { return "another printer answers at the address" }
func (wrongPrinter) Unwrap() error { return ErrCAFile }

// TrustError says which certificate was presented, for the fix: trusting it
// takes its fingerprint.
type TrustError struct {
	Err       error // ErrNotTrusted or ErrCertificateChanged
	Presented string
}

func (e *TrustError) Error() string { return e.Err.Error() + " (sha256 " + e.Presented + ")" }
func (e *TrustError) Unwrap() error { return e.Err }

// NeedsPerson is true for an error only a settings change fixes.
func NeedsPerson(err error) bool {
	for _, e := range []error{ErrNoAddress, ErrNoAccessCode, ErrNotTrusted, ErrCertificateChanged, ErrAccessRefused, ErrCAFile} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/version"
)

const reportFormat = "layerdeck-bambu-spike"

// reportKeep are the keys whose values the report keeps as they are: the
// firmware versions it exists to record (Decision 4).
var reportKeep = []string{"sw_ver", "hw_ver", "loader_ver"}

type report struct {
	Format     string          `json:"format"`
	Version    int             `json:"version"`
	Tool       string          `json:"tool_version"`
	RanAt      string          `json:"ran_at"`
	Platform   string          `json:"platform"`
	Checks     []check         `json:"checks"`
	Handshakes []handshake     `json:"handshakes"`
	Status     json.RawMessage `json:"status"`
	GetVersion json.RawMessage `json:"get_version"`
}

// spike runs every check once, MQTT first: a printer that refuses MQTT has
// nothing more to tell.
// extra checks (the discovery note) come first.
func spike(ctx context.Context, t target, extra ...check) report {
	rec := &recorder{}
	m := runMQTT(ctx, t, rec)
	checks := append(append([]check{}, extra...), m.checks...)
	checks = append(checks, probeTLS13(ctx, t))
	checks = append(checks, runFTPS(ctx, t, rec)...)
	checks = append(checks, certCheck(rec))
	return report{
		Format: reportFormat, Version: 1, Tool: version.Version,
		RanAt:    time.Now().UTC().Format(time.RFC3339),
		Platform: runtime.GOOS + "/" + runtime.GOARCH,
		Checks:   checks, Handshakes: rec.all(),
		Status: m.status, GetVersion: m.version,
	}
}

// writeReport redacts the report, writes it with mode 0600, and returns the
// redacted copy, so the summary shows only what the file shows.
func writeReport(path string, r report, t target) (report, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return report{}, err
	}
	red, err := redactReport(raw, t.Serial, []string{t.Host}, t.AccessCode, reportKeep...)
	if err != nil {
		return report{}, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, red, "", "  "); err != nil {
		return report{}, err
	}
	pretty.WriteByte('\n')
	if err := writePrivate(path, pretty.Bytes()); err != nil {
		return report{}, err
	}
	var out report
	if err := json.Unmarshal(red, &out); err != nil {
		return report{}, err
	}
	return out, nil
}

// writePrivate writes data to path with mode 0600, whatever the file held
// before: it writes a temporary file next to path and renames it over path,
// so an existing file does not keep its looser mode and a symlink is replaced
// rather than followed.
func writePrivate(path string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".bambu-spike-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if err = f.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// exitCode: 1 if a gate check failed, 3 if one was skipped, 0 otherwise.
func exitCode(checks []check) int {
	code := 0
	for _, c := range checks {
		if !c.Gate {
			continue
		}
		switch c.Status {
		case fail:
			return 1
		case skip:
			code = 3
		}
	}
	return code
}

// printSummary lists the checks and gives the verdict. After an interrupt the
// checks that ran are not a verdict, so it says the report is incomplete.
func printSummary(w io.Writer, r report, interrupted bool) {
	for _, c := range r.Checks {
		gate := ""
		if c.Gate {
			gate = " (gate)"
		}
		fmt.Fprintf(w, "%-4s  %-17s%-7s  %s\n", strings.ToUpper(string(c.Status)), c.ID, gate, c.Detail)
	}
	if interrupted {
		fmt.Fprintln(w, "\nInterrupted: the report is incomplete.")
		return
	}
	switch exitCode(r.Checks) {
	case 0:
		fmt.Fprintln(w, "\nThe gate passed: every gate check passed.")
	case 1:
		fmt.Fprintln(w, "\nThe gate FAILED: see the failed gate checks above.")
	case 3:
		fmt.Fprintln(w, "\nThe gate is incomplete: a gate check was skipped, and its line says what it needs.")
	}
}

package ams

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// errFailed is a failure already said on stdout: exit 1, nothing more.
var errFailed = errors.New("")

// previewTest reads the current job's plate preview (or --preview-path)
// from the printer over FTPS, writes the PNG to --preview-test, and says
// what was found (Python's preview_test). It sends nothing to Layerdeck.
// An FTPS certificate that is not pinned is decided on as the printer's
// own (Decision 5), and pinned as ftps_cert_sha256.
func (r *runner) previewTest(ctx context.Context, entry config.Printer) error {
	out := r.env.Stdout
	repin := r.o.repin // the MQTT connection below may use it up
	var gcodeFile, subtask string
	var jobFields map[string]any
	var paths []string
	if r.o.previewPath != "" {
		paths = []string{r.o.previewPath}
	} else {
		job, err := r.currentJob(ctx, entry)
		if err != nil {
			return err
		}
		jobFields = job
		gcodeFile, subtask = text(job["gcode_file"]), text(job["subtask_name"])
		fmt.Fprintf(out, "job: state %s, task_id %s, subtask_name %s, gcode_file %s\n",
			repr(job["gcode_state"]), repr(job["task_id"]), repr(job["subtask_name"]), repr(job["gcode_file"]))
		if subtask == "" && gcodeFile == "" {
			fmt.Fprintln(out, "the printer names no job. Start a print, or pass --preview-path /cache/NAME.gcode.3mf")
			return errFailed
		}
	}
	dp, err := r.driverPrinter(r.fresh(entry)) // a pin the connection saved counts
	if err != nil {
		return err
	}
	got, err := r.env.Driver.TestPreview(ctx, dp, gcodeFile, subtask, paths...)
	var trust *driver.TrustError
	if errors.As(err, &trust) && dp.CAFile == "" {
		if err := r.trustFTPS(ctx, entry, dp, trust.Presented, repin); err != nil {
			return err
		}
		dp.FTPSCertSHA256 = trust.Presented
		got, err = r.env.Driver.TestPreview(ctx, dp, gcodeFile, subtask, paths...)
	}
	fromLocal := false
	var localErr error
	if _, _, miss := bambu.PreviewMiss(err); miss && len(paths) == 0 && r.env.LocalPreview != nil {
		var totalLayers *int
		if f, ok := jobFields["total_layer_num"].(float64); ok && f > 0 {
			n := int(f)
			totalLayers = &n
		}
		local, lerr := r.env.LocalPreview(ctx, driver.Job{Name: subtask, File: gcodeFile, TotalLayers: totalLayers})
		if lerr == nil {
			got = bambu.PreviewTest{Preview: local}
			err = nil
			fromLocal = true
		} else {
			localErr = lerr
		}
	}
	if why, tried, miss := bambu.PreviewMiss(err); miss {
		fmt.Fprintf(out, "no preview: %s\n", clean(why))
		for _, p := range tried {
			fmt.Fprintf(out, "  tried %s\n", clean(p))
		}
		if localErr != nil {
			fmt.Fprintf(out, "  this computer's slicer cache: %s\n", clean(localErr.Error()))
		}
		folders := r.env.Driver.Folders(ctx, dp, "/cache", "/")
		for _, dir := range []string{"/cache", "/"} {
			names := slices.Clone(folders[dir])
			slices.Sort(names)
			total := len(names)
			if len(names) > 30 {
				names = names[:30]
			}
			for i, n := range names {
				names[i] = clean(n)
			}
			list := strings.Join(names, ", ")
			if list == "" {
				list = "-"
			}
			fmt.Fprintf(out, "  %s holds %d entries: %s\n", dir, total, list)
		}
		return errFailed
	}
	if err != nil {
		return err
	}
	if len(got.FilamentG) > 0 {
		fmt.Fprintf(out, "slicer grams by filament: %s\n", floats(got.FilamentG))
	}
	if got.PNG == nil {
		fmt.Fprintln(out, "no image on this plate")
		return errFailed
	}
	if err := os.WriteFile(r.o.previewTest, got.PNG, 0o644); err != nil { //nolint:gosec // G306: a picture the person asked for, as Python writes it
		return err
	}
	if fromLocal {
		fmt.Fprintf(out, "read %s from local slicer cache %s\n", got.Member, clean(got.Path))
	} else {
		how := "a full download"
		if got.Ranged {
			how = "ranged reads (REST)"
		}
		fmt.Fprintf(out, "read %s from %s (%d bytes) by %s\n", got.Member, clean(got.Path), got.Size, how)
	}
	dims := ""
	if w, h, ok := bambu.PNGSize(got.PNG); ok {
		dims = fmt.Sprintf(", %dx%d px", w, h)
	}
	fmt.Fprintf(out, "saved %d bytes%s to %s\n", len(got.PNG), dims, r.o.previewTest)
	return nil
}

// trustFTPS decides on the certificate the FTPS server presented, which is
// not a pinned one, and pins it. A first FTPS pin is trusted when
// --trust-new-cert names it or a person says so. A changed FTPS pin is
// refused unless --repin, as a changed MQTT pin is; with --repin it is
// decided on as a first one.
func (r *runner) trustFTPS(ctx context.Context, entry config.Printer, dp driver.Printer, presented string, repin bool) error {
	head := "The printer's FTPS server presents a certificate with sha256"
	tail := "It is not the one pinned for its MQTT connection, and no FTPS certificate is pinned yet. " +
		"Only accept it on a network you trust."
	question := "Trust it for reading plate previews? [y/N] "
	if dp.FTPSCertSHA256 != "" {
		if !repin {
			return fmt.Errorf("the FTPS server of printer %s presented a different certificate than the one pinned for it "+
				"(sha256 %s). Not sending the access code. If you replaced or reset the printer, run: %s",
				entry.Serial, presented, previewCommand(r.o, entry.Serial, "--repin"))
		}
		head = "The printer's FTPS server presents a different certificate than the one pinned for it, with sha256"
		tail = "Only accept it if you replaced or reset the printer, on a network you trust."
		question = "Trust the new one for reading plate previews? [y/N] "
	}
	if !r.trusted(presented, head, tail, question) {
		trust := []string{"--trust-new-cert", presented}
		if dp.FTPSCertSHA256 != "" {
			trust = append([]string{"--repin"}, trust...)
		}
		return fmt.Errorf("the FTPS server of printer %s presents a certificate that is not pinned (sha256 %s), "+
			"so the access code was not sent. Run this in a terminal to review it, or trust it with: %s",
			entry.Serial, presented, previewCommand(r.o, entry.Serial, trust...))
	}
	r.pin(ctx, entry.Serial, "ftps_cert_sha256", presented, func(p *config.Printer) { p.FTPSCertSHA256 = presented })
	return nil
}

// previewCommand is this --preview-test run's command with more words.
func previewCommand(o options, serial string, more ...string) string {
	words := []string{"ams", "--serial", serial, "--preview-test", o.previewTest}
	if o.previewPath != "" {
		words = append(words, "--preview-path", o.previewPath)
	}
	return hint.Command(append(words, more...)...)
}

// fresh is the printer's entry as the config holds it now, else entry.
func (r *runner) fresh(entry config.Printer) config.Printer {
	cfg, err := config.Load()
	if err != nil {
		return entry
	}
	for _, p := range cfg.Printers {
		if p.Serial == entry.Serial {
			return p
		}
	}
	return entry
}

// currentJob is the job the printer reports, from its full report; a
// printer without an AMS may send no full report, and its job fields count
// all the same.
func (r *runner) currentJob(ctx context.Context, entry config.Printer) (map[string]any, error) {
	conn, err := r.connect(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	st := bambu.NewState()
	if err := conn.Snapshot(ctx, st, nil); err != nil && !errors.Is(err, bambu.ErrNoFullReport) {
		return nil, err
	}
	return st.JobFields(), nil
}

// text is Python's job.get(key) or "" as a string.
func text(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if f, ok := v.(float64); ok && f != 0 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return ""
}

// repr is a job field as Python's !r shows it: 'text', a number, or None.
func repr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return "'" + clean(x) + "'"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return "?"
}

// floats is a list of grams as Python prints a list of floats.
func floats(xs []float64) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		s := strconv.FormatFloat(x, 'g', -1, 64)
		if !strings.ContainsAny(s, ".e") {
			s += ".0"
		}
		parts[i] = s
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

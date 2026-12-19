package printhook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/parity"
)

// pixelBudget: up to 1% of the pixels Python draws (those that are not its
// background) may be drawn in one picture and not the other. Go shades its
// own way, so only what the drawing covers is compared. It is a share of the
// drawing, not of the whole image, so a blank image never passes.
const pixelBudget = 0.01

// slicedAt is SLICED_AT in parity/drivers.py: the time the captured
// requests carry.
const slicedAt = "2026-12-02T08:53:40Z"

func compareGolden(t *testing.T, golden string, got []byte) {
	t.Helper()
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	diffs, err := parity.Diff(want, got, pixelBudget)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range diffs {
		t.Errorf("%s: %s", filepath.Base(golden), d)
	}
}

func TestGoldenPayloadsMatchThePythonReference(t *testing.T) {
	goldens, err := filepath.Glob(fixturePath(filepath.Join("golden", "*.payload.json")))
	if err != nil || len(goldens) == 0 {
		t.Fatal("no goldens: run devbox run -- task parity:golden")
	}
	for _, golden := range goldens {
		base := strings.TrimSuffix(golden, ".payload.json")
		name := filepath.Base(base)
		t.Run(name, func(t *testing.T) {
			path := fixturePath(name + ".gcode")
			if _, err := os.Stat(path); err != nil {
				path = fixturePath(filepath.Join("parity", name+".gcode"))
			}
			body, est := mustBuild(t, path)
			// --dry-run prints json.dumps(body, indent=2), then a newline.
			compareGolden(t, golden, append(EncodeIndent(body), '\n'))
			// What the hook POSTs: fit_body, then sliced_at, compact.
			sent := FitBody(body)
			sent.SlicedAt = slicedAt
			compareGolden(t, base+".request.json", Encode(sent))
			flush, err := os.ReadFile(base + ".flush.txt")
			if err != nil {
				t.Fatal(err)
			}
			if got := gcode.FormatFlush(est) + "\n"; got != string(flush) {
				t.Errorf("--flush text\n got: %q\nwant: %q", got, flush)
			}
		})
	}
}

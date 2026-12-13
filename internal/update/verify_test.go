package update

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/layerdeck/cli/internal/release"
)

func TestVerifyComparesEachBinaryWithTheManifest(t *testing.T) {
	exe := exeIn(t, "layerdeck.exe")
	m := release.Manifest{Version: "2.0.0-alpha.3", Files: map[string]string{
		"layerdeck_windows_amd64.exe": sum([]byte("old binary")), BgAsset: sum([]byte("launcher"))}}
	targets, err := Targets(exe, "windows", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	got := Verify(targets, m)
	if len(got) != 1 || !got[0].OK() {
		t.Fatalf("with no launcher: %+v", got)
	}
	bg := filepath.Join(filepath.Dir(exe), BgName)
	if err := os.WriteFile(bg, []byte("tampered"), 0o755); err != nil {
		t.Fatal(err)
	}
	got = Verify(targets, m)
	if len(got) != 2 || !got[0].OK() || got[1].OK() || got[1].SHA256 != sum([]byte("tampered")) {
		t.Errorf("with a tampered launcher: %+v", got)
	}
}

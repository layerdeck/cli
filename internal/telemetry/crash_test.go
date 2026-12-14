package telemetry

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
)

func TestFilePathsNeverHoldAFolderOfThisComputer(t *testing.T) {
	for _, c := range []struct{ function, file, want string }{
		// This module: relative to it, wherever it was built.
		{"github.com/layerdeck/cli/internal/ams.(*Daemon).apply", "/home/jane/src/cli/internal/ams/daemon.go", "internal/ams/daemon.go"},
		{"github.com/layerdeck/cli/internal/daemon.(*Supervisor).runOnce.func1", "/build/internal/daemon/supervisor.go", "internal/daemon/supervisor.go"},
		{"github.com/layerdeck/cli/internal/printer/bambu.(*session).guard", `C:\Users\Jane Doe\cli\internal\printer\bambu\session.go`, "internal/printer/bambu/session.go"},
		{"main.main", "/home/jane/src/cli/cmd/layerdeck/main.go", "cmd/layerdeck/main.go"},
		// The standard library: under <go>, from GOROOT or a Nix store.
		{"runtime.gopanic", "/usr/local/go/src/runtime/panic.go", "<go>/runtime/panic.go"},
		{"net/http.(*conn).serve", "/nix/store/abc-go-1.27.4/share/go/src/net/http/server.go", "<go>/net/http/server.go"},
		{"encoding/json.(*decodeState).object", `C:\Program Files\Go\src\encoding\json\decode.go`, "<go>/encoding/json/decode.go"},
		// A dependency: its module path from the module cache, no version.
		{"golang.org/x/crypto/ssh.(*Client).Dial", "/home/jane/go/pkg/mod/golang.org/x/crypto@v0.31.0/ssh/client.go", "<dep>/golang.org/x/crypto/ssh/client.go"},
		{"github.com/eclipse/paho%2emqtt%2egolang.(*client).Connect", "/home/jane/go/pkg/mod/github.com/eclipse/paho.mqtt.golang@v1.5.0/client.go", "<dep>/github.com/eclipse/paho.mqtt.golang/client.go"},
		{"charm.land/lipgloss/v2.Style.Render", "/root/go/pkg/mod/charm.land/lipgloss/v2@v2.0.0/style.go", "<dep>/charm.land/lipgloss/v2/style.go"},
		{"github.com/Microsoft/go-winio.(*win32File).Read", `C:\Users\Jane\go\pkg\mod\github.com\!microsoft\go-winio@v0.6.4\file.go`, "<dep>/github.com/Microsoft/go-winio/file.go"},
		// Outside the module cache (a vendor folder): the package from the
		// function, as the runtime spells it.
		{"github.com/eclipse/paho.mqtt.golang/packets.ReadPacket", "/src/vendor/github.com/eclipse/paho.mqtt.golang/packets/packets.go", "<dep>/github.com/eclipse/paho.mqtt.golang/packets/packets.go"},
		{"gopkg.in/yaml%2ev3.Unmarshal", "/opt/vendor/gopkg.in/yaml.v3/yaml.go", "<dep>/gopkg.in/yaml.v3/yaml.go"},
		// A generic's type argument holds a slash: it is not the package.
		{"github.com/layerdeck/cli/internal/tui.Map[go.shape.struct { a/b int }]", "/x/internal/tui/map.go", "internal/tui/map.go"},
		{"", "/home/jane/secret/thing.go", "<unknown>/thing.go"},
	} {
		got := FilePath(c.function, c.file)
		if got != c.want {
			t.Errorf("FilePath(%q, %q) = %q, want %q", c.function, c.file, got, c.want)
		}
		if strings.Contains(got, "jane") || strings.Contains(got, "Users") || strings.HasPrefix(got, "/") || strings.Contains(got, `\`) || strings.Contains(got, "@") {
			t.Errorf("FilePath(%q) = %q holds a folder of this computer", c.function, got)
		}
	}
}

func TestOnlyARuntimeErrorGivesAMessage(t *testing.T) {
	var re runtime.Error
	func() {
		defer func() { re, _ = recover().(runtime.Error) }()
		var s []int
		_ = s[3]
	}()
	if re == nil {
		t.Fatal("no runtime error")
	}
	if got := Message(re); !strings.HasPrefix(got, "runtime error: index out of range") {
		t.Errorf("Message(runtime error) = %q", got)
	}
	for _, v := range []any{"token mat_SECRET in a request", errors.New("open /home/jane/x: denied"), 42, struct{ Serial string }{"01P00A"}} {
		if got := Message(v); got != "" {
			t.Errorf("Message(%T) = %q, want none", v, got)
		}
	}
	long := longRuntimeError(strings.Repeat("x", 400))
	if got := Message(long); len([]rune(got)) != MaxMessage {
		t.Errorf("a long message is %d characters, want %d", len([]rune(got)), MaxMessage)
	}
}

type longRuntimeError string

func (e longRuntimeError) Error() string { return string(e) }
func (longRuntimeError) RuntimeError()   {}

//go:noinline
func panicsHere() { _ = itemOf(nil, 2) }

//go:noinline
func itemOf(s []int, i int) int { return s[i] }

func TestAReportStartsAtTheFrameThatPanicked(t *testing.T) {
	var c Crash
	func() {
		defer func() {
			if r := recover(); r != nil {
				c = Build("printer", r, stack(), time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
			}
		}()
		panicsHere()
	}()
	if len(c.Frames) == 0 {
		t.Fatal("no frames")
	}
	if f := c.Frames[0]; f.Func != Module+"/internal/telemetry.itemOf" || f.File != "internal/telemetry/crash_test.go" || f.Line == 0 {
		t.Errorf("first frame %+v", f)
	}
	if c.Kind != "panic" || c.Worker != "printer" || c.OS != runtime.GOOS || c.Arch != runtime.GOARCH ||
		c.OccurredAt != "2026-12-14T10:00:00Z" || !strings.Contains(c.Message, "index out of range [2] with length 0") {
		t.Errorf("report %+v", c)
	}
	for _, f := range c.Frames {
		if filepath.IsAbs(f.File) || strings.HasPrefix(f.File, "/") || len(f.Func) > MaxFuncLen || len(f.File) > MaxFileLen {
			t.Errorf("frame %+v", f)
		}
	}
	if Build("printer/01P00A123", "x", nil, time.Now()).Worker != "unknown" {
		t.Error("a worker name with a serial was kept")
	}
}

func crash(worker string, line int) Crash {
	return Crash{Version: "2.0.0-test", Worker: worker, Kind: "panic",
		Frames: []Frame{{Func: "f", File: "internal/x/x.go", Line: line}}, OccurredAt: "2026-12-14T10:00:00Z"}
}

func TestTheSameCrashIsKeptOncePerHour(t *testing.T) {
	q := Queue{Path: filepath.Join(t.TempDir(), QueueName)}
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for i, c := range []struct {
		after time.Duration
		line  int
		want  bool
	}{
		{0, 1, true},
		{time.Minute, 1, false},      // the same one within the hour
		{2 * time.Minute, 2, true},   // another one
		{59 * time.Minute, 1, false}, // still within the hour
		{61 * time.Minute, 1, true},  // an hour later
	} {
		got, err := q.Record(crash("printer", c.line), at.Add(c.after))
		if err != nil || got != c.want {
			t.Errorf("record %d: %v %v, want %v", i, got, err, c.want)
		}
	}
	if n := len(q.Pending()); n != 3 {
		t.Errorf("%d waiting, want 3", n)
	}
}

func TestAtMostTwentyCrashesADay(t *testing.T) {
	q := Queue{Path: filepath.Join(t.TempDir(), QueueName)}
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	kept := 0
	for i := range 30 {
		if ok, err := q.Record(crash("outbox", i), at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		} else if ok {
			kept++
		}
	}
	if kept != PerDay {
		t.Errorf("%d kept in a day, want %d", kept, PerDay)
	}
	// Sending them does not lift the cap: it counts reports made.
	if err := q.Drop(q.Pending()); err != nil || len(q.Pending()) != 0 {
		t.Fatalf("drop: %v, %d left", err, len(q.Pending()))
	}
	if ok, _ := q.Record(crash("outbox", 100), at.Add(2*time.Hour)); ok {
		t.Error("a 21st report in the day was kept")
	}
	if ok, _ := q.Record(crash("outbox", 101), at.Add(25*time.Hour)); !ok {
		t.Error("a report the next day was not kept")
	}
}

// A panic is queued unless the config says crash_reports false: a
// config without the key has them on.
func TestCrashReportsAreOnByDefault(t *testing.T) {
	defer config.SetPath(filepath.Join(t.TempDir(), config.FileName))()
	defer SetQueuePath(filepath.Join(t.TempDir(), QueueName))()
	capture := func() {
		defer func() { Capture("ams", recover()) }()
		panicsHere()
	}
	if err := config.Save(config.Config{CrashReports: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	capture()
	if n := len(DefaultQueue().Pending()); n != 0 {
		t.Fatalf("crash_reports false: %d reports queued", n)
	}
	for _, cfg := range []config.Config{{}, {CrashReports: ptr(true)}} {
		// A queue of its own: the same crash is kept at most once an hour.
		restore := SetQueuePath(filepath.Join(t.TempDir(), QueueName))
		if err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		capture()
		got := DefaultQueue().Pending()
		if len(got) != 1 || got[0].Worker != "ams" || got[0].Frames[0].Func != Module+"/internal/telemetry.itemOf" {
			t.Fatalf("crash_reports %v: queued %+v", cfg.CrashReports, got)
		}
		// Turned off again: what waits is dropped.
		if err := DefaultQueue().Clear(); err != nil || len(DefaultQueue().Pending()) != 0 {
			t.Errorf("clear: %v", err)
		}
		restore()
	}
}

func ptr[T any](v T) *T { return &v }

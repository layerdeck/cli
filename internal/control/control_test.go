package control

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	"github.com/layerdeck/cli/internal/state"
)

// Nothing that crosses the socket can hold a token or an access code: a
// Message has only plain fields, none named like a secret.
func TestNoMessageCanCarryASecret(t *testing.T) {
	secret := regexp.MustCompile(`(?i)token|code|secret|pass|key|auth|credential|cookie|session`)
	m := reflect.TypeOf(Message{})
	for i := 0; i < m.NumField(); i++ {
		f := m.Field(i)
		if k := f.Type.Kind(); k != reflect.String && k != reflect.Int {
			t.Errorf("field %s is a %s; a map or a struct could carry anything", f.Name, k)
		}
		if secret.MatchString(f.Name) || secret.MatchString(f.Tag.Get("json")) {
			t.Errorf("field %s is named like a secret", f.Name)
		}
	}
}

func TestPathPrefersTheRuntimeFolder(t *testing.T) {
	if want := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "layerdeck", "control.sock"); Path() != want {
		t.Errorf("Path() = %q, want %q", Path(), want)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	if want := filepath.Join(state.Dir(), "control.sock"); Path() != want {
		t.Errorf("without XDG_RUNTIME_DIR: %q, want %q", Path(), want)
	}
}

func TestRunIDsDiffer(t *testing.T) {
	if a, b := NewRunID(), NewRunID(); a == b || len(a) != 16 {
		t.Errorf("run ids %q %q", a, b)
	}
}

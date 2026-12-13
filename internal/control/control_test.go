package control

import (
	"net"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

var secretName = regexp.MustCompile(`(?i)token|code|secret|pass|key|auth|credential|cookie|session`)

// secretRisks lists each field of typ, at any depth, that could carry a
// secret: one named like a secret that is not a Presence, and any map,
// interface, byte slice or other value that is not plain text, a number
// or a struct of those.
func secretRisks(typ reflect.Type, path string) []string {
	presence := reflect.TypeOf(Presence(""))
	var out []string
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		name := path + "." + f.Name
		if f.Type == presence {
			continue
		}
		if secretName.MatchString(f.Name) || secretName.MatchString(f.Tag.Get("json")) {
			out = append(out, name+" is named like a secret but is not a Presence")
		}
		inner := f.Type
		if k := inner.Kind(); k == reflect.Pointer || k == reflect.Slice {
			inner = inner.Elem()
		}
		switch inner.Kind() {
		case reflect.String, reflect.Int, reflect.Bool:
		case reflect.Struct:
			out = append(out, secretRisks(inner, name)...)
		default:
			out = append(out, name+" is a "+f.Type.String()+"; it could carry anything")
		}
	}
	return out
}

// Nothing that crosses the socket can hold a token or an access code.
func TestNoMessageCanCarryASecret(t *testing.T) {
	for _, risk := range secretRisks(reflect.TypeOf(Message{}), "Message") {
		t.Error(risk)
	}
}

func TestTheSecretWalkSeesEveryWayIn(t *testing.T) {
	type inner struct {
		Detail string
		APIKey string
	}
	type bad struct {
		Name   string
		Token  string
		Extra  map[string]string
		Any    any
		Raw    []byte
		Nested []inner
		Shown  Presence `json:"access_code"`
	}
	got := secretRisks(reflect.TypeOf(bad{}), "bad")
	want := []string{"bad.Token is named", "bad.Extra is a", "bad.Any is a", "bad.Raw is a", "bad.Nested.APIKey is named"}
	if len(got) != len(want) {
		t.Fatalf("risks %q, want %d", got, len(want))
	}
	for i, w := range want {
		if !strings.HasPrefix(got[i], w) {
			t.Errorf("risk %d = %q, want %q…", i, got[i], w)
		}
	}
}

func TestPresenceNeverShowsTheValue(t *testing.T) {
	if PresenceOf("tok-123") != Set || PresenceOf("") != NotSet {
		t.Errorf("PresenceOf: %q %q", PresenceOf("tok-123"), PresenceOf(""))
	}
}

func TestRunIDsDiffer(t *testing.T) {
	if a, b := NewRunID(), NewRunID(); a == b || len(a) != 16 {
		t.Errorf("run ids %q %q", a, b)
	}
}

// A connection that is neither a Unix socket nor a named pipe has no user
// to check, so it is refused.
func TestAConnectionWithNoUserToCheckIsRefused(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	if err := (&Server{}).checkPeer(a); err == nil {
		t.Error("checkPeer accepted a net.Pipe connection")
	}
}

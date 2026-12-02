package testenv

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/netx"
)

func TestTheRealAPIIsRefusedByName(t *testing.T) {
	Expect(func() {
		_, err := netx.Dial()(context.Background(), "tcp", "api.layerdeck.net:443")
		var blocked *BlockedError
		if !errors.As(err, &blocked) || !strings.Contains(err.Error(), "api.layerdeck.net") {
			t.Errorf("err %v", err)
		}
	})
}

func TestAnAddressOnAnotherMachineIsRefused(t *testing.T) {
	// Inside Expect: these refusals are the point of the test, so they must
	// not fail the run at the end.
	Expect(func() {
		for _, addr := range []string{"192.168.1.50:8883", "[2001:db8::1]:443", "10.0.0.7:990", "nonsense"} {
			var blocked *BlockedError
			if _, err := Loopback(context.Background(), "tcp", addr); !errors.As(err, &blocked) {
				t.Errorf("%s was not refused: %v", addr, err)
			}
		}
	})
}

func TestThisMachineIsReachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := netx.Dial()(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	_, port, _ := strings.Cut(addr, ":")
	conn, err = netx.Dial()(context.Background(), "tcp", "localhost:"+port)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

func TestHomeAndConfigAreInATemporaryFolder(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || !strings.HasPrefix(home, Root()) {
		t.Errorf("home %q is not under %q", home, Root())
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "APPDATA", "LOCALAPPDATA", "LAYERDECK_LOG"} {
		if v := os.Getenv(name); !strings.HasPrefix(v, Root()) {
			t.Errorf("%s=%q is not under %q", name, v, Root())
		}
	}
	for _, name := range []string{"LAYERDECK_CONFIG", "SLIC3R_PP_OUTPUT_NAME", "LAYERDECK_SERVICE", "HTTPS_PROXY", "https_proxy"} {
		if v, ok := os.LookupEnv(name); ok {
			t.Errorf("%s is still set to %q", name, v)
		}
	}
	if st, err := os.Stat(filepath.Join(Root(), "run")); err != nil || !st.IsDir() {
		t.Errorf("XDG_RUNTIME_DIR folder: %v", err)
	}
}

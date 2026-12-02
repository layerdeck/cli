package outbox

import (
	"bytes"
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
)

// newStore is a store in a temp folder; dials counts every connection.
func newStore(t *testing.T) (*Store, *atomic.Int32) {
	t.Helper()
	var dials atomic.Int32
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		return netx.Dial()(ctx, network, address)
	}
	return New(filepath.Join(t.TempDir(), "outbox"), api.NewClient("layerdeck/test", dial)), &dials
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	t.Cleanup(logx.SetOutput(&buf))
	return &buf
}

func (s *Store) put(t *testing.T, kind, key, server, group string) string {
	t.Helper()
	path := "/v1/prints"
	method := "POST"
	if kind == "preview" {
		method, path = "PUT", "/v1/printers/p/jobs/"+key+"/preview"
	}
	file, err := s.Put(kind, key, method, path, map[string]any{"key": key}, server, key, group)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func (s *Store) itemKeys(t *testing.T, files []string) []string {
	t.Helper()
	var out []string
	for _, f := range files {
		item, err := ReadItem(f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, item.Key)
	}
	return out
}

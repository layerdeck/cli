package outbox

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A refused item can be put back in the queue, without its refusal, to
// be sent again; one that is not an item cannot.
func TestARefusedItemCanBeSentAgain(t *testing.T) {
	s, _ := newStore(t)
	file := s.put(t, "print", "k", "https://api.example", "")
	item, err := ReadItem(file)
	if err != nil {
		t.Fatal(err)
	}
	// It was tried before it was refused.
	item.Attempts, item.LastError, item.LastAttemptAt = PreviewTries, "the print for this job is not recorded yet (404)", nowUTC()
	lock, err := s.lockQueue(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reject(file, item, 422, map[string]any{"detail": "no such printer"}); err != nil {
		t.Fatal(err)
	}
	_ = lock.Unlock()
	if s.Count() != 0 || len(s.RejectedFiles()) != 1 {
		t.Fatalf("after the refusal: %d waiting, %d refused", s.Count(), len(s.RejectedFiles()))
	}
	name := filepath.Base(file)
	if err := s.Requeue(name); err != nil {
		t.Fatal(err)
	}
	if s.Count() != 1 || len(s.RejectedFiles()) != 0 {
		t.Fatalf("after Requeue: %d waiting, %d refused", s.Count(), len(s.RejectedFiles()))
	}
	back, err := ReadItem(s.Files()[0])
	// It starts again: a plate image gets all its tries.
	if err != nil || back.Rejected != nil || back.Key != "k" || back.Attempts != 0 || back.LastError != "" || back.LastAttemptAt != "" {
		t.Errorf("requeued %+v, %v", back, err)
	}
	for _, bad := range []string{"../x.json", "missing.json", ""} {
		if err := s.Requeue(bad); err == nil {
			t.Errorf("Requeue(%q) worked", bad)
		}
	}
	notItem := filepath.Join(s.Dir, "rejected", "0000000000000000001-print-x.json")
	if err := os.WriteFile(notItem, []byte(`{"unreadable":"x","rejected":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Requeue(filepath.Base(notItem)); err == nil {
		t.Error("a file that is not an item was put back")
	}
}

func TestClearRejectedDeletesOnlyTheRefused(t *testing.T) {
	s, _ := newStore(t)
	if n, err := s.ClearRejected(); n != 0 || err != nil {
		t.Errorf("an empty outbox: %d, %v", n, err)
	}
	s.put(t, "print", "waits", "https://api.example", "")
	if err := os.MkdirAll(filepath.Join(s.Dir, "rejected"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1-print-a.json", "2-print-b.json"} {
		if err := os.WriteFile(filepath.Join(s.Dir, "rejected", n), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.ClearRejected(); n != 2 || err != nil {
		t.Errorf("ClearRejected: %d, %v", n, err)
	}
	if s.Count() != 1 || len(s.RejectedFiles()) != 0 {
		t.Errorf("left %d waiting, %d refused", s.Count(), len(s.RejectedFiles()))
	}
}

package fsx

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteAtomicReplacesTheFileAndLeavesNoTemp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	path := filepath.Join(dir, "item.json")
	for _, text := range []string{"one", "two"} {
		if err := WriteAtomic(path, []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if raw, _ := os.ReadFile(path); string(raw) != "two" {
		t.Errorf("content %q", raw)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("%d files: a temp file was left", len(entries))
	}
}

func TestALockIsExclusiveWithinTheProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	first, err := TryLock(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLock(path, 50*time.Millisecond); !errors.Is(err, ErrBusy) {
		t.Errorf("second lock: %v, want ErrBusy", err)
	}
	if err := first.Unlock(); err != nil {
		t.Fatal(err)
	}
	again, err := TryLock(path, 0)
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	if err := again.Unlock(); err != nil {
		t.Fatal(err)
	}
}

// TestHelperHoldLock is not a test: TestALockHeldByAnotherProcessIsBusy
// runs this binary again with LD_HOLD_LOCK set, and this holds the lock
// until stdin closes.
func TestHelperHoldLock(t *testing.T) {
	path := os.Getenv("LD_HOLD_LOCK")
	if path == "" {
		t.Skip("helper process only")
	}
	l, err := TryLock(path, 5*time.Second)
	if err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	fmt.Println("locked")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	if err := l.Unlock(); err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestALockHeldByAnotherProcessIsBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "LD_HOLD_LOCK="+path)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if line != "locked\n" {
		t.Fatalf("helper said %q", line)
	}
	if _, err := TryLock(path, 100*time.Millisecond); !errors.Is(err, ErrBusy) {
		t.Errorf("lock held by another process: %v, want ErrBusy", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	l, err := TryLock(path, 2*time.Second)
	if err != nil {
		t.Fatalf("after the other process let go: %v", err)
	}
	if err := l.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestWriteAtomicSharedWritesIntoAFolderItDoesNotOwn(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets", "new")
	path := filepath.Join(dir, "token")
	if err := WriteAtomicShared(path, []byte("t\n")); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "t\n" {
		t.Errorf("content %q", raw)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("%d files: a temp file was left", len(entries))
	}
}

func TestPrivateTreeMakesEveryFolderAndRefusesAPathOutsideTheRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	dir := filepath.Join(root, "outbox", "rejected")
	if err := PrivateTree(root, dir); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Fatalf("the folder was not made: %v", err)
	}
	if err := PrivateTree(root, root); err != nil {
		t.Errorf("the root itself: %v", err)
	}
	var unsafe *UnsafeDirError
	for _, outside := range []string{filepath.Dir(root), filepath.Join(filepath.Dir(root), "other")} {
		if err := PrivateTree(root, outside); !errors.As(err, &unsafe) {
			t.Errorf("PrivateTree(%s) = %v, want an UnsafeDirError", outside, err)
		}
	}
}

// A folder sync that fails after the rename leaves the new file in place
// and says so: the outbox takes such a file back before anyone reads it.
func TestAFailedFolderSyncIsReportedAfterTheRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "item.json")
	old := syncDir
	syncDir = func(string) error { return errors.New("input/output error") }
	t.Cleanup(func() { syncDir = old })
	if err := WriteAtomic(path, []byte("new")); !errors.Is(err, ErrNotDurable) {
		t.Fatalf("WriteAtomic = %v, want ErrNotDurable", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "new" {
		t.Errorf("after the failed sync: %q, %v; want the renamed file", raw, err)
	}
}

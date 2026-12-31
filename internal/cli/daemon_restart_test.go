//go:build !windows

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"hyla/internal/appdir"
	"hyla/internal/client"
)

// stuckHylad is a daemon of a test's that answers none: a process that
// runs, and a lock of Hyla's own holding its pid, as a hylad that is
// stuck on a lock or a program of its own leaves.
func stuckHylad(t *testing.T) int {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HYLA_HOME", filepath.Join(home, "hyla"))
	t.Setenv("HYLA_SOCKET", filepath.Join(home, "hyla", "hylad.sock"))
	t.Setenv("HYLA_CONFIG", filepath.Join(home, "config"))
	wait := exec.Command("/bin/sh", "-c", "sleep 60")
	if err := wait.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		wait.Process.Kill()
		wait.Wait()
	})
	holdLock(t, wait.Process.Pid)
	return wait.Process.Pid
}

// holdLock writes pid into hylad's lock and keeps it, as a hylad does
// while it runs.
func holdLock(t *testing.T, pid int) *os.File {
	t.Helper()
	if err := os.MkdirAll(appdir.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(appdir.Dir(), "hylad.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strconv.Itoa(pid)); err != nil {
		t.Fatal(err)
	}
	return f
}

// A service's restart that left a hylad answering none ends with it
// killed: it would keep the socket and the lock, and no second hylad
// starts over one that runs.
func TestEndLeftoverHyladKillsOneThatAnswersNone(t *testing.T) {
	pid := stuckHylad(t)
	if err := endLeftoverHylad(pid); err != nil {
		t.Fatal(err)
	}
	if client.Running(pid) {
		t.Fatalf("the hylad of pid %d runs still", pid)
	}
}

// A hylad of another pid is none of this call's: what its lock names is
// another daemon's, and it is left alone.
func TestEndLeftoverHyladLeavesAnotherPID(t *testing.T) {
	pid := stuckHylad(t)
	other := exec.Command("/bin/sh", "-c", "sleep 60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		other.Process.Kill()
		other.Wait()
	})
	if err := endLeftoverHylad(other.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if !client.Running(other.Process.Pid) {
		t.Fatalf("the process of pid %d was killed, and is no daemon of this lock's", other.Process.Pid)
	}
	if !client.Running(pid) {
		t.Fatalf("the hylad of pid %d was killed for another pid", pid)
	}
}

// Nothing was there: nothing to end.
func TestEndLeftoverHyladWithNone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HYLA_HOME", filepath.Join(home, "hyla"))
	t.Setenv("HYLA_SOCKET", filepath.Join(home, "hyla", "hylad.sock"))
	if err := endLeftoverHylad(0); err != nil {
		t.Fatal(err)
	}
}

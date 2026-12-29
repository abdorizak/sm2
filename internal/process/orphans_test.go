package process

import (
	"encoding/json"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/abdorizak/sm2/internal/ipc"
	"github.com/abdorizak/sm2/internal/paths"
)

// startStray launches a process outside any manager, as a crashed agent would
// leave it, and returns its pid and a channel closed when it exits.
func startStray(t *testing.T) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	return cmd.Process.Pid, exited
}

func writeRunning(t *testing.T, r procRecord) {
	t.Helper()
	data, _ := json.Marshal(map[string]procRecord{"a": r})
	if err := os.WriteFile(paths.RunningFile(), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupOrphansStopsRecordedProcess(t *testing.T) {
	newTestManager(t)
	pid, exited := startStray(t)
	writeRunning(t, procRecord{PID: pid, Identity: processIdentity(pid), KillTimeoutMs: 2000})
	CleanupOrphans(zerolog.Nop())
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("orphan still running")
	}
}

func TestCleanupOrphansSparesReusedPid(t *testing.T) {
	newTestManager(t)
	pid, exited := startStray(t)
	writeRunning(t, procRecord{PID: pid, Identity: "some earlier process", KillTimeoutMs: 2000})
	CleanupOrphans(zerolog.Nop())
	select {
	case <-exited:
		t.Fatal("killed a process whose identity did not match")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestNothingLaunchesAfterStopAll(t *testing.T) {
	m := newTestManager(t)
	if err := m.Start(ipc.AppSpec{Name: "a", Dir: t.TempDir(), Command: "exec sleep 60"}); err != nil {
		t.Fatal(err)
	}
	m.StopAll()
	if err := m.Start(ipc.AppSpec{Name: "b", Command: "exec sleep 60"}); err == nil {
		t.Error("Start succeeded after StopAll")
	}
	if err := m.Restart("a", "", false, nil); err == nil {
		t.Error("Restart succeeded after StopAll")
	}
	if _, ok := m.ActiveSpecs(); ok {
		t.Error("ActiveSpecs reported a valid list after StopAll")
	}
}

// Restart also revives stopped apps, so the saved list must pick them up.
func TestRestartOfStoppedAppIsSaved(t *testing.T) {
	m := newTestManager(t)
	var saved []ipc.AppSpec
	m.SetOnChange(func() { saved, _ = m.ActiveSpecs() })
	if err := m.Start(ipc.AppSpec{Name: "a", Dir: t.TempDir(), Command: "exec sleep 60"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop("a", ""); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 0 {
		t.Fatalf("stopped app still saved: %v", saved)
	}
	if err := m.Restart("a", "", false, nil); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 {
		t.Fatalf("saved %d apps after restart, want 1", len(saved))
	}
}

package process

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/abdorizak/sm2/internal/ipc"
	"github.com/abdorizak/sm2/internal/paths"
)

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	t.Setenv("SM2_HOME", t.TempDir())
	if err := paths.Ensure(); err != nil {
		t.Fatal(err)
	}
	m := NewManager(zerolog.Nop(), nil)
	t.Cleanup(m.StopAll)
	return m
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A manual restart while an auto-restart is pending must not launch twice.
func TestRestartDuringBackoffLaunchesOnce(t *testing.T) {
	m := newTestManager(t)
	dir := t.TempDir()
	err := m.Start(ipc.AppSpec{
		Name: "a", Dir: dir, Restart: "always", RestartDelayMs: 500,
		Command: "echo run >> runs; [ -f ok ] || exit 1; exec sleep 60",
	})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := m.get("a")
	waitFor(t, "backoff", func() bool { return a.status().State == StateRestarting })
	if err := os.WriteFile(filepath.Join(dir, "ok"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.Restart("a", "", false, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // let the pending auto-restart fire
	if n := countLines(t, filepath.Join(dir, "runs")); n != 2 {
		t.Fatalf("launched %d times, want 2 (first run + manual restart)", n)
	}
}

// Overlapping restarts must leave exactly one process alive.
func TestConcurrentRestartsLeaveOneProcess(t *testing.T) {
	m := newTestManager(t)
	dir := t.TempDir()
	err := m.Start(ipc.AppSpec{
		Name: "a", Dir: dir, Command: "echo $$ >> pids; exec sleep 60",
	})
	if err != nil {
		t.Fatal(err)
	}
	pids := filepath.Join(dir, "pids")
	waitFor(t, "first launch", func() bool { return countLines(t, pids) == 1 })

	a, _ := m.get("a")
	seen := map[int]bool{a.status().PID: true}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.Restart("a", "", false, nil)
			mu.Lock()
			seen[a.status().PID] = true
			mu.Unlock()
		}()
	}
	wg.Wait()

	current := a.status().PID
	for pid := range seen {
		if pid == 0 || pid == current {
			continue
		}
		p, _ := os.FindProcess(pid)
		if err := p.Signal(syscall.Signal(0)); err == nil {
			t.Errorf("pid %d still alive alongside current pid %d", pid, current)
		}
	}
}

func TestBaseEnv(t *testing.T) {
	m := newTestManager(t)
	err := m.Start(ipc.AppSpec{
		Name: "a", Dir: t.TempDir(), Command: `echo "$A-$B"; exec sleep 60`,
		BaseEnv: []string{"PATH=" + os.Getenv("PATH"), "A=base", "B=base"},
		Env:     map[string]string{"B": "override"},
	})
	if err != nil {
		t.Fatal(err)
	}
	logHas := func(want string) func() bool {
		return func() bool {
			data, _ := os.ReadFile(paths.StdoutLog("a"))
			return strings.Contains(string(data), want)
		}
	}
	waitFor(t, "base env with override", logHas("base-override"))

	saves := 0
	m.SetOnChange(func() { saves++ })
	fresh := []string{"PATH=" + os.Getenv("PATH"), "A=fresh"}
	if err := m.Restart("a", "", true, fresh); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "refreshed env", logHas("fresh-override"))
	if saves != 1 {
		t.Errorf("--update-env triggered %d saves, want 1", saves)
	}
	specs, _ := m.ActiveSpecs()
	if got := specs[0].BaseEnv; len(got) != 2 || got[1] != "A=fresh" {
		t.Errorf("saved base env = %v, want the refreshed one", got)
	}
}

// Stop must wait for (and if needed kill) the whole process group: the shell
// dies on SIGTERM while a child that ignores it lives on.
func TestStopKillsWholeGroup(t *testing.T) {
	m := newTestManager(t)
	err := m.Start(ipc.AppSpec{
		Name: "a", Dir: t.TempDir(), KillTimeoutMs: 300,
		Command: "(trap '' TERM; exec sleep 60) & wait",
	})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := m.get("a")
	pid := a.status().PID
	time.Sleep(200 * time.Millisecond) // let the subshell install its trap
	if err := m.Stop("a", ""); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pid, 0); err != syscall.ESRCH {
		t.Fatalf("process group %d still has members after stop (err=%v)", pid, err)
	}
	if st := a.status().State; st != StateStopped {
		t.Fatalf("state = %s, want STOPPED", st)
	}
}

func TestWatchIgnored(t *testing.T) {
	root := "/srv/my.github.io/node_modules_site"
	patterns := []string{".git", "node_modules", "dist", "src/gen", "*.log", "/srv/my.github.io/node_modules_site/abs"}
	cases := []struct {
		rel  string
		want bool
	}{
		{".", false}, // the root is never ignored, whatever its own path contains
		{"main.go", false},
		{"distributed/a.go", false},
		{"src/generic/a.go", false},
		{".github/workflows/ci.yml", false},
		{".git", true},
		{"a/node_modules/x/index.js", true},
		{"dist", true},
		{"src/gen/a.go", true},
		{"logs/app.log", true},
		{"abs/file", true},
		{"absolute", false},
	}
	for _, c := range cases {
		if got := watchIgnored(root, filepath.Join(root, c.rel), patterns); got != c.want {
			t.Errorf("watchIgnored(%q) = %v, want %v", c.rel, got, c.want)
		}
	}
}

// Restarts sm2 triggers itself (watch, memory, health) must not use up
// max_retries: a crash afterwards still gets restarted.
func TestTriggeredRestartsDoNotUseRetries(t *testing.T) {
	m := newTestManager(t)
	err := m.Start(ipc.AppSpec{
		Name: "a", Dir: t.TempDir(), MaxRetries: 2, RestartDelayMs: 10,
		Command: "exec sleep 60",
	})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := m.get("a")
	a.triggerRestart("file change")
	a.triggerRestart("file change")
	st := a.status()
	if st.Restarts != 2 || st.State != StateRunning {
		t.Fatalf("after triggered restarts: %+v", st)
	}
	_ = syscall.Kill(st.PID, syscall.SIGKILL)
	waitFor(t, "restart after crash", func() bool {
		now := a.status()
		return now.State == StateRunning && now.PID != st.PID && now.Restarts == 3
	})
}

// Stopping several slow apps takes about one kill timeout, not one each.
func TestStopAllIsConcurrent(t *testing.T) {
	m := newTestManager(t)
	for _, name := range []string{"a", "b", "c", "d"} {
		err := m.Start(ipc.AppSpec{
			Name: name, Dir: t.TempDir(), KillTimeoutMs: 500,
			Command: "trap '' TERM; while :; do sleep 1; done",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond) // let the shells install their traps
	began := time.Now()
	if err := m.Stop("all", ""); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 1500*time.Millisecond {
		t.Errorf("stopping 4 apps took %s, want about one 500ms kill timeout", took)
	}
	for _, st := range m.Status() {
		if st.State != StateStopped {
			t.Errorf("%s is %s after stop", st.Name, st.State)
		}
	}
}

package process

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/abdorizak/sm2/internal/ipc"
)

func TestScheduledRun(t *testing.T) {
	const yearly = "0 0 1 1 *" // never fires during the test
	for _, tt := range []struct {
		name, command, state string
	}{
		{"after success", "echo run >> runs", StateCompleted},
		{"after failure", "echo run >> runs; exit 3", StateFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestManager(t)
			dir := t.TempDir()
			runs := filepath.Join(dir, "runs")
			if err := m.Start(ipc.AppSpec{Name: "a", Dir: dir, Command: tt.command, Restart: "never", CronRestart: yearly}); err != nil {
				t.Fatal(err)
			}
			a, _ := m.get("a")
			ended := func() bool { return a.status().State == tt.state }
			waitFor(t, "first run to end", ended)
			a.scheduledRun()
			waitFor(t, "second run", func() bool { return countLines(t, runs) == 2 && ended() })

			if err := m.Stop("a", ""); err != nil {
				t.Fatal(err)
			}
			a.scheduledRun()
			time.Sleep(200 * time.Millisecond)
			if n := countLines(t, runs); n != 2 {
				t.Errorf("a stopped app ran on schedule (%d runs)", n)
			}
		})
	}
}

func TestWaitingScheduledAppIsRemembered(t *testing.T) {
	m := newTestManager(t)
	if err := m.Start(ipc.AppSpec{Name: "a", Command: "true", NoAutostart: true, CronRestart: "0 0 1 1 *"}); err != nil {
		t.Fatal(err)
	}
	if specs, _ := m.ActiveSpecs(); len(specs) != 1 {
		t.Error("app waiting for its schedule is not saved")
	}
}

// A finished app is listed again, but not run again, by agent restarts and
// config reloads.
func TestCompletedAppIsNotRerun(t *testing.T) {
	m := newTestManager(t)
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	spec := ipc.AppSpec{Name: "a", Dir: dir, Command: "echo run >> runs"}
	if err := m.Reconcile([]ipc.AppSpec{spec}); err != nil {
		t.Fatal(err)
	}
	a, _ := m.get("a")
	waitFor(t, "completion", a.completed)
	if err := m.Reconcile([]ipc.AppSpec{spec}); err != nil {
		t.Fatal(err)
	}

	saved, _ := m.ActiveSpecs()
	next := newTestManager(t) // the agent after a restart
	if err := next.StartMany(saved); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := next.Status()[0].State; got != StateCompleted {
		t.Errorf("state after agent restart = %s, want COMPLETED", got)
	}
	if n := countLines(t, runs); n != 1 {
		t.Errorf("ran %d times, want 1", n)
	}
	if err := next.Restart("a", "", false, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "manual restart to run it", func() bool { return countLines(t, runs) == 2 })
}

func TestAlwaysAppThatExhaustsRetriesFails(t *testing.T) {
	m := newTestManager(t)
	if err := m.Start(ipc.AppSpec{Name: "a", Command: "true", Restart: "always", MaxRetries: 1, RestartDelayMs: 10}); err != nil {
		t.Fatal(err)
	}
	a, _ := m.get("a")
	waitFor(t, "failure", func() bool { return a.status().State == StateFailed })
}

// An app registered with NoAutostart and later started by hand comes back
// after an agent restart; one that was never started does not.
func TestStartedNoAutostartAppComesBack(t *testing.T) {
	m := newTestManager(t)
	for _, name := range []string{"started", "waiting"} {
		if err := m.Start(ipc.AppSpec{Name: name, Command: "exec sleep 60", NoAutostart: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Restart("started", "", false, nil); err != nil {
		t.Fatal(err)
	}
	saved := m.Specs()
	next := newTestManager(t)
	if err := next.StartMany(saved); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"started": StateRunning, "waiting": StateStopped}
	for _, a := range next.Status() {
		if a.State != want[a.Name] {
			t.Errorf("%s is %s after agent restart, want %s", a.Name, a.State, want[a.Name])
		}
	}
}

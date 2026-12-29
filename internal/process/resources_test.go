package process

import (
	"testing"

	"github.com/abdorizak/sm2/internal/ipc"
)

func TestParseGroupsSumsMembers(t *testing.T) {
	out := "  100  1.5  2048\n  100  0.5  1024\n  200  3.0   512\nbogus line\n\n"
	g := parseGroups(out)
	if u := g[100]; u.cpu != 2.0 || u.rss != 3072*1024 {
		t.Errorf("group 100 = %+v", u)
	}
	if u := g[200]; u.cpu != 3.0 || u.rss != 512*1024 {
		t.Errorf("group 200 = %+v", u)
	}
	if len(g) != 2 {
		t.Errorf("got %d groups, want 2", len(g))
	}
}

// Memory is reported for the whole app, not just the shell that wraps it.
func TestStatusMeasuresChildren(t *testing.T) {
	m := newTestManager(t)
	err := m.Start(ipc.AppSpec{Name: "a", Dir: t.TempDir(), Command: "sleep 60 & sleep 60 & wait"})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := m.get("a")
	pid := a.status().PID
	waitFor(t, "children counted", func() bool {
		whole := sampleGroups()[pid].rss
		_, got := sampleResources(pid)
		return whole > 0 && got == whole && len(m.Status()) == 1 && m.Status()[0].MemoryBytes > 0
	})
}

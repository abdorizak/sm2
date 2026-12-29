package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveTarget(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	for name, mode := range map[string]os.FileMode{
		"app.js": 0o644, "worker.py": 0o644, "my job.sh": 0o644, "api": 0o755, "plain": 0o644,
		"ecosystem.config.js": 0o644, "sm2.yaml": 0o644,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"node", "python3", "bash", "bun"} {
		if err := os.WriteFile(filepath.Join(bin, p), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	abs := filepath.Join(dir, "app.js")

	tests := []struct {
		args         string // "|"-separated
		name, interp string
		want         startTarget
		err          string
	}{
		{args: "app.js", want: startTarget{"app", "node app.js"}},
		{args: abs, want: startTarget{"app", "node " + abs}},
		{args: "worker.py|--full|a b", want: startTarget{"worker", "python3 worker.py --full 'a b'"}},
		{args: "my job.sh", want: startTarget{"my job", "bash 'my job.sh'"}},
		{args: "app.js", name: "web", interp: "bun", want: startTarget{"web", "bun app.js"}},
		{args: "api", want: startTarget{"api", "./api"}},
		// An app that shares a file's name keeps its explicit command.
		{args: "api|./api", want: startTarget{"api", "./api"}},
		{args: "api|npm|start", want: startTarget{"api", "npm start"}},
		{args: "app.js|node|app.js", want: startTarget{"app.js", "node app.js"}},
		{args: "abdorizak.dev|npm|start", want: startTarget{"abdorizak.dev", "npm start"}},
		{args: "npm|start", name: "web", want: startTarget{"web", "npm start"}},

		{args: "web", err: "provide a command"},
		{args: "nope.js", err: "not found"},
		{args: "web", interp: "node", err: "needs a script file"},
		{args: "ecosystem.config.js", err: "sm2 import"},
		{args: "sm2.yaml", err: "config reload"},
		{args: "plain", err: "not executable"},
		{args: "app.js", interp: "deno", err: "not on your PATH"},
	}
	for _, tt := range tests {
		got, err := resolveTarget(strings.Split(tt.args, "|"), tt.name, tt.interp, dir)
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("%s: err = %v, want %q", tt.args, err, tt.err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("%s: got %+v, %v; want %+v", tt.args, got, err, tt.want)
		}
	}
}

package agent

import (
	"syscall"
	"testing"
)

func TestParseSignal(t *testing.T) {
	ok := map[string]syscall.Signal{
		"": syscall.SIGTERM, "HUP": syscall.SIGHUP, "sigusr1": syscall.SIGUSR1,
		"SIGKILL": syscall.SIGKILL, "9": syscall.SIGKILL, "15": syscall.SIGTERM,
	}
	for in, want := range ok {
		if got, err := parseSignal(in); err != nil || got != want {
			t.Errorf("parseSignal(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"0", "-1", "65", "9999", "NOPE"} {
		if _, err := parseSignal(in); err == nil {
			t.Errorf("parseSignal(%q) should fail", in)
		}
	}
}

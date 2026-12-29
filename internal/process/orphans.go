package process

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/abdorizak/sm2/internal/paths"
)

// procRecord identifies a launched process, so an agent that starts after a
// crash can find the processes its predecessor left behind.
type procRecord struct {
	PID           int    `json:"pid"`
	Identity      string `json:"identity"` // guards against pid reuse
	KillTimeoutMs int64  `json:"kill_timeout_ms"`
}

// procTable persists the currently running processes, keyed by app name.
type procTable struct {
	logger zerolog.Logger
	mu     sync.Mutex
	procs  map[string]procRecord
}

func (t *procTable) add(name string, pid int, killTimeout time.Duration) {
	id := processIdentity(pid)
	if id == "" {
		return // already gone
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.procs[name] = procRecord{PID: pid, Identity: id, KillTimeoutMs: killTimeout.Milliseconds()}
	t.writeLocked()
}

// remove forgets name's process, unless a newer one has replaced it.
func (t *procTable) remove(name string, pid int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.procs[name].PID != pid {
		return
	}
	delete(t.procs, name)
	t.writeLocked()
}

func (t *procTable) writeLocked() {
	data, err := json.MarshalIndent(t.procs, "", "  ")
	if err == nil {
		err = paths.WritePrivate(paths.RunningFile(), data)
	}
	if err != nil {
		t.logger.Warn().Err(err).Msg("could not record running processes")
	}
}

// processIdentity returns a value that is stable for the life of a process and
// differs for any later process reusing its pid. Empty if there is no such
// process.
func processIdentity(pid int) string {
	if runtime.GOOS == "linux" {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return ""
		}
		// Fields follow the parenthesized command name, which may itself
		// contain spaces and parentheses. starttime is field 22 overall.
		s := string(stat)
		fields := strings.Fields(s[strings.LastIndex(s, ")")+1:])
		if len(fields) < 20 {
			return ""
		}
		boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
		return strings.TrimSpace(string(boot)) + ":" + fields[19]
	}
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC") // comparable across agents
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// CleanupOrphans stops processes left running by an agent that died without
// shutting down, so relaunching their apps does not create duplicates. Only a
// process whose identity still matches its record is touched. Call it before
// launching anything, while holding the agent lock.
func CleanupOrphans(logger zerolog.Logger) {
	data, err := os.ReadFile(paths.RunningFile())
	if err != nil {
		return
	}
	var procs map[string]procRecord
	if err := json.Unmarshal(data, &procs); err != nil {
		logger.Warn().Err(err).Msg("could not parse running-process file")
		return
	}
	var wg sync.WaitGroup
	for name, p := range procs {
		if p.PID <= 1 || p.Identity == "" || processIdentity(p.PID) != p.Identity {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			logger.Warn().Str("app", name).Int("pid", p.PID).Msg("stopping process left by a previous agent")
			stopGroup(p.PID, time.Duration(p.KillTimeoutMs)*time.Millisecond)
		}()
	}
	wg.Wait()
}

// stopGroup terminates a process group that is not our child: SIGTERM, then
// SIGKILL once grace has passed.
func stopGroup(pgid int, grace time.Duration) {
	gone := func(wait time.Duration) bool {
		for deadline := time.Now().Add(wait); ; time.Sleep(50 * time.Millisecond) {
			if syscall.Kill(-pgid, 0) == syscall.ESRCH {
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	if gone(grace) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	gone(2 * time.Second)
}

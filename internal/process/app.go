package process

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/abdorizak/sm2/internal/events"
	"github.com/abdorizak/sm2/internal/ipc"
	"github.com/abdorizak/sm2/internal/paths"
)

// Process states.
const (
	StateStarting   = "STARTING"
	StateRunning    = "RUNNING"
	StateStopped    = "STOPPED"
	StateFailed     = "FAILED"
	StateCompleted  = "COMPLETED" // finished successfully; not restarted by policy
	StateRestarting = "RESTARTING"
)

const (
	defaultKillGrace = 5 * time.Second
	defaultBackoff   = 1 * time.Second
	maxBackoff       = 30 * time.Second
)

var errShuttingDown = errors.New("agent is shutting down")

// defaultWatchIgnore are always skipped by the file watcher.
var defaultWatchIgnore = []string{".git", "node_modules", "__pycache__", ".sm2"}

// agentUser is the user the agent (and therefore every managed process) runs as.
var agentUser = resolveUser()

func resolveUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	return "-"
}

// shortDuration renders a duration compactly: 30s, 5m, 3h, 12D.
func shortDuration(d time.Duration) string {
	s := int64(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 86400:
		return fmt.Sprintf("%dh", s/3600)
	default:
		return fmt.Sprintf("%dD", s/86400)
	}
}

// app is a single managed application. It is safe for concurrent use.
type app struct {
	id     int
	spec   ipc.AppSpec
	logger zerolog.Logger
	sink   events.Sink
	procs  *procTable
	saved  func() // called, without locks, when a run ends or begins on its own

	// opMu serializes start/stop/restart so overlapping operations cannot each
	// launch a process. Acquire it before mu.
	opMu sync.Mutex

	mu         sync.Mutex
	cmd        *exec.Cmd
	state      string
	pid        int
	restarts   int
	startedAt  time.Time
	stopping   bool
	restarting bool
	retired    bool     // the agent is shutting down; never launch again
	baseEnv    []string // inherited environment; nil means the agent's own
	unstable   int      // restarts after an exit, counted against MaxRetries; with MinUptimeMs, only consecutive quick ones
	health     string   // healthy | unhealthy | "" (no check, or none since launch)
	healthErr  string

	quit      chan struct{}
	closeOnce sync.Once
}

func newApp(spec ipc.AppSpec, logger zerolog.Logger, sink events.Sink, procs *procTable, saved func()) *app {
	if sink == nil {
		sink = events.Noop{}
	}
	// The base env can change at runtime (--update-env), so it lives outside
	// spec, which stays immutable and safe to read without the lock.
	baseEnv := spec.BaseEnv
	spec.BaseEnv = nil
	state := StateStopped
	if spec.Completed {
		state = StateCompleted
		spec.Completed = false
	}
	spec.Started = false
	a := &app{
		spec:    spec,
		baseEnv: baseEnv,
		logger:  logger.With().Str("app", spec.Name).Logger(),
		sink:    sink,
		procs:   procs,
		state:   state,
		saved:   saved,
		quit:    make(chan struct{}),
	}
	a.startMonitors()
	return a
}

// startMonitors launches the optional per-app supervisors (memory guard, file
// watcher, cron restart). They run until close() is called.
func (a *app) startMonitors() {
	if a.spec.MaxMemoryBytes > 0 {
		go a.monitorMemory()
	}
	if a.spec.Watch {
		go a.monitorWatch()
	}
	if a.spec.HealthCheck != "" {
		go a.monitorHealth()
	}
	if a.spec.CronRestart != "" {
		sched, err := parseCron(a.spec.CronRestart)
		if err != nil {
			a.logger.Error().Err(err).Str("cron", a.spec.CronRestart).Msg("invalid cron; ignoring")
		} else {
			go a.monitorCron(sched)
		}
	}
}

// close stops the app's background monitors. Call after the final stop().
func (a *app) close() {
	a.closeOnce.Do(func() { close(a.quit) })
}

func (a *app) killTimeout() time.Duration {
	if a.spec.KillTimeoutMs > 0 {
		return time.Duration(a.spec.KillTimeoutMs) * time.Millisecond
	}
	return defaultKillGrace
}

func (a *app) backoff(restarts int) time.Duration {
	base := defaultBackoff
	if a.spec.RestartDelayMs > 0 {
		base = time.Duration(a.spec.RestartDelayMs) * time.Millisecond
	}
	if !a.spec.ExpBackoff {
		return base
	}
	exp := restarts - 1
	if exp < 0 {
		exp = 0
	}
	if exp > 6 {
		exp = 6 // cap the shift
	}
	d := base * time.Duration(1<<uint(exp))
	if d > maxBackoff {
		d = maxBackoff
	}
	return d
}

// emit publishes a lifecycle event. Call it without holding a.mu.
func (a *app) emit(t events.Type, msg string) {
	a.sink.Emit(events.Event{Type: t, App: a.spec.Name, Message: msg, Time: time.Now()})
}

// start launches the process for the first time.
func (a *app) start() error {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.mu.Lock()
	a.stopping = false
	err := a.launchLocked()
	a.mu.Unlock()
	if err == nil {
		a.emit(events.AppStarted, "")
	}
	return err
}

// launchLocked spawns the process. Caller must hold a.mu.
func (a *app) launchLocked() error {
	if a.retired {
		return errShuttingDown
	}
	a.state = StateStarting

	stdout, err := os.OpenFile(paths.StdoutLog(a.spec.Name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		a.state = StateFailed
		return err
	}
	stderr, err := os.OpenFile(paths.StderrLog(a.spec.Name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		stdout.Close()
		a.state = StateFailed
		return err
	}

	env, err := a.environ()
	if err != nil {
		stdout.Close()
		stderr.Close()
		a.state = StateFailed
		return err
	}

	cmd := exec.Command("sh", "-c", a.spec.Command)
	cmd.Dir = a.spec.Dir
	cmd.Env = env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Run in its own process group so we can signal the whole tree.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		stdout.Close()
		stderr.Close()
		a.state = StateFailed
		return err
	}

	a.cmd = cmd
	a.pid = cmd.Process.Pid
	a.state = StateRunning
	a.startedAt = time.Now()
	a.health, a.healthErr = "", ""
	a.procs.add(a.spec.Name, a.pid, a.killTimeout())
	a.logger.Info().Int("pid", a.pid).Str("command", a.spec.Command).Msg("started")

	go func() {
		werr := cmd.Wait()
		stdout.Close()
		stderr.Close()
		a.onExit(cmd, werr)
	}()
	return nil
}

// onExit handles a process that has terminated, applying the restart policy.
func (a *app) onExit(cmd *exec.Cmd, werr error) {
	a.mu.Lock()
	a.procs.remove(a.spec.Name, cmd.Process.Pid)
	if a.cmd != cmd {
		// This exit belongs to a superseded process; ignore.
		a.mu.Unlock()
		return
	}
	a.pid = 0

	if a.stopping {
		a.state = StateStopped
		// A manual restart drives stop/start itself and emits its own event.
		silent := a.restarting
		a.mu.Unlock()
		a.logger.Info().Msg("stopped")
		if !silent {
			a.emit(events.AppStopped, "")
		}
		return
	}

	// With min_uptime set (pm2's model), only quick consecutive crashes count
	// toward max_retries: a run that lasted min_uptime resets the streak.
	if a.spec.MinUptimeMs > 0 && time.Since(a.startedAt) >= time.Duration(a.spec.MinUptimeMs)*time.Millisecond {
		a.unstable = 0
	}
	if a.canRestartLocked(werr) {
		a.restarts++
		a.unstable++
		a.state = StateRestarting
		restarts := a.restarts
		delay := a.backoff(restarts)
		a.mu.Unlock()
		a.logger.Warn().Err(werr).Int("restarts", restarts).Dur("delay", delay).Msg("exited; restarting")

		time.Sleep(delay)

		a.mu.Lock()
		if a.cmd != cmd {
			// A manual or triggered restart already relaunched the app while
			// we were waiting; launching again would orphan that process.
			a.mu.Unlock()
			return
		}
		if a.stopping {
			a.state = StateStopped
			a.mu.Unlock()
			return
		}
		relaunchErr := a.launchLocked()
		if relaunchErr != nil {
			a.state = StateFailed
			a.logger.Error().Err(relaunchErr).Msg("restart failed")
		}
		a.mu.Unlock()
		if relaunchErr == nil {
			a.emit(events.AppRestarted, fmt.Sprintf("auto-restart #%d after exit", restarts))
		} else {
			a.emit(events.AppCrashed, "restart failed: "+relaunchErr.Error())
		}
		return
	}

	// A clean exit is success, unless the app was meant to run forever and
	// used up its retries.
	if werr == nil && a.spec.Restart != "always" {
		took := time.Since(a.startedAt)
		a.state = StateCompleted
		a.mu.Unlock()
		a.logger.Info().Dur("took", took).Msg("completed")
		a.saved()
		a.emit(events.AppCompleted, "finished in "+shortDuration(took))
		return
	}

	a.state = StateFailed
	a.mu.Unlock()
	a.logger.Error().Err(werr).Msg("exited; not restarting")
	a.saved()
	a.emit(events.AppCrashed, exitMessage(werr))
}

func exitMessage(werr error) string {
	if werr == nil {
		return "exited cleanly, but kept exiting until its retries ran out"
	}
	return werr.Error()
}

// canRestartLocked decides whether the policy allows another restart.
// Caller must hold a.mu.
func (a *app) canRestartLocked(werr error) bool {
	// Only restarts after an exit count against max_retries. a.restarts also
	// counts restarts sm2 triggered itself (watch, memory, health, cron), and
	// those must not use up the budget for real crashes.
	if a.spec.MaxRetries > 0 && a.unstable >= a.spec.MaxRetries {
		return false
	}
	switch a.spec.Restart {
	case "always":
		return true
	case "never":
		return false
	default: // "on-failure", or unset
		return werr != nil
	}
}

// retire prevents any further launch, including by a restart already underway.
func (a *app) retire() {
	a.mu.Lock()
	a.retired = true
	a.mu.Unlock()
}

// stop signals the process group and waits up to the kill timeout for every
// process in it to exit before sending SIGKILL.
func (a *app) stop() {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.stopOp()
}

// stopOp does the work of stop. Caller must hold a.opMu.
func (a *app) stopOp() {
	a.mu.Lock()
	a.stopping = true
	pid := a.pid
	if pid == 0 {
		a.state = StateStopped
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()

	// Negative pid targets the whole process group.
	_ = syscall.Kill(-pid, syscall.SIGTERM)

	// Wait for the whole group, not only its leader: a shell dies on SIGTERM
	// at once while the program it started is still shutting down. Returning
	// then would let a restart overlap the old process, and would never
	// escalate to SIGKILL if that process hangs.
	if a.waitGone(pid, a.killTimeout()) {
		return
	}
	a.logger.Warn().Msg("graceful stop timed out; sending SIGKILL")
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	a.waitGone(pid, 2*time.Second)
}

// waitGone waits up to d for the process pid to be reaped and for its process
// group to empty. It reports whether both happened.
func (a *app) waitGone(pid int, d time.Duration) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(20 * time.Millisecond) {
		a.mu.Lock()
		reaped := a.pid != pid
		a.mu.Unlock()
		if reaped && syscall.Kill(-pid, 0) == syscall.ESRCH {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// restart stops then starts the process. reset zeroes the restart counter
// (manual restarts); reason is reported in the emitted event.
func (a *app) restart(reset bool, reason string) error {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	return a.restartOp(reset, reason)
}

// restartOp does the work of restart. Caller must hold a.opMu.
func (a *app) restartOp(reset bool, reason string) error {
	a.mu.Lock()
	a.restarting = true
	a.mu.Unlock()

	a.stopOp()

	a.mu.Lock()
	a.stopping = false
	a.restarting = false
	if reset {
		a.restarts, a.unstable = 0, 0
	}
	err := a.launchLocked()
	a.mu.Unlock()

	if err == nil {
		a.emit(events.AppRestarted, reason)
	}
	return err
}

// scheduledRun is called when the cron schedule matches. It restarts a running
// app, and starts one that has finished, failed or not run yet
// (--no-autostart). An app the user stopped stays stopped.
func (a *app) scheduledRun() {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	if a.running() {
		a.triggerRestartOp("cron schedule")
		return
	}
	a.mu.Lock()
	if a.stopping {
		a.mu.Unlock()
		return
	}
	a.restarts, a.unstable = 0, 0 // each run gets its full retry budget
	err := a.launchLocked()
	a.mu.Unlock()
	a.saved()
	// No "started" event: the run reports its own outcome when it ends.
	if err != nil {
		a.logger.Error().Err(err).Msg("scheduled run failed to start")
		a.emit(events.AppCrashed, "scheduled run failed to start: "+err.Error())
	}
}

// triggerRestart is used by the monitors (memory/watch/health); it only acts on
// a running app and counts the restart without resetting the counter.
func (a *app) triggerRestart(reason string) {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.triggerRestartOp(reason)
}

// triggerRestartOp does the work of triggerRestart. Caller must hold a.opMu.
func (a *app) triggerRestartOp(reason string) {
	if !a.running() {
		return
	}
	a.mu.Lock()
	if a.stopping {
		// Being stopped; don't bring it back.
		a.mu.Unlock()
		return
	}
	a.restarts++
	a.mu.Unlock()
	a.logger.Info().Str("reason", reason).Msg("triggered restart")
	if err := a.restartOp(false, reason); err != nil {
		a.logger.Error().Err(err).Msg("triggered restart failed")
	}
}

// reset zeroes the restart counter for a stopped/failed app.
func (a *app) reset() {
	a.mu.Lock()
	a.restarts, a.unstable = 0, 0
	a.mu.Unlock()
}

// signal sends sig to the app's process group.
func (a *app) signal(sig syscall.Signal) error {
	a.mu.Lock()
	pid := a.pid
	a.mu.Unlock()
	if pid == 0 {
		return fmt.Errorf("app %q is not running", a.spec.Name)
	}
	return syscall.Kill(-pid, sig)
}

// status returns the app's snapshot including its resource use.
func (a *app) status() ipc.AppStatus {
	st := a.snapshot()
	// Sampled outside the lock; ps can take tens of ms.
	if st.State == StateRunning && st.PID > 0 {
		st.CPUPercent, st.MemoryBytes = sampleResources(st.PID)
	}
	return st
}

// snapshot returns the app's status without resource use, which costs a ps
// call; callers reporting on many apps sample once and fill it in themselves.
func (a *app) snapshot() ipc.AppStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := ipc.AppStatus{
		ID:        a.id,
		Name:      a.spec.Name,
		Namespace: a.spec.Namespace,
		State:     a.state,
		PID:       a.pid,
		Restarts:  a.restarts,
		User:      agentUser,
		Watching:  a.spec.Watch,
		Command:   a.spec.Command,
	}
	if a.state == StateRunning {
		st.Health, st.HealthError = a.health, a.healthErr
		st.Uptime = shortDuration(time.Since(a.startedAt))
	}
	return st
}

func (a *app) describe() ipc.AppDetail {
	st := a.status()
	a.mu.Lock()
	spec := a.spec
	a.mu.Unlock()
	return ipc.AppDetail{
		Status:    st,
		Spec:      spec,
		StdoutLog: paths.StdoutLog(spec.Name),
		StderrLog: paths.StderrLog(spec.Name),
	}
}

func (a *app) running() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch a.state {
	case StateRunning, StateStarting, StateRestarting:
		return true
	default:
		return false
	}
}

// active reports whether the app should be remembered across agent restarts —
// true unless it was deliberately stopped. An app registered to wait for its
// first scheduled run counts; one that is mid-restart is not really stopped.
func (a *app) active() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state != StateStopped || a.restarting ||
		(a.spec.CronRestart != "" && !a.stopping)
}

// completed reports whether the app finished its work and is not due to run.
func (a *app) completed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state == StateCompleted
}

// ---- monitors ----

// monitorMemory restarts the app when its resident memory exceeds the limit.
func (a *app) monitorMemory() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.quit:
			return
		case <-ticker.C:
			a.mu.Lock()
			pid := a.pid
			running := a.state == StateRunning
			a.mu.Unlock()
			if !running || pid == 0 {
				continue
			}
			if _, rss := sampleResources(pid); rss > a.spec.MaxMemoryBytes {
				a.triggerRestart(fmt.Sprintf("memory %s over limit %s",
					humanBytes(rss), humanBytes(a.spec.MaxMemoryBytes)))
			}
		}
	}
}

// monitorWatch restarts the app when a watched file changes (polling).
func (a *app) monitorWatch() {
	roots := a.spec.WatchPaths
	if len(roots) == 0 {
		dir := a.spec.Dir
		if dir == "" {
			if wd, err := os.Getwd(); err == nil {
				dir = wd
			}
		}
		roots = []string{dir}
	}

	last := a.scanMtime(roots)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.quit:
			return
		case <-ticker.C:
			if cur := a.scanMtime(roots); cur.After(last) {
				last = cur
				a.triggerRestart("file change")
			}
		}
	}
}

func (a *app) scanMtime(roots []string) time.Time {
	var newest time.Time
	ignore := append(append([]string{}, defaultWatchIgnore...), a.spec.IgnoreWatch...)
	for _, root := range roots {
		if root == "" {
			continue
		}
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if watchIgnored(root, p, ignore) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
			return nil
		})
	}
	return newest
}

// watchIgnored reports whether path p, found under root, matches an ignore
// pattern. Patterns match whole path components below the root ("dist",
// "src/gen"), never a substring, so "dist" leaves "distributed" alone and a
// root that itself lives under e.g. "my.github.io" is still watched. A pattern
// without a slash may also be a glob on the file name ("*.log"); an absolute
// pattern matches that path and everything below it.
func watchIgnored(root, p string, patterns []string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." {
		return false
	}
	rel = filepath.ToSlash(rel)
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if filepath.IsAbs(pat) {
			pat = filepath.Clean(pat)
			if p == pat || strings.HasPrefix(p, pat+string(filepath.Separator)) {
				return true
			}
			continue
		}
		pat = strings.Trim(filepath.ToSlash(pat), "/")
		if pat == "" {
			continue
		}
		if strings.Contains("/"+rel+"/", "/"+pat+"/") {
			return true
		}
		if !strings.Contains(pat, "/") {
			if ok, _ := filepath.Match(pat, filepath.Base(p)); ok {
				return true
			}
		}
	}
	return false
}

// monitorCron runs the app whenever the cron schedule matches.
func (a *app) monitorCron(sched cronSchedule) {
	var last time.Time // the last minute checked
	for {
		next := time.Now().Truncate(time.Minute).Add(time.Minute)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-a.quit:
			timer.Stop()
			return
		case <-timer.C:
			// Check each minute once. If the clock is stepped back, the timer
			// fires inside a minute that was already checked; without this the
			// schedule would run twice.
			now := time.Now().Truncate(time.Minute)
			if !now.After(last) {
				continue
			}
			last = now
			if sched.match(now) {
				a.scheduledRun()
			}
		}
	}
}

// environ builds the process environment, lowest priority first: a base
// (captured from the caller's shell, or the agent's environment if none was,
// minus FilterEnv), the app's env files (re-read on every launch, so edits apply on restart), the instance
// index, then the app's explicit overrides. For duplicate keys the last one
// wins. Caller must hold a.mu.
func (a *app) environ() ([]string, error) {
	base := a.baseEnv
	if base == nil {
		base = os.Environ()
	}
	env := filterEnv(base, a.spec.FilterEnv)
	if len(a.spec.EnvFiles) > 0 {
		pairs, err := loadEnvFiles(a.spec.EnvFiles)
		if err != nil {
			return nil, err
		}
		env = append(env, pairs...)
	}
	// pm2-compatible instance index, so code like
	// `if (process.env.NODE_APP_INSTANCE === "0")` keeps working.
	idx := fmt.Sprint(a.spec.Instance)
	env = append(env, "NODE_APP_INSTANCE="+idx, "SM2_INSTANCE="+idx)
	if v := a.spec.InstanceVar; v != "" {
		env = append(env, v+"="+idx)
	}
	for k, v := range a.spec.Env {
		env = append(env, k+"="+v)
	}
	return env, nil
}

// setBaseEnv refreshes the inherited environment used on the next launch.
func (a *app) setBaseEnv(env []string) {
	a.mu.Lock()
	a.baseEnv = env
	a.mu.Unlock()
}

// savedSpec returns the spec including the current base environment, for
// persisting the app so it relaunches with the same environment.
func (a *app) savedSpec() ipc.AppSpec {
	a.mu.Lock()
	defer a.mu.Unlock()
	spec := a.spec
	spec.BaseEnv = a.baseEnv
	spec.Completed = a.state == StateCompleted
	spec.Started = spec.NoAutostart && (a.state == StateRunning || a.state == StateRestarting)
	return spec
}

// humanBytes renders a byte count compactly (e.g. 18.4MB).
func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%dB", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(b)/float64(div), "KMGTPE"[exp])
}

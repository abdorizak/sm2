// Package process implements the sm2 process manager: launching,
// supervising, restarting and reporting on managed applications.
package process

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"syscall"

	"github.com/rs/zerolog"

	"github.com/abdorizak/sm2/internal/events"
	"github.com/abdorizak/sm2/internal/ipc"
)

// Manager owns the set of running applications.
type Manager struct {
	logger zerolog.Logger
	sink   events.Sink
	procs  *procTable

	mu       sync.Mutex
	closed   bool // set by StopAll; nothing may be launched afterwards
	apps     map[string]*app
	nextID   int
	onChange func() // called (without the lock) after the process set changes
}

// SetOnChange registers a callback invoked after the managed set changes
// (start/stop/delete/reconcile). Used by the agent to auto-save live state.
func (m *Manager) SetOnChange(fn func()) {
	m.mu.Lock()
	m.onChange = fn
	m.mu.Unlock()
}

// changed runs the callback. Apps call it from their own goroutines when a run
// ends, possibly while SetOnChange is being called, so the field is read under
// the lock; the callback itself runs without it.
func (m *Manager) changed() {
	m.mu.Lock()
	fn := m.onChange
	m.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// ActiveSpecs returns the specs of apps that are not deliberately stopped —
// i.e. what should be running. Used for auto-save / auto-resurrect. ok is false
// once StopAll has begun, when the states no longer reflect what should run.
func (m *Manager) ActiveSpecs() (specs []ipc.AppSpec, ok bool) {
	m.mu.Lock()
	ok = !m.closed
	out := make([]ipc.AppSpec, 0, len(m.apps))
	for _, a := range m.apps {
		if a.active() {
			out = append(out, a.savedSpec())
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, ok
}

// NewManager returns an empty process manager. Lifecycle events are emitted to
// sink; pass events.Noop{} (or nil) for none.
func NewManager(logger zerolog.Logger, sink events.Sink) *Manager {
	if sink == nil {
		sink = events.Noop{}
	}
	return &Manager{
		logger: logger,
		sink:   sink,
		procs:  &procTable{logger: logger, procs: make(map[string]procRecord)},
		apps:   make(map[string]*app),
	}
}

// Start registers and launches an application. It errors if an app with the
// same name is already running. A spec with NoAutostart is registered but not
// launched.
func (m *Manager) Start(spec ipc.AppSpec) error {
	if spec.Name == "" {
		return fmt.Errorf("app name is required")
	}
	if spec.Command == "" {
		return fmt.Errorf("command is required")
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errShuttingDown
	}
	if existing, ok := m.apps[spec.Name]; ok && existing.running() {
		m.mu.Unlock()
		return fmt.Errorf("app %q is already running", spec.Name)
	}
	id := m.nextID
	if old, ok := m.apps[spec.Name]; ok {
		id = old.id // keep the same id when replacing an app by name
		old.close() // replace any stopped instance and its monitors
	} else {
		m.nextID++
	}
	a := newApp(spec, m.logger, m.sink, m.procs, m.changed)
	a.id = id
	m.apps[spec.Name] = a
	m.mu.Unlock()

	var startErr error
	if (!spec.NoAutostart || spec.Started) && !spec.Completed {
		startErr = a.start()
	}
	m.changed()
	return startErr
}

// Stop terminates the targeted application(s).
func (m *Manager) Stop(name, namespace string) error {
	apps, err := m.resolve(name, namespace)
	if err != nil {
		return err
	}
	stopEach(apps)
	m.changed()
	return nil
}

// stopEach stops apps at the same time, so stopping many costs one kill
// timeout rather than one per app. (Restart stays one at a time on purpose:
// that keeps the other instances of an app serving while each is replaced.)
func stopEach(apps []*app) {
	var wg sync.WaitGroup
	for _, a := range apps {
		wg.Add(1)
		go func(a *app) {
			defer wg.Done()
			a.stop()
		}(a)
	}
	wg.Wait()
}

// Restart restarts the targeted application(s). When updateEnv is true, the
// app's inherited environment is refreshed from env before relaunching.
func (m *Manager) Restart(name, namespace string, updateEnv bool, env []string) error {
	apps, err := m.resolve(name, namespace)
	if err != nil {
		return err
	}
	reason := "manual restart"
	if updateEnv {
		reason = "manual restart (env refreshed)"
	}
	var errs []error
	for _, a := range apps {
		if updateEnv {
			a.setBaseEnv(env)
		}
		if err := a.restart(true, reason); err != nil {
			errs = append(errs, err)
		}
	}
	// Always save: this may have revived a stopped app or refreshed its env.
	m.changed()
	return errors.Join(errs...)
}

// Delete stops the targeted application(s) and forgets them.
func (m *Manager) Delete(name, namespace string) error {
	apps, err := m.resolve(name, namespace)
	if err != nil {
		return err
	}
	stopEach(apps)
	for _, a := range apps {
		a.close()
		m.mu.Lock()
		delete(m.apps, a.spec.Name)
		m.mu.Unlock()
		m.logger.Info().Str("app", a.spec.Name).Msg("deleted")
	}
	m.changed()
	return nil
}

// Reset zeroes the restart counters of the targeted application(s).
func (m *Manager) Reset(name, namespace string) error {
	apps, err := m.resolve(name, namespace)
	if err != nil {
		return err
	}
	for _, a := range apps {
		a.reset()
	}
	return nil
}

// Signal sends a signal to the targeted application(s).
func (m *Manager) Signal(name, namespace string, sig syscall.Signal) error {
	apps, err := m.resolve(name, namespace)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range apps {
		if err := a.signal(sig); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Describe returns the full detail of one named app.
func (m *Manager) Describe(name string) (*ipc.AppDetail, error) {
	a, err := m.get(name)
	if err != nil {
		return nil, err
	}
	d := a.describe()
	return &d, nil
}

// Status returns a snapshot of every managed app, sorted by name.
func (m *Manager) Status() []ipc.AppStatus {
	m.mu.Lock()
	apps := make([]*app, 0, len(m.apps))
	for _, a := range m.apps {
		apps = append(apps, a)
	}
	m.mu.Unlock()

	// One ps call covers every app, and it runs without the manager lock so a
	// status request never holds up starting, stopping or saving.
	out := make([]ipc.AppStatus, 0, len(apps))
	var groups map[int]usage
	for _, a := range apps {
		st := a.snapshot()
		if st.State == StateRunning && st.PID > 0 {
			if groups == nil {
				groups = sampleGroups()
				if groups == nil {
					groups = map[int]usage{}
				}
			}
			u := groups[st.PID]
			st.CPUPercent, st.MemoryBytes = u.cpu, u.rss
		}
		out = append(out, st)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Specs returns the spec of every managed app, sorted by name. Used by save.
func (m *Manager) Specs() []ipc.AppSpec {
	m.mu.Lock()
	out := make([]ipc.AppSpec, 0, len(m.apps))
	for _, a := range m.apps {
		out = append(out, a.savedSpec())
	}
	m.mu.Unlock()

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// StartMany starts each spec that is not already running, ignoring
// already-running ones. Used by resurrect.
func (m *Manager) StartMany(specs []ipc.AppSpec) error {
	var errs []error
	for _, s := range specs {
		m.mu.Lock()
		_, exists := m.apps[s.Name]
		running := exists && m.apps[s.Name].running()
		m.mu.Unlock()
		if running {
			continue
		}
		if err := m.Start(s); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Reconcile drives the running set toward the desired specs: it starts apps
// that are new, stops apps no longer desired, and restarts apps whose spec
// changed. Apps present and unchanged are left running. Errors from individual
// apps are collected and returned together.
func (m *Manager) Reconcile(specs []ipc.AppSpec) error {
	desired := make(map[string]ipc.AppSpec, len(specs))
	for _, s := range specs {
		desired[s.Name] = s
	}

	m.mu.Lock()
	current := make(map[string]*app, len(m.apps))
	for name, a := range m.apps {
		current[name] = a
	}
	m.mu.Unlock()

	var errs []error

	// Stop and forget apps that are no longer desired.
	for name, a := range current {
		if _, ok := desired[name]; !ok {
			a.stop()
			a.close()
			m.mu.Lock()
			delete(m.apps, name)
			m.mu.Unlock()
			m.logger.Info().Str("app", name).Msg("reconcile: removed")
		}
	}

	// Start new apps and restart changed ones.
	for name, spec := range desired {
		a, exists := current[name]
		switch {
		case !exists:
			if err := m.Start(spec); err != nil {
				errs = append(errs, err)
			} else {
				m.logger.Info().Str("app", name).Msg("reconcile: started")
			}
		case !specEqual(a.spec, spec) || (!a.running() && !a.completed()):
			a.stop()
			a.close()
			m.mu.Lock()
			delete(m.apps, name)
			m.mu.Unlock()
			if err := m.Start(spec); err != nil {
				errs = append(errs, err)
			} else {
				m.logger.Info().Str("app", name).Msg("reconcile: updated")
			}
		}
	}

	m.changed()
	return errors.Join(errs...)
}

// StopAll permanently terminates every managed app; used during agent shutdown.
// Commands still in flight can no longer launch anything.
func (m *Manager) StopAll() {
	m.mu.Lock()
	m.closed = true
	apps := make([]*app, 0, len(m.apps))
	for _, a := range m.apps {
		apps = append(apps, a)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, a := range apps {
		wg.Add(1)
		go func(a *app) {
			defer wg.Done()
			a.retire()
			a.stop()
		}(a)
	}
	wg.Wait()
}

// resolve returns the apps matching a target. An empty name or "all" matches
// every app (optionally filtered by namespace). A specific name that matches
// nothing is an error.
func (m *Manager) resolve(name, namespace string) ([]*app, error) {
	m.mu.Lock()
	var out []*app
	for _, a := range m.apps {
		if namespace != "" && a.spec.Namespace != namespace {
			continue
		}
		if name == "" || name == "all" || a.spec.Name == name {
			out = append(out, a)
		}
	}
	m.mu.Unlock()

	sort.Slice(out, func(i, j int) bool { return out[i].spec.Name < out[j].spec.Name })

	if len(out) == 0 {
		switch {
		case name != "" && name != "all":
			return nil, fmt.Errorf("app %q not found", name)
		case namespace != "":
			return nil, fmt.Errorf("no apps in namespace %q", namespace)
		default:
			return nil, fmt.Errorf("no applications are managed")
		}
	}
	return out, nil
}

func (m *Manager) get(name string) (*app, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.apps[name]
	if !ok {
		return nil, fmt.Errorf("app %q not found", name)
	}
	return a, nil
}

// specEqual reports whether two specs describe the same managed process.
// Completed and Started are runtime state, and BaseEnv is ignored too: reloading
// a config from a different shell must not restart apps whose declaration is
// unchanged.
func specEqual(a, b ipc.AppSpec) bool {
	if a.Command != b.Command || a.Dir != b.Dir || a.Namespace != b.Namespace ||
		a.Restart != b.Restart || a.MaxRetries != b.MaxRetries ||
		a.NoAutostart != b.NoAutostart || a.KillTimeoutMs != b.KillTimeoutMs ||
		a.RestartDelayMs != b.RestartDelayMs || a.ExpBackoff != b.ExpBackoff ||
		a.MaxMemoryBytes != b.MaxMemoryBytes || a.Watch != b.Watch ||
		a.CronRestart != b.CronRestart || a.Instance != b.Instance ||
		a.InstanceVar != b.InstanceVar || a.MinUptimeMs != b.MinUptimeMs ||
		a.HealthCheck != b.HealthCheck || a.HealthIntervalMs != b.HealthIntervalMs ||
		a.HealthTimeoutMs != b.HealthTimeoutMs || a.HealthRetries != b.HealthRetries {
		return false
	}
	return mapsEqual(a.Env, b.Env) && slicesEqual(a.WatchPaths, b.WatchPaths) &&
		slicesEqual(a.IgnoreWatch, b.IgnoreWatch) && slicesEqual(a.EnvFiles, b.EnvFiles) &&
		slicesEqual(a.FilterEnv, b.FilterEnv)
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

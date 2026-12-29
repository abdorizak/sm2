// Package agent implements the sm2 background daemon: a Unix-socket server
// that drives the process manager on behalf of the CLI.
package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/abdorizak/sm2/internal/config"
	"github.com/abdorizak/sm2/internal/events"
	"github.com/abdorizak/sm2/internal/ipc"
	"github.com/abdorizak/sm2/internal/notification"
	"github.com/abdorizak/sm2/internal/paths"
	"github.com/abdorizak/sm2/internal/process"
)

// requestTimeout bounds how long a connected client may take to send its
// request. Handling the request (e.g. stopping apps) is not limited by it.
const requestTimeout = 10 * time.Second

// Server is the agent daemon.
type Server struct {
	logger   zerolog.Logger
	mgr      *process.Manager
	notifier *notification.Discord
	rotator  *rotator
	disk     *diskMonitor
	ln       net.Listener

	saveMu sync.Mutex // orders auto-saves so an older list can't win
}

// Run starts the agent: it binds the Unix socket and serves requests until it
// receives SIGINT/SIGTERM, at which point it stops all apps and cleans up.
func Run(logger zerolog.Logger) error {
	if err := paths.Ensure(); err != nil {
		return err
	}

	// Only one agent may run: a second would take over the socket and leave
	// the first supervising its apps unreachable.
	lock, err := acquireLock()
	if errors.Is(err, errLocked) {
		logger.Info().Msg("another agent is already running; exiting")
		return nil
	} else if err != nil {
		return fmt.Errorf("lock agent: %w", err)
	}
	defer lock.Close()
	// Agents from before the lock existed only show up on the socket.
	if conn, err := net.Dial("unix", paths.Socket()); err == nil {
		conn.Close()
		logger.Info().Msg("another agent is already running; exiting")
		return nil
	}

	// Catch signals from the start, so one arriving while apps are being
	// launched still shuts down cleanly afterwards.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	// Written before the socket opens: if the agent answers, this is its pid.
	if err := os.WriteFile(paths.PidFile(), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return fmt.Errorf("write pid file: %w", err)
	}

	// Clear any stale socket left by a crashed agent.
	if _, err := os.Stat(paths.Socket()); err == nil {
		_ = os.Remove(paths.Socket())
	}

	ln, err := net.Listen("unix", paths.Socket())
	if err != nil {
		return err
	}

	notifier := notification.NewDiscord(logger)
	s := &Server{
		logger:   logger,
		mgr:      process.NewManager(logger, notifier),
		notifier: notifier,
		rotator:  newRotator(logger, notifier),
		disk:     newDiskMonitor(logger, notifier),
		ln:       ln,
	}

	logger.Info().Str("socket", paths.Socket()).Int("pid", os.Getpid()).Msg("agent listening")

	// A crashed agent leaves its apps running; stop them before relaunching.
	process.CleanupOrphans(logger)

	// Best-effort: load the config in the sm2 home, if any, so declared apps
	// come up automatically. Project configs are applied only by an explicit
	// `sm2 config reload`, never because of the directory sm2 was run from.
	if path := config.HomePath(); path != "" {
		// Relaunch declared apps with the environment they last ran with; the
		// agent's own may be a bare boot environment.
		saved := make(map[string]ipc.AppSpec)
		if specs, err := readState(); err == nil {
			for _, spec := range specs {
				saved[spec.Name] = spec
			}
		}
		_ = s.loadConfig(path, func(spec *ipc.AppSpec) {
			old := saved[spec.Name]
			spec.BaseEnv = old.BaseEnv
			spec.Completed = old.Completed && old.Command == spec.Command
			spec.Started = old.Started
		})
	}
	// Self-healing: bring back the apps the agent was running before it last
	// stopped/crashed, then start auto-saving on every change.
	s.autoResurrect()
	s.mgr.SetOnChange(s.autoSave)
	// An app that finished while the callback was not yet set went unsaved.
	s.autoSave()

	// Apply notification, log-rotation and disk-monitor settings saved via
	// the CLI (after config so an explicit CLI setting wins on startup).
	s.loadNotify()
	s.loadRotate()
	s.loadDisk()

	// Rotate logs and watch disk space in the background; stop on shutdown.
	quit := make(chan struct{})
	go s.rotator.run(quit)
	go s.disk.run(quit)

	done := make(chan struct{})
	go func() {
		defer close(done)
		<-sig
		logger.Info().Msg("shutting down")
		// Refuse new commands first: an app started now would be left behind.
		_ = ln.Close() // also removes the socket
		active, _ := s.mgr.ActiveSpecs()
		apps := len(active)
		s.notifier.Emit(events.Event{Type: events.AgentStopping, App: "agent",
			Message: fmt.Sprintf("shutting down; stopping %d app(s)", apps), Time: time.Now()})
		close(quit)
		s.mgr.StopAll()
		// Give queued notifications (agent stopping, per-app stops) a chance
		// to reach Discord before the process exits.
		s.notifier.Flush(5 * time.Second)
		_ = os.Remove(paths.PidFile())
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				<-done // exiting releases the lock, so finish stopping apps first
				return nil
			}
			logger.Error().Err(err).Msg("accept failed")
			continue
		}
		go s.handle(conn)
	}
}

func (s *Server) handle(conn net.Conn) {
	defer conn.Close()

	// The CLI sends its request at once. Without a deadline a client that
	// connects and says nothing would hold this goroutine for ever.
	_ = conn.SetReadDeadline(time.Now().Add(requestTimeout))
	var req ipc.Request
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		s.reply(conn, ipc.Response{Error: "bad request: " + err.Error()})
		return
	}

	s.reply(conn, s.dispatch(req))
}

func (s *Server) dispatch(req ipc.Request) ipc.Response {
	switch req.Action {
	case ipc.ActionPing:
		return ipc.Response{OK: true}

	case ipc.ActionStart:
		if req.App == nil {
			return ipc.Response{Error: "missing app spec"}
		}
		if err := s.mgr.Start(*req.App); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true}

	case ipc.ActionStop:
		if err := s.mgr.Stop(req.Name, req.Namespace); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true}

	case ipc.ActionRestart:
		if err := s.mgr.Restart(req.Name, req.Namespace, req.UpdateEnv, req.Env); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true}

	case ipc.ActionDelete:
		if err := s.mgr.Delete(req.Name, req.Namespace); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true}

	case ipc.ActionReset:
		if err := s.mgr.Reset(req.Name, req.Namespace); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true}

	case ipc.ActionSignal:
		sig, err := parseSignal(req.Signal)
		if err != nil {
			return ipc.Response{Error: err.Error()}
		}
		if err := s.mgr.Signal(req.Name, req.Namespace, sig); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true}

	case ipc.ActionDescribe:
		detail, err := s.mgr.Describe(req.Name)
		if err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true, Detail: detail}

	case ipc.ActionStatus:
		return ipc.Response{OK: true, Apps: s.mgr.Status()}

	case ipc.ActionSave:
		if err := s.save(); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true, Apps: s.mgr.Status()}

	case ipc.ActionResurrect:
		if err := s.resurrect(); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true, Apps: s.mgr.Status()}

	case ipc.ActionNotifySet:
		if req.Discord == nil {
			return ipc.Response{Error: "missing discord config"}
		}
		s.notifier.Configure(req.Discord.Enabled, req.Discord.Webhook)
		if err := s.saveNotify(*req.Discord); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		en, wh := s.notifier.Config()
		return ipc.Response{OK: true, Discord: &ipc.DiscordConfig{Enabled: en, Webhook: wh}}

	case ipc.ActionNotifyGet:
		en, wh := s.notifier.Config()
		return ipc.Response{OK: true, Discord: &ipc.DiscordConfig{Enabled: en, Webhook: wh}}

	case ipc.ActionNotifyTest:
		if err := s.notifier.SendTest(); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true}

	case ipc.ActionRotateSet:
		if req.LogRotate == nil {
			return ipc.Response{Error: "missing log-rotation config"}
		}
		s.rotator.set(*req.LogRotate)
		cfg := s.rotator.get()
		if err := s.saveRotate(cfg); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true, LogRotate: &cfg}

	case ipc.ActionRotateGet:
		cfg := s.rotator.get()
		return ipc.Response{OK: true, LogRotate: &cfg}

	case ipc.ActionDiskSet:
		if req.Disk == nil {
			return ipc.Response{Error: "missing disk config"}
		}
		s.disk.set(*req.Disk)
		cfg := s.disk.get()
		if err := s.saveDisk(cfg); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true, Disk: &cfg}

	case ipc.ActionDiskGet:
		cfg := s.disk.get()
		return ipc.Response{OK: true, Disk: &cfg}

	case ipc.ActionRotateNow:
		n, err := s.rotator.rotateNow()
		if err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true, Rotated: n}

	case ipc.ActionReload:
		if req.ConfigPath == "" {
			return ipc.Response{Error: "no config file found"}
		}
		if err := s.loadConfig(req.ConfigPath, func(spec *ipc.AppSpec) { spec.BaseEnv = req.Env }); err != nil {
			return ipc.Response{Error: err.Error()}
		}
		return ipc.Response{OK: true, Apps: s.mgr.Status()}

	default:
		return ipc.Response{Error: "unknown action: " + req.Action}
	}
}

// loadConfig parses, validates and reconciles the config at path. prepare
// fills in what the file does not say, such as the environment to inherit.
func (s *Server) loadConfig(path string, prepare func(*ipc.AppSpec)) error {
	cfg, err := config.Load(path)
	if err != nil {
		s.logger.Warn().Err(err).Str("path", path).Msg("config load failed")
		return err
	}
	if err := config.Validate(cfg); err != nil {
		s.logger.Warn().Err(err).Str("path", path).Msg("config invalid")
		return err
	}
	// The home config is re-read at every start, but any other is not, so
	// persist its settings the way `sm2 notify` and `sm2 set` do.
	persist := filepath.Dir(path) != filepath.Clean(paths.Root())
	if d := cfg.Notifications.Discord; d != (config.Discord{}) {
		s.notifier.Configure(d.Enabled, d.Webhook)
		if persist {
			if err := s.saveNotify(ipc.DiscordConfig{Enabled: d.Enabled, Webhook: d.Webhook}); err != nil {
				s.logger.Warn().Err(err).Msg("could not save notification settings")
			}
		}
	}
	if cfg.Logs.Set() {
		s.rotator.set(cfg.Logs.ToIPC())
		if persist {
			if err := s.saveRotate(s.rotator.get()); err != nil {
				s.logger.Warn().Err(err).Msg("could not save log-rotation settings")
			}
		}
	}
	specs := cfg.Specs()
	for i := range specs {
		prepare(&specs[i])
	}
	if err := s.mgr.Reconcile(specs); err != nil {
		s.logger.Error().Err(err).Msg("reconcile reported errors")
		return err
	}
	s.logger.Info().Int("apps", len(specs)).Str("path", path).Msg("config applied")
	return nil
}

// save persists the current process list to the dump file.
func (s *Server) save() error {
	specs := s.mgr.Specs()
	data, err := json.MarshalIndent(specs, "", "  ")
	if err != nil {
		return err
	}
	if err := paths.WritePrivate(paths.Dump(), data); err != nil {
		return err
	}
	s.logger.Info().Int("apps", len(specs)).Str("path", paths.Dump()).Msg("saved process list")
	return nil
}

// resurrect restarts processes recorded in the dump file.
func (s *Server) resurrect() error {
	data, err := os.ReadFile(paths.Dump())
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("nothing to resurrect (run 'sm2 save' first)")
		}
		return err
	}
	var specs []ipc.AppSpec
	if err := json.Unmarshal(data, &specs); err != nil {
		return fmt.Errorf("parse dump file: %w", err)
	}
	if err := s.mgr.StartMany(specs); err != nil {
		return err
	}
	s.logger.Info().Int("apps", len(specs)).Msg("resurrected process list")
	return nil
}

// saveNotify persists notification settings (0600 — contains a webhook secret).
func (s *Server) saveNotify(dc ipc.DiscordConfig) error {
	data, err := json.MarshalIndent(dc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(paths.NotifyFile(), data, 0o600)
}

// loadNotify applies persisted notification settings, if any, on startup.
func (s *Server) loadNotify() {
	data, err := os.ReadFile(paths.NotifyFile())
	if err != nil {
		return
	}
	var dc ipc.DiscordConfig
	if err := json.Unmarshal(data, &dc); err != nil {
		s.logger.Warn().Err(err).Msg("could not parse notify file")
		return
	}
	s.notifier.Configure(dc.Enabled, dc.Webhook)
	s.logger.Info().Bool("enabled", dc.Enabled).Msg("applied saved notification settings")
}

// autoSave persists the live (non-stopped) process list so the agent can
// recover it after a crash or reboot. Called on every change to the set.
func (s *Server) autoSave() {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	specs, ok := s.mgr.ActiveSpecs()
	if !ok {
		return // shutting down: keep the list as it was before apps were stopped
	}
	data, err := json.MarshalIndent(specs, "", "  ")
	if err != nil {
		return
	}
	if err := paths.WritePrivate(paths.State(), data); err != nil {
		s.logger.Warn().Err(err).Msg("auto-save failed")
	}
}

// readState loads the auto-saved process list.
func readState() ([]ipc.AppSpec, error) {
	data, err := os.ReadFile(paths.State())
	if err != nil {
		return nil, err
	}
	var specs []ipc.AppSpec
	if err := json.Unmarshal(data, &specs); err != nil {
		return nil, err
	}
	return specs, nil
}

// autoResurrect restarts apps recorded in the state file on agent startup.
func (s *Server) autoResurrect() {
	specs, err := readState()
	if err != nil || len(specs) == 0 {
		return
	}
	if err := s.mgr.StartMany(specs); err != nil {
		s.logger.Warn().Err(err).Msg("auto-resurrect reported errors")
	} else {
		s.logger.Info().Int("apps", len(specs)).Msg("auto-resurrected from saved state")
	}
}

// parseSignal converts a signal name (with or without SIG prefix) or number
// into a syscall.Signal.
func parseSignal(name string) (syscall.Signal, error) {
	if name == "" {
		return syscall.SIGTERM, nil
	}
	if n, err := strconv.Atoi(name); err == nil {
		// Signal 0 only tests for existence, so "sending" it would report
		// success having done nothing; numbers past 64 are not signals.
		if n < 1 || n > 64 {
			return 0, fmt.Errorf("invalid signal number %d", n)
		}
		return syscall.Signal(n), nil
	}
	key := strings.ToUpper(strings.TrimPrefix(strings.ToUpper(name), "SIG"))
	sig, ok := signalNames[key]
	if !ok {
		return 0, fmt.Errorf("unknown signal %q", name)
	}
	return sig, nil
}

var signalNames = map[string]syscall.Signal{
	"HUP":  syscall.SIGHUP,
	"INT":  syscall.SIGINT,
	"QUIT": syscall.SIGQUIT,
	"KILL": syscall.SIGKILL,
	"USR1": syscall.SIGUSR1,
	"USR2": syscall.SIGUSR2,
	"TERM": syscall.SIGTERM,
	"STOP": syscall.SIGSTOP,
	"CONT": syscall.SIGCONT,
}

func (s *Server) reply(conn net.Conn, resp ipc.Response) {
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		s.logger.Error().Err(err).Msg("failed to write response")
	}
}

// Package ipc defines the JSON wire protocol between the sm2 CLI and agent.
package ipc

import (
	"fmt"
	"strings"
)

// CheckName reports whether name can be used for an app. Names become log file
// names and command targets, so path separators and "all" are ruled out.
func CheckName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("app name must not be empty")
	case name == "all":
		return fmt.Errorf("\"all\" cannot be an app name: commands use it to mean every app")
	case strings.ContainsAny(name, "/\x00\n"):
		return fmt.Errorf("app name %q must not contain a slash or line break", name)
	}
	return nil
}

// Action names carried in a Request.
const (
	ActionPing       = "ping"
	ActionStart      = "start"
	ActionStop       = "stop"
	ActionRestart    = "restart"
	ActionStatus     = "status"
	ActionReload     = "reload"
	ActionDelete     = "delete"
	ActionReset      = "reset"
	ActionDescribe   = "describe"
	ActionSignal     = "signal"
	ActionSave       = "save"
	ActionResurrect  = "resurrect"
	ActionNotifySet  = "notify_set"
	ActionNotifyGet  = "notify_get"
	ActionNotifyTest = "notify_test"
	ActionRotateSet  = "rotate_set"
	ActionRotateGet  = "rotate_get"
	ActionRotateNow  = "rotate_now"
	ActionDiskSet    = "disk_set"
	ActionDiskGet    = "disk_get"
)

// DiscordConfig is the Discord webhook setting carried over the wire.
type DiscordConfig struct {
	Enabled bool   `json:"enabled"`
	Webhook string `json:"webhook"`
}

// LogRotateConfig is the log-rotation setting carried over the wire and
// persisted to logrotate.json.
type LogRotateConfig struct {
	Enabled      bool   `json:"enabled"`
	MaxSizeBytes int64  `json:"max_size_bytes"`
	Retain       int    `json:"retain"`
	Compress     bool   `json:"compress"`
	Interval     string `json:"interval,omitempty"` // optional cron, e.g. "0 0 * * *"
}

// DiskConfig is the host disk-space monitor setting carried over the wire and
// persisted to disk.json. The agent alerts when the watched filesystem's free
// space drops below ThresholdPercent.
type DiskConfig struct {
	Enabled          bool    `json:"enabled"`
	ThresholdPercent float64 `json:"threshold_percent"` // alert when free% < this (default 10)
	Path             string  `json:"path,omitempty"`    // filesystem to watch (default sm2 home)
}

// Request is a single command sent from the CLI to the agent.
type Request struct {
	Action     string   `json:"action"`
	App        *AppSpec `json:"app,omitempty"`
	Name       string   `json:"name,omitempty"`
	Namespace  string   `json:"namespace,omitempty"`
	Signal     string   `json:"signal,omitempty"`
	ConfigPath string   `json:"config_path,omitempty"`
	UpdateEnv  bool     `json:"update_env,omitempty"` // refresh the base env on restart
	Env        []string `json:"env,omitempty"`        // caller's environment, for UpdateEnv and reload

	Discord   *DiscordConfig   `json:"discord,omitempty"`    // for notify_set
	LogRotate *LogRotateConfig `json:"log_rotate,omitempty"` // for rotate_set
	Disk      *DiskConfig      `json:"disk,omitempty"`       // for disk_set
}

// AppSpec describes an application the agent should manage.
type AppSpec struct {
	Name      string            `json:"name"`
	Command   string            `json:"command"`
	Dir       string            `json:"dir,omitempty"`
	Namespace string            `json:"namespace,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	// BaseEnv is the environment (KEY=VALUE) the app inherits, captured from
	// the caller's shell. Nil means the agent's environment.
	BaseEnv     []string `json:"base_env,omitempty"`
	Restart     string   `json:"restart,omitempty"` // always | on-failure (default) | never
	MaxRetries  int      `json:"max_retries,omitempty"`
	EnvFiles    []string `json:"env_files,omitempty"`     // .env files, re-read on every launch
	Instance    int      `json:"instance,omitempty"`      // index among an app's instances (NODE_APP_INSTANCE)
	InstanceVar string   `json:"instance_var,omitempty"`  // extra variable that gets the index (pm2 instance_var)
	FilterEnv   []string `json:"filter_env,omitempty"`    // drop inherited vars with these prefixes ("*" = all)
	MinUptimeMs int      `json:"min_uptime_ms,omitempty"` // runs shorter than this count toward MaxRetries

	// Completed marks a saved app that had finished its work, so an agent
	// restart lists it again without running it again.
	Completed bool `json:"completed,omitempty"`
	// Started marks a saved NoAutostart app that was running, so an agent
	// restart brings it back like any other running app.
	Started bool `json:"started,omitempty"`

	// Lifecycle tuning
	NoAutostart    bool `json:"no_autostart,omitempty"`
	KillTimeoutMs  int  `json:"kill_timeout_ms,omitempty"`
	RestartDelayMs int  `json:"restart_delay_ms,omitempty"`
	ExpBackoff     bool `json:"exp_backoff,omitempty"`

	// Restart triggers
	MaxMemoryBytes int64    `json:"max_memory_bytes,omitempty"`
	Watch          bool     `json:"watch,omitempty"`
	WatchPaths     []string `json:"watch_paths,omitempty"`
	IgnoreWatch    []string `json:"ignore_watch,omitempty"`
	CronRestart    string   `json:"cron_restart,omitempty"`

	// Health check: an http(s):// URL, tcp://host:port, or a shell command
	// that must exit 0. After HealthRetries consecutive failures the app is
	// restarted.
	HealthCheck      string `json:"health_check,omitempty"`
	HealthIntervalMs int    `json:"health_interval_ms,omitempty"`
	HealthTimeoutMs  int    `json:"health_timeout_ms,omitempty"`
	HealthRetries    int    `json:"health_retries,omitempty"`
}

// Response is the agent's reply to a Request.
type Response struct {
	OK        bool             `json:"ok"`
	Error     string           `json:"error,omitempty"`
	Apps      []AppStatus      `json:"apps,omitempty"`
	Detail    *AppDetail       `json:"detail,omitempty"`
	Discord   *DiscordConfig   `json:"discord,omitempty"`    // for notify_get
	LogRotate *LogRotateConfig `json:"log_rotate,omitempty"` // for rotate_get/set
	Disk      *DiskConfig      `json:"disk,omitempty"`       // for disk_get/set
	Rotated   int              `json:"rotated,omitempty"`    // count rotated by rotate_now
}

// AppStatus is a point-in-time snapshot of one managed app.
type AppStatus struct {
	ID          int     `json:"id"`
	Name        string  `json:"name"`
	Namespace   string  `json:"namespace,omitempty"`
	State       string  `json:"state"`
	PID         int     `json:"pid"`
	Restarts    int     `json:"restarts"`
	Uptime      string  `json:"uptime"`
	CPUPercent  float64 `json:"cpu_percent"`
	MemoryBytes int64   `json:"memory_bytes"`
	User        string  `json:"user,omitempty"`
	Watching    bool    `json:"watching"`
	Command     string  `json:"command"`
	Health      string  `json:"health,omitempty"`       // healthy | unhealthy ("" = no check yet)
	HealthError string  `json:"health_error,omitempty"` // why the last check failed
}

// AppDetail is the full picture of one app, returned by describe.
type AppDetail struct {
	Status    AppStatus `json:"status"`
	Spec      AppSpec   `json:"spec"`
	StdoutLog string    `json:"stdout_log"`
	StderrLog string    `json:"stderr_log"`
}

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/abdorizak/sm2/internal/ipc"
	"github.com/abdorizak/sm2/internal/process"
)

func newStartCmd() *cobra.Command {
	var (
		command       string
		dir           string
		cwd           string
		envFlags      []string
		restart       string
		maxRetries    int
		maxRestarts   int
		instances     int
		namespace     string
		noAutorestart bool
		noAutostart   bool
		killTimeout   time.Duration
		restartDelay  time.Duration
		expBackoff    time.Duration
		maxMemory     string
		watch         bool
		ignoreWatch   []string
		cronRestart   string
		envFiles      []string
		minUptime     time.Duration
		health        string
		healthEvery   time.Duration
		healthTimeout time.Duration
		healthRetries int
		name          string
		interpreter   string
	)

	cmd := &cobra.Command{
		Use:   "start <name> -- <command> [args...] | start <script file> [-- args...]",
		Short: "Start and supervise an application",
		Args:  cobra.MinimumNArgs(1),
		Example: "  sm2 start web -- npm run start\n" +
			"  sm2 start app.js                       # a script file: runs it with node\n" +
			"  sm2 start worker.py --name jobs -- --queue high\n" +
			"  sm2 start api --restart always -- ./api --port 8080\n" +
			"  sm2 start dash -i 2 -- yarn start\n" +
			"  sm2 start api --env-file /etc/api/.env -- ./api\n" +
			"  sm2 start api --health http://127.0.0.1:8080/health -- ./api\n" +
			"  sm2 start job --cmd \"./job && echo done\"   # --cmd for shell one-liners",
		RunE: func(cmd *cobra.Command, args []string) error {
			switch restart {
			case "always", "on-failure", "never":
			default:
				return fmt.Errorf("invalid --restart %q (want always, on-failure or never)", restart)
			}
			if instances < 1 {
				return fmt.Errorf("--instances must be at least 1")
			}
			if cronRestart != "" {
				if _, err := process.ParseCron(cronRestart); err != nil {
					return fmt.Errorf("--cron-restart: %w", err)
				}
			}
			env, err := parseEnv(envFlags)
			if err != nil {
				return err
			}

			// Default the working directory to where the user ran sm2 (not the
			// agent's cwd), and resolve a relative --dir against it. This makes
			// `cd /opt/web && sm2 start web -- npm run start` just work.
			workdir := dir
			if cwd != "" {
				workdir = cwd
			}
			if workdir == "" {
				workdir, _ = os.Getwd()
			} else if !filepath.IsAbs(workdir) {
				if abs, err := filepath.Abs(workdir); err == nil {
					workdir = abs
				}
			}

			// --cmd is an escape hatch for shell one-liners with pipes or &&;
			// otherwise the command comes from the positional arguments.
			target := startTarget{name: args[0], command: command}
			if name != "" {
				target.name = name
			}
			if command == "" {
				target, err = resolveTarget(args, name, interpreter, workdir)
				if err != nil {
					return err
				}
			}

			retries := maxRetries
			if cmd.Flags().Changed("max-restarts") {
				retries = maxRestarts
			}

			if noAutorestart {
				restart = "never"
			}

			// Env files are resolved against where sm2 was run, like --dir,
			// and must exist now so a typo fails here rather than at launch.
			var absEnvFiles []string
			for _, f := range envFiles {
				abs, err := filepath.Abs(f)
				if err != nil {
					return err
				}
				if _, err := os.Stat(abs); err != nil {
					return fmt.Errorf("env file %s: %w", f, err)
				}
				absEnvFiles = append(absEnvFiles, abs)
			}

			var maxMemBytes int64
			if maxMemory != "" {
				maxMemBytes, err = parseBytes(maxMemory)
				if err != nil {
					return err
				}
			}

			restartDelayMs := int(restartDelay / time.Millisecond)
			exp := false
			if cmd.Flags().Changed("exp-backoff-restart-delay") {
				exp = true
				restartDelayMs = int(expBackoff / time.Millisecond)
			}

			base := ipc.AppSpec{
				Command:        target.command,
				Dir:            workdir,
				Namespace:      namespace,
				Env:            env,
				BaseEnv:        os.Environ(),
				Restart:        restart,
				MaxRetries:     retries,
				NoAutostart:    noAutostart,
				KillTimeoutMs:  int(killTimeout / time.Millisecond),
				RestartDelayMs: restartDelayMs,
				ExpBackoff:     exp,
				MaxMemoryBytes: maxMemBytes,
				Watch:          watch,
				IgnoreWatch:    ignoreWatch,
				CronRestart:    cronRestart,
				EnvFiles:       absEnvFiles,
				MinUptimeMs:    int(minUptime / time.Millisecond),
			}
			if health != "" {
				base.HealthCheck = health
				base.HealthIntervalMs = int(healthEvery / time.Millisecond)
				base.HealthTimeoutMs = int(healthTimeout / time.Millisecond)
				base.HealthRetries = healthRetries
			}

			if err := ipc.CheckName(target.name); err != nil {
				return err
			}
			names := instanceNames(target.name, instances)
			for i, name := range names {
				spec := base
				spec.Name = name
				spec.Instance = i
				resp, err := request(ipc.Request{Action: ipc.ActionStart, App: &spec})
				if err != nil {
					return err
				}
				if !resp.OK {
					return fmt.Errorf("%s", resp.Error)
				}
				fmt.Printf("started %q\n", name)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&command, "cmd", "", "shell command to run (optional; prefer passing the command after --)")
	f.StringVar(&name, "name", "", "app name (default: the first argument, or the script's file name)")
	f.StringVar(&interpreter, "interpreter", "", "program that runs the script file (default: by extension; \"none\" runs it directly)")
	f.StringVar(&dir, "dir", "", "working directory (default: current directory)")
	f.StringVar(&cwd, "cwd", "", "working directory (alias of --dir)")
	f.StringArrayVarP(&envFlags, "env", "e", nil, "environment variable KEY=VALUE (repeatable)")
	f.StringVar(&restart, "restart", "on-failure", "restart policy: always | on-failure | never")
	f.IntVar(&maxRetries, "max-retries", 0, "max restarts before giving up (0 = unlimited)")
	f.IntVar(&maxRestarts, "max-restarts", 0, "alias of --max-retries")
	f.IntVarP(&instances, "instances", "i", 1, "number of instances to launch")
	f.StringVar(&namespace, "namespace", "", "group the app under a namespace")
	f.BoolVar(&noAutorestart, "no-autorestart", false, "never restart automatically (same as --restart never)")
	f.BoolVar(&noAutostart, "no-autostart", false, "register the app without starting it")
	f.DurationVar(&killTimeout, "kill-timeout", 0, "grace period before SIGKILL (e.g. 10s)")
	f.DurationVar(&restartDelay, "restart-delay", 0, "fixed delay between restarts (e.g. 500ms)")
	f.DurationVar(&expBackoff, "exp-backoff-restart-delay", 0, "exponential backoff base delay (e.g. 200ms)")
	f.StringVar(&maxMemory, "max-memory-restart", "", "restart if memory exceeds this (e.g. 150M, 1G)")
	f.BoolVar(&watch, "watch", false, "restart when files change")
	f.StringArrayVar(&ignoreWatch, "ignore-watch", nil, "path fragment to ignore when watching (repeatable)")
	f.StringVar(&cronRestart, "cron-restart", "", "run on a cron schedule: restarts the app, or runs it again if it finished (5-field, e.g. \"0 3 * * *\")")
	f.DurationVar(&minUptime, "min-uptime", 0, "with --max-retries, only runs shorter than this count as failures (e.g. 10s)")
	f.StringArrayVar(&envFiles, "env-file", nil, "load variables from a .env file (repeatable; re-read on every restart)")
	f.StringVar(&health, "health", "", "health check: http(s)://URL, tcp://host:port, or a shell command")
	f.DurationVar(&healthEvery, "health-interval", 0, "time between health checks (default 30s)")
	f.DurationVar(&healthTimeout, "health-timeout", 0, "time a single check may take (default 5s)")
	f.IntVar(&healthRetries, "health-retries", 0, "consecutive failures before restarting (default 3)")
	return cmd
}

// instanceNames returns the process names for n instances of base. A single
// instance keeps the bare name; multiple are suffixed -0..-(n-1).
func instanceNames(base string, n int) []string {
	if n <= 1 {
		return []string{base}
	}
	names := make([]string, n)
	for i := 0; i < n; i++ {
		names[i] = fmt.Sprintf("%s-%d", base, i)
	}
	return names
}

func parseEnv(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	env := make(map[string]string, len(pairs))
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --env %q, want KEY=VALUE", p)
		}
		env[k] = v
	}
	return env, nil
}

// parseBytes parses a human byte size like 150M, 1G, 512K, or a raw integer.
func parseBytes(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	mult := int64(1)
	switch s[len(s)-1] {
	case 'K':
		mult = 1 << 10
		s = s[:len(s)-1]
	case 'M':
		mult = 1 << 20
		s = s[:len(s)-1]
	case 'G':
		mult = 1 << 30
		s = s[:len(s)-1]
	case 'B':
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(n * float64(mult)), nil
}

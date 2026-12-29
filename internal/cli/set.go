package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/abdorizak/sm2/internal/ipc"
	"github.com/abdorizak/sm2/internal/logrotate"
	"github.com/abdorizak/sm2/internal/process"
)

func newSetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set [key value]",
		Short: "Configure log rotation (and other runtime options)",
		Long: "Set a runtime option. Log rotation keys:\n" +
			"  logs.rotate     on|off — master switch (auto-enabled when you set any logs.* key)\n" +
			"  logs.max_size   size like 50M, 1G — rotate a log once it passes this size\n" +
			"  logs.retain     number of rotated files to keep\n" +
			"  logs.compress   true|false — gzip rotated files\n" +
			"  logs.interval   cron (e.g. \"0 0 * * *\") — also rotate on a schedule\n\n" +
			"Disk-space monitor keys (on by default; alerts via `sm2 notify` when the disk runs low):\n" +
			"  disk.monitor    on|off — watch the server's free disk space\n" +
			"  disk.threshold  percent free that triggers the alert (default 10)\n" +
			"  disk.path       filesystem to watch (default: sm2 home)\n\n" +
			"Run `sm2 set` with no arguments to show the current settings.\n" +
			"Run `sm2 set logs.rotate now` to rotate every log immediately.",
		Args: cobra.MaximumNArgs(2),
		Example: "  sm2 set logs.max_size 50M\n" +
			"  sm2 set logs.retain 7\n" +
			"  sm2 set logs.compress true\n" +
			"  sm2 set logs.interval \"0 0 * * *\"\n" +
			"  sm2 set logs.rotate off\n" +
			"  sm2 set logs.rotate now\n" +
			"  sm2 set disk.monitor on\n" +
			"  sm2 set disk.threshold 15",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				if err := showRotate(); err != nil {
					return err
				}
				return showDisk()
			}
			if len(args) != 2 {
				return fmt.Errorf("usage: sm2 set <key> <value> (see `sm2 set --help`)")
			}
			return setKey(args[0], args[1])
		},
	}
	return cmd
}

// setKey applies one logs.* or disk.* option and persists it.
func setKey(key, val string) error {
	if strings.HasPrefix(key, "disk.") {
		return setDiskKey(key, val)
	}

	// "logs.rotate now" is a manual one-shot rotation, not a setting.
	if key == "logs.rotate" && val == "now" {
		resp, err := request(ipc.Request{Action: ipc.ActionRotateNow})
		if err != nil {
			return err
		}
		if !resp.OK {
			return fmt.Errorf("%s", resp.Error)
		}
		fmt.Printf("rotated %d log file(s)\n", resp.Rotated)
		return nil
	}

	// Start from the current settings so we only change one field.
	cur, err := request(ipc.Request{Action: ipc.ActionRotateGet})
	if err != nil {
		return err
	}
	cfg := ipc.LogRotateConfig{}
	if cur.LogRotate != nil {
		cfg = *cur.LogRotate
	}

	switch key {
	case "logs.rotate":
		on, err := parseOnOff(val)
		if err != nil {
			return err
		}
		cfg.Enabled = on
	case "logs.max_size":
		b, err := logrotate.ParseSize(val)
		if err != nil {
			return fmt.Errorf("logs.max_size: %w", err)
		}
		cfg.MaxSizeBytes = b
		cfg.Enabled = true
	case "logs.retain":
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 {
			return fmt.Errorf("logs.retain must be a non-negative integer")
		}
		cfg.Retain = n
		cfg.Enabled = true
	case "logs.compress":
		on, err := parseOnOff(val)
		if err != nil {
			return err
		}
		cfg.Compress = on
		cfg.Enabled = true
	case "logs.interval":
		if val == "off" || val == "none" {
			val = ""
		} else if _, err := process.ParseCron(val); err != nil {
			return fmt.Errorf("logs.interval: %w", err)
		}
		cfg.Interval = val
		cfg.Enabled = true
	default:
		return fmt.Errorf("unknown key %q (valid: logs.rotate, logs.max_size, logs.retain, logs.compress, logs.interval, disk.monitor, disk.threshold, disk.path)", key)
	}

	resp, err := request(ipc.Request{Action: ipc.ActionRotateSet, LogRotate: &cfg})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("%s", resp.Error)
	}
	fmt.Printf("set %s = %s\n", key, val)
	printRotate(resp.LogRotate)
	return nil
}

// setDiskKey applies one disk.* option and persists it.
func setDiskKey(key, val string) error {
	// Start from the current settings so we only change one field.
	cur, err := request(ipc.Request{Action: ipc.ActionDiskGet})
	if err != nil {
		return err
	}
	cfg := ipc.DiskConfig{}
	if cur.Disk != nil {
		cfg = *cur.Disk
	}

	switch key {
	case "disk.monitor":
		on, err := parseOnOff(val)
		if err != nil {
			return err
		}
		cfg.Enabled = on
	case "disk.threshold":
		p, err := strconv.ParseFloat(val, 64)
		if err != nil || p <= 0 || p >= 100 {
			return fmt.Errorf("disk.threshold must be a percentage between 0 and 100")
		}
		cfg.ThresholdPercent = p
		cfg.Enabled = true
	case "disk.path":
		if val == "default" || val == "" {
			val = ""
		} else {
			// The agent runs elsewhere, so it needs an absolute path.
			abs, err := filepath.Abs(val)
			if err != nil {
				return err
			}
			if _, err := os.Stat(abs); err != nil {
				return fmt.Errorf("disk.path: %w", err)
			}
			val = abs
		}
		cfg.Path = val
		cfg.Enabled = true
	default:
		return fmt.Errorf("unknown key %q (valid: disk.monitor, disk.threshold, disk.path)", key)
	}

	resp, err := request(ipc.Request{Action: ipc.ActionDiskSet, Disk: &cfg})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("%s", resp.Error)
	}
	fmt.Printf("set %s = %s\n", key, val)
	printDisk(resp.Disk)
	return nil
}

// showDisk prints the current disk-monitor settings.
func showDisk() error {
	resp, err := request(ipc.Request{Action: ipc.ActionDiskGet})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("%s", resp.Error)
	}
	printDisk(resp.Disk)
	return nil
}

func printDisk(c *ipc.DiskConfig) {
	if c == nil {
		fmt.Println("disk monitor: not configured")
		return
	}
	state := "off"
	if c.Enabled {
		state = "on"
	}
	threshold := c.ThresholdPercent
	if threshold <= 0 {
		threshold = 10
	}
	path := c.Path
	if path == "" {
		path = "(sm2 home)"
	}
	fmt.Printf("disk monitor: %s\n", state)
	fmt.Printf("  threshold: %.0f%% free\n", threshold)
	fmt.Printf("  path:      %s\n", path)
}

// showRotate prints the current log-rotation settings.
func showRotate() error {
	resp, err := request(ipc.Request{Action: ipc.ActionRotateGet})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("%s", resp.Error)
	}
	printRotate(resp.LogRotate)
	return nil
}

func printRotate(c *ipc.LogRotateConfig) {
	if c == nil {
		fmt.Println("log rotation: not configured")
		return
	}
	state := "off"
	if c.Enabled {
		state = "on"
	}
	max := logrotate.HumanSize(c.MaxSizeBytes)
	if c.MaxSizeBytes <= 0 {
		max = fmt.Sprintf("%s (default)", logrotate.HumanSize(logrotate.DefaultMaxSize))
	}
	retain := c.Retain
	if retain <= 0 {
		retain = logrotate.DefaultRetain
	}
	interval := c.Interval
	if interval == "" {
		interval = "(none)"
	}
	fmt.Printf("log rotation: %s\n", state)
	fmt.Printf("  max_size:  %s\n", max)
	fmt.Printf("  retain:    %d\n", retain)
	fmt.Printf("  compress:  %t\n", c.Compress)
	fmt.Printf("  interval:  %s\n", interval)
}

// parseOnOff accepts on/off, true/false, 1/0, yes/no, enable/disable.
func parseOnOff(v string) (bool, error) {
	switch v {
	case "on", "yes", "enable", "enabled":
		return true, nil
	case "off", "no", "disable", "disabled":
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("expected on/off (got %q)", v)
	}
	return b, nil
}

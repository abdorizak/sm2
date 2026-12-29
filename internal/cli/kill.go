package cli

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/abdorizak/sm2/internal/agent"
	"github.com/abdorizak/sm2/internal/paths"
)

func newKillCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "kill",
		Short: "Stop the sm2 agent and all managed apps",
		Long: "Stop the agent and every app it manages, and wait until they have exited.\n\n" +
			"The process list is kept: the next sm2 command starts a new agent, which\n" +
			"brings the apps back. To remove apps for good, use `sm2 delete` first.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return killAgent()
		},
	}
}

func killAgent() error {
	// The pid file alone proves nothing: after a crash its pid may belong to
	// an unrelated process. Only signal it once the agent answers the socket.
	for !ping() {
		if !agent.Locked() {
			_ = os.Remove(paths.PidFile())
			fmt.Println("agent is not running")
			return nil
		}
		time.Sleep(50 * time.Millisecond) // starting up or already shutting down
	}

	data, err := os.ReadFile(paths.PidFile())
	if err != nil {
		return fmt.Errorf("read agent pid: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return fmt.Errorf("invalid pid file %s", paths.PidFile())
	}
	// Agents from before the lock existed can only be watched by pid. With a
	// lock, its release also counts: an unreaped zombie would keep the pid.
	hasLock := agent.Locked()
	// The agent's signal handler stops every app and cleans up the socket.
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}

	notice := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil && (!hasLock || agent.Locked()) {
		if !notice.IsZero() && time.Now().After(notice) {
			fmt.Println("waiting for apps to stop…")
			notice = time.Time{}
		}
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Printf("stopped agent (pid %d)\n", pid)
	return nil
}

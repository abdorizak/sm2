package agent

import (
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/abdorizak/sm2/internal/paths"
)

// errLocked means another agent holds the lock.
var errLocked = errors.New("another agent is running")

// The agent holds an exclusive lock on paths.LockFile for its whole life,
// including startup and shutdown. The kernel releases it however the agent
// dies, so unlike a pid file it can never be stale. The file itself is never
// deleted: removing it would let two agents lock two different inodes.

// tryLock takes the agent lock without waiting. Close the file to release it.
func tryLock() (*os.File, error) {
	f, err := os.OpenFile(paths.LockFile(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	return f, nil
}

// acquireLock takes the agent lock, retrying briefly because Locked holds it
// for an instant while probing.
func acquireLock() (*os.File, error) {
	deadline := time.Now().Add(time.Second)
	for {
		f, err := tryLock()
		if !errors.Is(err, errLocked) || time.Now().After(deadline) {
			return f, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Locked reports whether an agent is alive: starting, serving or shutting down.
func Locked() bool {
	f, err := tryLock()
	if err != nil {
		return errors.Is(err, errLocked)
	}
	f.Close()
	return false
}

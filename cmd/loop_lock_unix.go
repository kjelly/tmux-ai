//go:build unix

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
)

// loopLockPath is the fixed lock file in the tmux-ai state directory. Every
// pr-loop and issue-loop holds a shared lock on it for as long as it runs;
// checkouts --remove needs the exclusive lock. The kernel releases the lock
// when the process ends, whatever the executable is called.
func loopLockPath() (string, error) {
	root, err := agentsession.Root() // <state>/tmux-ai/agent-sessions
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(root), "loop-runner.lock"), nil
}

func openLoopLock() (*os.File, error) {
	path, err := loopLockPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}

// acquireLoopRunnerLock takes the shared lock before the runner creates or
// adopts any checkout, and keeps it until the process exits. It waits while
// checkouts --remove holds the exclusive lock.
func acquireLoopRunnerLock(ctx context.Context) error {
	f, err := openLoopLock()
	if err != nil {
		return fmt.Errorf("open the loop lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			loopLockHeld = append(loopLockHeld, f) // never closed: held to process exit
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return fmt.Errorf("lock the loop lock: %w", err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// loopLockHeld keeps the shared lock files open for the life of the process.
var loopLockHeld []*os.File

// lockNoLoopRunners takes the exclusive lock without waiting. It fails when
// any runner holds the shared lock. Call the returned function to release.
func lockNoLoopRunners() (func(), error) {
	f, err := openLoopLock()
	if err != nil {
		return nil, fmt.Errorf("open the loop lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("a tmux-ai pr-loop or issue-loop is running; stop every loop first")
		}
		return nil, fmt.Errorf("lock the loop lock: %w", err)
	}
	return func() { f.Close() }, nil // closing releases the lock
}

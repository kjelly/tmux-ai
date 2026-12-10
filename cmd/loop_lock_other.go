//go:build !unix

package cmd

import (
	"context"
	"errors"
)

func acquireLoopRunnerLock(context.Context) error { return nil }

func lockNoLoopRunners() (func(), error) {
	return nil, errors.New("this platform has no flock, so tmux-ai cannot tell whether a loop is running")
}

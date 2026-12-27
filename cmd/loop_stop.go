package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// Only the foreground command installs this value. The first interrupt wakes
// interruptible waits but leaves the operation context and cleanup intact.
type loopStopKey struct{}

var errLoopStopped = errors.New("stopped at a recoverable handoff")

type loopStop struct {
	requested chan struct{}
	mu        sync.Mutex
	status    string

	// Owned by the batch goroutine.
	started map[int]bool
	item    int
	inspect string
	unsent  string
}

type foregroundOutput struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *foregroundOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

func foregroundLoop(cmd *cobra.Command, out io.Writer, o prLoopOptions, numbers []int, issues bool, agent string) error {
	ctx, w, finish := listenForLoopStop(cmd.Context(), out, cmd.Name(), numbers[0])
	err := executeLoop(ctx, w, o, numbers, issues, agent)
	forced := ctx.Err() != nil
	finish()
	s := stopState(ctx)
	if !stopRequested(ctx) || forced {
		return o.retry.failure(cmd, numbers, err)
	}
	var completed, pending, unstarted, remaining []int
	for _, n := range numbers {
		if o.retry.done[n] {
			completed = append(completed, n)
			continue
		}
		remaining = append(remaining, n)
		if s.started[n] {
			pending = append(pending, n)
		} else {
			unstarted = append(unstarted, n)
		}
	}
	fmt.Fprintf(out, "Completed: %v. To resume: %v. Not started: %v.\n", completed, pending, unstarted)
	if s.unsent != "" {
		fmt.Fprintf(out, "Enter was not sent. Clear any unsent text in pane %s before reusing it.\n", s.unsent)
	}
	if s.inspect != "" {
		fmt.Fprintln(out, s.inspect)
		fmt.Fprintln(out, "Before rerunning, confirm the original agent has stopped, check the checkout and GitHub for completed writes, and clear any unsent text.")
	}
	if err != nil && !errors.Is(err, errLoopStopped) {
		return o.retry.failure(cmd, numbers, err)
	}
	if len(remaining) == 0 {
		fmt.Fprintln(out, "All items finished. No items to rerun.")
		return nil
	}
	resume := o.retry.resume
	if resume != 0 {
		remaining = append([]int{resume}, slices.DeleteFunc(remaining, func(n int) bool { return n == resume })...)
	}
	fmt.Fprintln(out, "Rerun:", loopRerunCommand(cmd, remaining, resume != 0))
	return nil
}

func listenForLoopStop(parent context.Context, out io.Writer, name string, first int) (context.Context, io.Writer, func()) {
	s := &loopStop{requested: make(chan struct{}), started: make(map[int]bool), status: fmt.Sprintf("%s #%d, checking repository before dispatch", name, first)}
	ctx, cancel := context.WithCancel(context.WithValue(parent, loopStopKey{}, s))

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	done := make(chan struct{})
	joined := make(chan struct{})
	w := &foregroundOutput{out: out}
	go func() {
		defer close(joined)
		for {
			select {
			case <-done:
				return
			case sig := <-signals:
				if sig == syscall.SIGTERM || stopRequested(ctx) {
					cancel()
					return
				}
				s.mu.Lock()
				status := s.status
				close(s.requested)
				s.mu.Unlock()
				fmt.Fprintf(w, "Stop requested: %s. Stopping at the next recoverable handoff before new work. Ctrl+C again forces cancellation and may interrupt agents or leave writes unconfirmed.\n", status)
			}
		}
	}()
	return ctx, w, func() {
		signal.Stop(signals)
		close(done)
		<-joined
		cancel()
	}
}

func stopState(ctx context.Context) *loopStop {
	s, _ := ctx.Value(loopStopKey{}).(*loopStop)
	return s
}

func stopSignal(ctx context.Context) <-chan struct{} {
	if s := stopState(ctx); s != nil {
		return s.requested
	}
	return nil
}

func stopRequested(ctx context.Context) bool {
	select {
	case <-stopSignal(ctx):
		return true
	default:
		return false
	}
}

func stopBeforeWork(ctx context.Context) error {
	if stopRequested(ctx) {
		return errLoopStopped
	}
	return nil
}

func loopStatus(ctx context.Context, status string) {
	if s := stopState(ctx); s != nil {
		s.mu.Lock()
		s.status = status
		s.mu.Unlock()
	}
}

func selectLoopItem(ctx context.Context, n int, label string) {
	if s := stopState(ctx); s != nil {
		s.item = n
		loopStatus(ctx, label+", waiting for admission before dispatch")
	}
}

func startedLoopItem(ctx context.Context, status string) {
	if s := stopState(ctx); s != nil {
		s.started[s.item] = true
		loopStatus(ctx, status)
	}
}

// An unverified handoff cannot be released or automatically observed.
func stopForInspection(ctx context.Context, reason string) error {
	if s := stopState(ctx); s != nil {
		s.inspect = reason
	}
	return errLoopStopped
}

func waitUntilStop(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-stopSignal(ctx):
		return errLoopStopped
	case <-timer.C:
		return nil
	}
}

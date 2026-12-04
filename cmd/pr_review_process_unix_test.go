//go:build unix

package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPRReviewCancellationStopsChildProcesses(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	finished := filepath.Join(dir, "finished")
	t.Setenv("REVIEW_TEST_STARTED", started)
	t.Setenv("REVIEW_TEST_FINISHED", finished)

	deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()
	result := make(chan error, 1)
	r := prReadyReviews{out: io.Discard}
	go func() {
		result <- r.runCommand(ctx, `(touch "$REVIEW_TEST_STARTED"; sleep 1; touch "$REVIEW_TEST_FINISHED") & wait`, "owner/repo")
	}()
	for {
		if _, err := os.Stat(started); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if err := waitPRPoll(deadline, 10*time.Millisecond); err != nil {
			t.Fatal("review child did not start")
		}
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runCommand() = %v, want cancellation", err)
		}
	case <-deadline.Done():
		t.Fatal("review command did not stop after cancellation")
	}
	// A descendant left alive would finish its sleep and leave this file.
	if err := waitPRPoll(deadline, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(finished); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("review child continued after cancellation: %v", err)
	}
}

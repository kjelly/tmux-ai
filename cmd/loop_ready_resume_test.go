package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// A job that launches its own Ready agent resumes in the Ready phase without
// confirmation, after closing the Ready agent it launched (#89).
func TestLoopJobResumesReadyPhase(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "tmux-socket")
	if err := os.WriteFile(socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	identity := socket + "\t1700000000\t4242"
	for _, tc := range []struct {
		name       string
		readyAgent string
		progress   loopProgress
		panes      string
		listErr    error
		wantErr    bool
		wantKill   bool
	}{
		{name: "the Ready agent still runs", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: identity},
			panes: "%1\t" + socket + "\t1700000000\t11\n%7\t" + identity + "\n", wantKill: true},
		{name: "the pane ID names another process", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: identity},
			panes: "%7\t" + socket + "\t1700000000\t9999\n"},
		{name: "the Ready agent pane closed", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: identity}, panes: "%1\t" + socket + "\t1700000000\t11\n"},
		{name: "its tmux server exited", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: filepath.Join(t.TempDir(), "gone") + "\t1\t2"}},
		{name: "no Ready agent is recorded", readyAgent: "codex", progress: loopProgress{Phase: "ready"}, wantErr: true},
		{name: "progress saved before Ready agents were recorded", readyAgent: "codex", progress: loopProgress{Phase: "ready", Pane: "%7", Identity: identity},
			panes: "%7\t" + identity + "\n", wantErr: true},
		{name: "tmux cannot list the panes", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: identity},
			listErr: errors.New("lost server"), wantErr: true},
		{name: "the Draft phase needs a person", readyAgent: "codex", progress: loopProgress{Phase: "draft", ReadyPane: "%7", ReadyIdentity: identity}, wantErr: true},
		{name: "a Ready pane the job did not launch needs a person", progress: loopProgress{Phase: "ready"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ex := tmux.NewFakeExecutor()
			var calls [][]string
			ex.ExecHook = func(args []string) (string, bool, error) {
				calls = append(calls, args)
				if slices.Contains(args, "list-panes") {
					return tc.panes, true, tc.listErr
				}
				return "", true, nil
			}
			s := &loopServer{dir: dir, wake: make(chan struct{}, 1), executor: ex}
			options := testPRLoopOptions()
			options.ReadyAgent = tc.readyAgent
			r, err := s.request(loopRequest{Action: "submit", Spec: &loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{42}, Options: options}})
			if err != nil {
				t.Fatal(err)
			}
			_, _, cancel, err := s.take(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			tc.progress.Item, tc.progress.PR = 42, 42
			if err := saveLoopJSON(loopJobPath(dir, r.ID, ".progress.json"), tc.progress); err != nil {
				t.Fatal(err)
			}
			if _, err := s.request(loopRequest{Action: "stop", ID: r.ID}); err != nil {
				t.Fatal(err)
			}
			if err := s.finish(r.ID, false, context.Canceled); err != nil {
				t.Fatal(err)
			}
			_, err = s.request(loopRequest{Action: "resume", ID: r.ID})
			killed := slices.ContainsFunc(calls, func(args []string) bool { return slices.Equal(args, []string{"-S", socket, "kill-pane", "-t", "%7"}) })
			if killed != tc.wantKill {
				t.Fatalf("killed = %v, tmux calls = %q", killed, calls)
			}
			saved, perr := s.progress(s.jobs[0])
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "jobs resume ID --confirmed --retry") || s.jobs[0].State != jobStopped || perr != nil || saved.ReadyPane != tc.progress.ReadyPane {
					t.Fatalf("resume = %v, job = %+v, progress = %+v", err, s.jobs[0], saved)
				}
				return
			}
			if err != nil || s.jobs[0].State != jobQueued || perr != nil || saved.ReadyPane != "" || saved.ReadyIdentity != "" || saved.Phase != "ready" {
				t.Fatalf("resume = %v, job = %+v, progress = %+v", err, s.jobs[0], saved)
			}
		})
	}
}

// A Ready agent launch forgets the Ready agent recorded before it, so a stop
// before the new pane is recorded leaves no record for a resume to trust.
func TestManagedReadyLaunchForgetsRecordedReadyAgent(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecHook = func(args []string) (string, bool, error) {
		return "", true, errors.New("stopped while starting")
	}
	progress := loopProgress{Phase: "ready", Pane: "%3", Identity: "/tmp/a\t1\t300", ReadyPane: "%3", ReadyIdentity: "/tmp/a\t1\t300"}
	saved := loopProgress{}
	options := prLoopOptions{jobProgress: &progress, saveJobProgress: func() error { saved = progress; return nil }}
	a := managedPRAgents{executor: ex, options: options, checkout: t.TempDir()}
	if _, err := a.launchAgent(context.Background(), 42, prReady, "codex"); err == nil {
		t.Fatal("launch succeeded")
	}
	if saved.ReadyPane != "" || saved.ReadyIdentity != "" || saved.Pane != "%3" {
		t.Fatalf("saved progress = %+v", saved)
	}
}

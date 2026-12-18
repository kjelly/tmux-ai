package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// A job that launches its own Ready agent resumes in the Ready phase without
// confirmation once the Ready agent it launched is gone, and never closes a
// pane itself (#89).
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
	}{
		{name: "the Ready agent still runs", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: identity},
			panes: "%1\t" + socket + "\t1700000000\t11\n%7\t" + identity + "\n", wantErr: true},
		{name: "the pane ID names another process", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: identity},
			panes: "%7\t" + socket + "\t1700000000\t9999\n"},
		{name: "the Ready agent pane closed", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: identity}, panes: "%1\t" + socket + "\t1700000000\t11\n"},
		{name: "its tmux server exited", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7", ReadyIdentity: filepath.Join(t.TempDir(), "gone") + "\t1\t2"}},
		{name: "the Ready pane has no identity", readyAgent: "codex", progress: loopProgress{Phase: "ready", ReadyPane: "%7"}, wantErr: true},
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
			// Holding the queue controls release, independently of whether
			// the server requires confirmation to retry.
			for _, hold := range []bool{true, false} {
				job := *s.jobs[0]
				job.Hold = hold
				task := projectJobTasks(context.Background(), ex, job, tc.progress, nil)[0]
				want := "tmux-ai jobs resume " + r.ID
				if tc.wantErr {
					want += " --confirmed --retry"
				}
				if !strings.HasSuffix(task.Next, want) ||
					strings.Contains(task.Next, "jobs release "+r.ID+" --confirmed") != hold {
					t.Errorf("hold=%v: next = %q, want resume action %q", hold, task.Next, want)
				}
			}
			calls = nil // Count only the server calls below.
			_, err = s.request(loopRequest{Action: "resume", ID: r.ID})
			if slices.ContainsFunc(calls, func(args []string) bool { return !slices.Contains(args, "list-panes") }) {
				t.Fatalf("tmux calls = %q, want only list-panes", calls)
			}
			saved, perr := s.progress(s.jobs[0])
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "jobs resume ID --confirmed --retry") || s.jobs[0].State != jobStopped || perr != nil || saved.ReadyPane != tc.progress.ReadyPane {
					t.Fatalf("resume = %v, job = %+v, progress = %+v", err, s.jobs[0], saved)
				}
				return
			}
			if err != nil || s.jobs[0].State != jobQueued || perr != nil || !reflect.DeepEqual(saved, tc.progress) {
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

// A resumed item keeps its saved phase and Ready agent when GitHub cannot be
// reached, so the next resume still needs no confirmation (#89). A new item
// starts from an empty record.
func TestPRBatchKeepsResumedItemProgressWhenGitHubFails(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho 'GitHub is unavailable' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	identity := "/tmp/a\t1\t300"
	for _, tc := range []struct {
		name  string
		saved loopProgress
		want  loopProgress
	}{
		{name: "the resumed item", saved: loopProgress{Item: 42, PR: 42, Phase: "ready", Pane: "%3", Identity: identity, ReadyPane: "%3", ReadyIdentity: identity},
			want: loopProgress{Item: 42, PR: 42, Phase: "ready", Pane: "%3", Identity: identity, ReadyPane: "%3", ReadyIdentity: identity}},
		{name: "a new item", saved: loopProgress{Item: 41, PR: 41, Phase: "ready", Pane: "%3", Identity: identity, ReadyPane: "%3", ReadyIdentity: identity},
			want: loopProgress{Item: 42, PR: 42, Phase: "checking GitHub", Pane: "%3", Identity: identity}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			progress := tc.saved
			options := testPRLoopOptions()
			options.DraftPane, options.ReadyPane = "%1", "%2"
			options.jobProgress = &progress
			options.saveJobProgress = func() error { return nil }
			if err := runPRBatch(context.Background(), options, []int{42}, nil, io.Discard); err == nil {
				t.Fatal("runPRBatch succeeded without GitHub")
			}
			if !reflect.DeepEqual(progress, tc.want) {
				t.Fatalf("progress = %+v, want %+v", progress, tc.want)
			}
		})
	}
}

// Any managed launch forgets the recorded Ready agent: a resumed item keeps
// its saved Ready phase while an Issue or review agent may start.
func TestManagedLaunchForgetsReadyAgentInEveryPhase(t *testing.T) {
	for _, phase := range []prPhase{prDraft, issueImplementation, prSupplementalReview} {
		ex := tmux.NewFakeExecutor()
		ex.ExecHook = func(args []string) (string, bool, error) { return "", true, errors.New("stopped while starting") }
		progress := loopProgress{Phase: "ready", ReadyPane: "%3", ReadyIdentity: "/tmp/a\t1\t300"}
		options := prLoopOptions{jobProgress: &progress, saveJobProgress: func() error { return nil }}
		a := managedPRAgents{executor: ex, options: options, checkout: t.TempDir()}
		if _, err := a.launchAgent(context.Background(), 42, phase, "codex"); err == nil {
			t.Fatalf("%s launch succeeded", phase)
		}
		if progress.ReadyPane != "" || progress.ReadyIdentity != "" {
			t.Fatalf("%s launch kept the Ready agent: %+v", phase, progress)
		}
	}
}

package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAcceptancePreviewBothLoops(t *testing.T) {
	for _, issues := range []bool{false, true} {
		cmd := newLoopCommand(issues)
		t.Run(cmd.Name(), func(t *testing.T) {
			dir := t.TempDir()
			sentinel := filepath.Join(dir, "secret-marker")
			cmd.SetArgs([]string{"16", "--agent", "codex", "--dry-run", "--stable-polls", "1", "--acceptance-command", "touch " + sentinel})
			ctx := context.WithValue(t.Context(), forgeContextKey{}, &candidateLoopForge{})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			if err := cmd.ExecuteContext(ctx); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "Would run external acceptance") || strings.Contains(out.String(), sentinel) {
				t.Fatal(out.String())
			}
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}

// The only remote is an offline Git repository with separate PR and base
// commits. Exercise the real fetch, detached checkout and shell process.
func acceptanceRepo(t *testing.T) *draftReadyGate {
	t.Helper()
	g := candidateGitHub(t)
	root := os.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := initPRCheckoutRepository(t, filepath.Join(root, "source"))
	base := checkoutGit(t, repo, "rev-parse", "HEAD")
	publishFile(t, filepath.Join(repo, "tracked.txt"), "candidate\n")
	checkoutGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-am", "change")
	checkoutGit(t, repo, "update-ref", "refs/pull/17/head", "HEAD")
	checkoutGit(t, repo, "config", "--global", "url."+repo+".insteadOf", "https://github.com/example/project")
	t.Setenv("TEST_HEAD", checkoutGit(t, repo, "rev-parse", "HEAD"))
	t.Setenv("TEST_BASE", base)
	t.Setenv("TEST_DRAFT", "false")
	g.out = io.Discard
	return g
}

const offlineAcceptance = `set -eu
echo secret-output >&2
echo "$PWD" >> "$TMPDIR/runs"
test "$PWD" = "$TMUX_AI_PR_WORKDIR"
test "$TMUX_AI_PR_REPO" = example/project
test "$TMUX_AI_PR_NUMBER" = 17
test "$TMUX_AI_PR_URL" = https://github.com/example/project/pull/17
test "$(git rev-parse HEAD)" = "$TMUX_AI_PR_HEAD"
test "$TEST_HEAD" = "$TMUX_AI_PR_HEAD"
test "$TEST_BASE" = "$TMUX_AI_PR_BASE"
test "$(cat tracked.txt)" = candidate
test "$(git show "$TMUX_AI_PR_BASE:tracked.txt")" = baseline
if [ "${TEST_EXIT:-0}" = 0 ]; then touch "$TMPDIR/passed"; fi
exit "${TEST_EXIT:-0}"`

type acceptanceForge struct {
	objectIDForge
	direct    bool
	submit    func()
	retryRead bool
}

func (f *acceptanceForge) phase(context.Context, string, int) (prPhase, error) {
	if f.direct {
		return prReady, nil
	}
	return prDraft, nil
}

func (f *acceptanceForge) workflow(context.Context, string, int) (prWorkflowView, error) {
	phase := prReady
	if _, err := os.Stat(filepath.Join(os.TempDir(), "merged")); err == nil {
		phase = prMerged
	}
	return prWorkflowView{URL: candidateURL, Head: os.Getenv("TEST_HEAD"), phase: phase}, nil
}

func (f *acceptanceForge) reviewRepo(url string, n int) (string, error) {
	return reviewRepoFromPRURL(url, n)
}

func (f *acceptanceForge) revision(ctx context.Context, url string, n int) (genericPRRevision, error) {
	if f.submit != nil {
		f.submit()
	}
	// The first read after a successful command loses its connection.
	if _, err := os.Stat(filepath.Join(os.TempDir(), "passed")); err == nil && !f.retryRead {
		f.retryRead = true
		return genericPRRevision{}, &prQueryError{context.DeadlineExceeded}
	}
	rev, err := f.objectIDForge.revision(ctx, url, n)
	if _, err := os.Stat(filepath.Join(os.TempDir(), "change-head")); err == nil {
		rev.head = cachedTip
	}
	if _, err := os.Stat(filepath.Join(os.TempDir(), "drift")); err == nil {
		rev.base = cachedTip
	}
	return rev, err
}

func TestAcceptanceBothLoops(t *testing.T) {
	for _, kind := range []string{"pr-loop", "issue-loop"} {
		for _, entry := range []string{"draft", "ready", "disabled", "base changed before Enter"} {
			t.Run(kind+"/"+entry, func(t *testing.T) {
				g := acceptanceRepo(t)
				root := os.TempDir()
				realGit, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				installObjectIDAgents(t)
				publishFile(t, filepath.Join(root, "git"), `#!/bin/sh
if [ "$*" = "branch --show-current" ]; then echo topic; exit 0; fi
exec `+shellQuote(realGit)+` "$@"
`)
				f := &acceptanceForge{direct: entry != "draft"}
				if !f.direct {
					t.Setenv("TEST_DRAFT", "true")
				}
				ctx, stop := context.WithTimeout(context.WithValue(t.Context(), forgeContextKey{}, f), 10*time.Second)
				defer stop()
				o := testPRLoopOptions()
				o.DraftPane, o.ReadyPane = "%33", "%34"
				o.DraftCommand, o.ReadyCommand = githubForge{}.prompts(false)
				o.GenericPrompts, o.PollInterval, o.StablePolls = true, time.Millisecond, 1
				o.AcceptanceCommand = offlineAcceptance
				if entry == "disabled" {
					o.AcceptanceCommand = ""
				}
				if f.direct {
					// Direct Ready has no earlier independent Draft approval.
					file := filepath.Join(root, "tmux")
					script, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					want := "External acceptance passed for HEAD $TEST_HEAD and live base $TEST_BASE"
					if entry == "disabled" {
						want = candidateURL
					}
					publishFile(t, file, strings.Replace(string(script), "accepted HEAD $TEST_HEAD and live base $TEST_BASE", want, 1))
					o.ReviewCommands = []string{"echo review >> \"$TMPDIR/sent\""}
					if entry == "base changed before Enter" {
						o.ReviewCommands = []string{"touch \"$TMPDIR/drift\""}
					}
				}
				var out bytes.Buffer
				var issues *issueLoop
				n := 17
				if kind == "issue-loop" {
					n = 16
					issues = &issueLoop{options: o, out: &out, repo: issueLoopRepository{ID: "R", URL: "https://github.com/example/project"}}
				}
				run := func(ctx context.Context) error { return runPRBatch(ctx, o, []int{n}, issues, &out) }
				if !f.direct {
					first, cancel := context.WithCancel(ctx)
					defer cancel()
					f.cancel = cancel
					if err := run(first); !errors.Is(err, context.Canceled) {
						t.Fatalf("interrupt: %v\n%s", err, &out)
					}
					data, err := os.ReadFile(filepath.Join(root, "draft"))
					if err != nil {
						t.Fatal(err)
					}
					dir := strings.TrimSpace(string(data))
					if err := g.draftCandidate(ctx, dir, "begin", "", "", io.Discard); err != nil {
						t.Fatal(err)
					}
					submit := func() error { return g.draftCandidate(t.Context(), dir, "submit", "checks passed", "", io.Discard) }
					if err := submit(); !errors.Is(err, errAcceptance) {
						t.Fatalf("early submit: %v", err)
					}
					o.Observe = true
					f.submit = func() {
						data, _ := os.ReadFile(filepath.Join(dir, acceptanceFile))
						if !bytes.Contains(data, []byte(`"result":"passed"`)) {
							return
						}
						f.submit = nil
						if err := submit(); err != nil {
							t.Fatal(err)
						}
					}
				}
				if entry == "draft" || entry == "ready" {
					t.Setenv("TEST_EXIT", "7")
					if err := run(ctx); !errors.Is(err, errAcceptance) || !strings.Contains(err.Error(), "exit 7") {
						t.Fatalf("failure: %v\n%s", err, &out)
					}
					sent, _ := os.ReadFile(filepath.Join(root, "sent"))
					if strings.Contains(string(sent), "ready") || strings.Contains(string(sent), "review") {
						t.Fatalf("dispatched on failure: %s", sent)
					}
				}
				t.Setenv("TEST_EXIT", "0")
				err = run(ctx)
				if entry == "base changed before Enter" {
					if !errors.Is(err, errAcceptance) {
						t.Fatalf("drift: %v\n%s", err, &out)
					}
					if _, err := os.Stat(filepath.Join(root, "sent")); !os.IsNotExist(err) {
						t.Fatal("unexpected delivery")
					}
					return
				}
				if err != nil {
					t.Fatalf("run: %v\n%s", err, &out)
				}
				sent, _ := os.ReadFile(filepath.Join(root, "sent"))
				want := "review\nready\n"
				if !f.direct {
					want = "draft\n" + want
				}
				if string(sent) != want || strings.Contains(out.String(), "secret-output") || f.retryRead != (entry != "disabled") {
					t.Fatalf("sent=%q\n%s", sent, &out)
				}
				runs, _ := os.ReadFile(filepath.Join(root, "runs"))
				count := 2
				if entry == "disabled" {
					count = 0
				}
				if strings.Count(string(runs), "\n") != count {
					t.Fatalf("runs=%s\n%s", runs, &out)
				}
				for _, dir := range strings.Fields(string(runs)) {
					if _, err := os.Stat(dir); !os.IsNotExist(err) {
						t.Fatalf("checkout leaked: %s", dir)
					}
				}
			})
		}
	}
}

type acceptanceConfigForge struct{ candidateLoopForge }

func (*acceptanceConfigForge) repository(context.Context, string) (issueLoopRepository, error) {
	return issueLoopRepository{ID: "R", host: "github.com", path: "example/project"}, nil
}

func TestAcceptanceRepoConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	publishFile(t, path, "loop:\n  acceptance_commands:\n    example/project: echo confidential\n")
	cfg, _, err := loadUserConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		disabled bool
	}{
		{"example/project", false}, {"other", true}, {"override", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newPRLoopCommand()
			args := []string{"17", "--agent", "codex", "--dry-run", "--stable-polls", "1"}
			config := cfg
			if tc.name == "other" {
				config.Loop.AcceptanceCommands = map[string]string{"other/repo": "secret"}
			}
			if tc.name == "override" {
				args = append(args, "--acceptance-command", "")
			}
			cmd.SetArgs(args)
			ctx := context.WithValue(t.Context(), userConfigKey{}, config)
			ctx = context.WithValue(ctx, forgeContextKey{}, &acceptanceConfigForge{})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			if err := cmd.ExecuteContext(ctx); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), "Would run external acceptance") == tc.disabled || strings.Contains(out.String(), "confidential") {
				t.Fatal(out.String())
			}
		})
	}
}

func TestAcceptanceRestart(t *testing.T) {
	g := acceptanceRepo(t)
	t.Setenv("TEST_EXIT", "0")
	o := testPRLoopOptions()
	o.AcceptanceCommand = offlineAcceptance
	for i := range 3 {
		fresh, err := newDraftReadyGate(g.url, g.number)
		if err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			o.AcceptanceCommand = "# new settings\n" + offlineAcceptance
		}
		fresh.out, fresh.acceptanceKey = io.Discard, o.acceptanceKey()
		r, err := fresh.runAcceptance(t.Context(), o, nil)
		if err != nil || r.Result != "passed" {
			t.Fatalf("result=%+v err=%v", r, err)
		}
		runs, _ := os.ReadFile(filepath.Join(os.TempDir(), "runs"))
		if strings.Count(string(runs), "\n") != 1+i/2 {
			t.Fatalf("run %d: %s", i, runs)
		}
		data, err := os.ReadFile(g.acceptancePath())
		if err != nil || bytes.Contains(data, []byte("secret-output")) {
			t.Fatalf("record=%q err=%v", data, err)
		}
	}
}

func TestAcceptanceInterruptions(t *testing.T) {
	for _, tc := range []struct {
		name, command, result string
		code                  int
	}{
		{"launch", "nonexistent-tmux-ai-acceptance-program", "start_failed", 127},
		{"head", "touch \"$TMPDIR/change-head\"", "version_changed", 0},
		{"base", "touch \"$TMPDIR/drift\"", "version_changed", 0},
		{"checkout", `git checkout --detach "$TMUX_AI_PR_BASE"`, "version_changed", 0},
		{"timeout", "sleep 20", "timed_out", -1},
		{"cancel", `(touch "$TMPDIR/started"; sleep 0.5; touch "$TMPDIR/continued") & wait`, "canceled", -1},
		{"stop", `(touch "$TMPDIR/started"; sleep 0.5; touch "$TMPDIR/continued") & wait`, "canceled", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := acceptanceRepo(t)
			ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), forgeContextKey{}, &acceptanceForge{}), 5*time.Second)
			defer cancel()
			o := testPRLoopOptions()
			o.AcceptanceCommand = tc.command
			g.acceptanceKey = o.acceptanceKey()
			if tc.name == "timeout" {
				o.PhaseTimeout = time.Second
			}
			interrupted := tc.name == "cancel" || tc.name == "stop"
			if interrupted {
				interrupt := cancel
				if tc.name == "stop" {
					// The first Ctrl+C leaves the runner's own context alive.
					stop := &loopStop{requested: make(chan struct{}), started: make(map[int]bool)}
					ctx = context.WithValue(ctx, loopStopKey{}, stop)
					interrupt = func() { close(stop.requested) }
				}
				started := filepath.Join(os.TempDir(), "started")
				done := make(chan struct{})
				go func() {
					defer close(done)
					for ctx.Err() == nil {
						if _, err := os.Stat(started); err == nil {
							interrupt()
							return
						}
						time.Sleep(time.Millisecond)
					}
				}()
				defer func() { cancel(); <-done }()
			}
			r, err := g.runAcceptance(ctx, o, nil)
			if !errors.Is(err, errAcceptance) || r.Result != tc.result || r.ExitCode != tc.code {
				t.Fatalf("result=%+v err=%v", r, err)
			}
			if errors.Is(err, errLoopStopped) != (tc.name == "stop") {
				t.Fatalf("stop classification: %v", err)
			}
			saved, err := g.readAcceptance(r.draftReadyCandidate, g.acceptanceKey)
			if err != nil || saved != r {
				t.Fatalf("saved=%+v err=%v", saved, err)
			}
			if interrupted {
				time.Sleep(550 * time.Millisecond)
				if _, err := os.Stat(filepath.Join(os.TempDir(), "continued")); !os.IsNotExist(err) {
					t.Fatal("canceled command left child running")
				}
			}
		})
	}
}

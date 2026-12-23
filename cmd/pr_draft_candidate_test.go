package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const (
	candidateURL = "https://github.com/example/project/pull/17"
	pushedHead   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	liveTip      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cachedTip    = "cccccccccccccccccccccccccccccccccccccccc"
)

func candidateFixture(t *testing.T) (*draftReadyGate, *genericPRTask, *tmux.FakeExecutor) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	t.Setenv("TEST_HEAD", pushedHead)
	t.Setenv("TEST_BASE", liveTip)
	t.Setenv("TEST_CACHED", cachedTip)
	t.Setenv("TEST_DRAFT", "true")
	t.Setenv("TEST_EVENT", "first")
	t.Setenv("TEST_NUMBER", "17")
	t.Setenv("TEST_FAIL", "")
	const gh = `#!/bin/sh
[ "$1 $2" = "api --hostname" ] && [ "$8" = 'url=https://github.com/example/project/pull/17' ] || exit 91
case "$6" in *'baseRef { target { oid } }'*) ;; *) exit 92;; esac
[ -z "$TEST_FAIL" ] || exit 93
printf '{"data":{"resource":{"number":%s,"state":"OPEN","isDraft":%s,"isInMergeQueue":false,"headRefOid":"%s","baseRefOid":"%s","baseRef":{"target":{"oid":"%s"}},"draftTransitions":{"nodes":[{"id":"%s"}]},"timelineItems":{"nodes":[],"pageInfo":{"hasPreviousPage":false}}}}}' "$TEST_NUMBER" "$TEST_DRAFT" "$TEST_HEAD" "$TEST_CACHED" "$TEST_BASE" "$TEST_EVENT"
`
	if err := os.WriteFile(filepath.Join(root, "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	gate, err := newDraftReadyGate(candidateURL, 17)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.beginDraft(); err != nil {
		t.Fatal(err)
	}
	task, err := newGenericPRTask(17, prDraft, candidateURL)
	if err != nil {
		t.Fatal(err)
	}
	task.pane = "%33"
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
	ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "socket\n%33\n401"
	save, _, err := gate.prepareDraftTaskReceipt(t.Context(), ex, task, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(task.dir, "received"), 0700); err != nil {
		t.Fatal(err)
	}
	return gate, task, ex
}

func staleReady(t *testing.T, task *genericPRTask) []byte {
	t.Helper()
	data := fmt.Appendf(nil, `{"pr":17,"head_sha":%q,"base_sha":%q}`, pushedHead, cachedTip)
	if err := os.WriteFile(filepath.Join(task.dir, readyCandidateFile), data, 0600); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDraftCandidateLegacyMismatch(t *testing.T) {
	gate, task, _ := candidateFixture(t)
	staleReady(t, task)
	ok, err := gate.accept(t.Context(), task, nil, io.Discard)
	if ok || err == nil {
		t.Fatalf("accepted stale report: %v", err)
	}
	for _, want := range []string{"expected phase=draft", "actual phase=draft", pushedHead, liveTip, cachedTip, "live base", "--observe", "draft-candidate begin"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if !task.canResumeDraftAfter(t.Context(), err) {
		t.Fatal("lost recoverable Draft task")
	}
	if err := os.WriteFile(filepath.Join(task.dir, readyCandidateFile), fmt.Appendf(nil, `{"pr":17,"head_sha":%q,"base_sha":%q}`, pushedHead, liveTip), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := gate.accept(t.Context(), task, nil, io.Discard); ok || !errors.Is(err, errDraftHandoff) {
		t.Fatalf("edited report accepted: %v", err)
	}
}

func TestDraftCandidateSubmission(t *testing.T) {
	gate, task, ex := candidateFixture(t)
	run := func(action string, args ...string) {
		t.Helper()
		cmd, _, err := newDraftCandidateCommand().Find([]string{action})
		if err != nil || cmd.Name() != action {
			t.Fatalf("missing draft-candidate %s: %v", action, err)
		}
		cmd.SetContext(t.Context())
		cmd.SetOut(io.Discard)
		if err := cmd.Flags().Parse(args); err != nil {
			t.Fatal(err)
		}
		if err := cmd.RunE(cmd, []string{candidateURL, task.dir}); err != nil {
			t.Fatal(err)
		}
	}
	run("begin")
	original := staleReady(t, task)
	for range 2 {
		run("submit", "--verified", "integration passed", "--disputed", "covered by tests")
	}
	if err := gate.draftCandidate(t.Context(), task.dir, "submit", "other results", "", io.Discard); err == nil {
		t.Fatal("replaced the original verification")
	}
	reviews := 0
	for range 2 {
		resumed, err := gate.resumeDraftTask(t.Context(), ex, task.pane, nil, testPRLoopOptions(), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		ok, err := gate.accept(t.Context(), resumed, func(_ context.Context, c draftReadyCandidate, findings string) (draftReadyReview, error) {
			reviews++
			if c != (draftReadyCandidate{PR: 17, Head: pushedHead, Base: liveTip}) || !strings.Contains(findings, "covered by tests") || !strings.Contains(findings, "integration passed") {
				t.Fatalf("review: %+v %q", c, findings)
			}
			return draftReadyReview{draftReadyCandidate: c, Approved: new(bool), Reason: "regression"}, nil
		}, &out)
		var rejected *draftReadyRejection
		if ok || !errors.As(err, &rejected) {
			t.Fatalf("unexpected acceptance %v: %v %s", ok, err, &out)
		}
	}
	rounds, err := gate.reviewRounds()
	if err != nil || len(rounds) != 1 || reviews != 1 || !rounds[0].ReviewerRejected {
		t.Fatalf("reviews=%d %+v %v", reviews, rounds, err)
	}
	data, err := os.ReadFile(filepath.Join(task.dir, readyCandidateFile))
	if err != nil || !bytes.Equal(original, data) {
		t.Fatalf("lost original report: %s %v", data, err)
	}
	task.cleanup(io.Discard)
	if archived, err := os.ReadFile(gate.originalCandidate(task)); err != nil || !bytes.Equal(archived, original) {
		t.Fatalf("missing archive: %v", err)
	}
}

func TestDraftCandidateGuards(t *testing.T) {
	for _, tc := range []struct{ name, key, value, want string }{
		{"advanced base", "TEST_BASE", cachedTip, "live base mismatch"},
		{"new HEAD", "TEST_HEAD", cachedTip, "HEAD mismatch"},
		{"ready", "TEST_DRAFT", "false", "actual phase=ready"},
		{"returned to Draft", "TEST_EVENT", "second", "Draft assignment"},
		{"missing live base", "TEST_BASE", "", "valid live base"},
		{"failed query", "TEST_FAIL", "yes", "exit status"},
		{"wrong PR", "TEST_NUMBER", "18", "expected #17"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, task, _ := candidateFixture(t)
			run := func(action string) error {
				return gate.draftCandidate(t.Context(), task.dir, action, "passed", "", io.Discard)
			}
			if err := run("submit"); err == nil {
				t.Fatal("submitted without verification snapshot")
			}
			if err := run("begin"); err != nil {
				t.Fatal(err)
			}
			t.Setenv(tc.key, tc.value)
			for _, action := range []string{"submit", "begin"} {
				if err := run(action); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s: %v", action, err)
				}
			}
			if tc.name == "advanced base" {
				t.Setenv("TEST_BASE", liveTip)
				if err := run("submit"); err == nil {
					t.Fatal("expired verification revived after base returned")
				}
				if _, err := gate.accept(t.Context(), task, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "live base mismatch") {
					t.Fatalf("runner missed expired verification: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(task.dir, draftVerifiedFile)); !os.IsNotExist(err) {
				t.Fatal("published stale verification")
			}
		})
	}
}

func TestDraftCandidateReviewChanges(t *testing.T) {
	for _, when := range []string{"before", "during", "replacement", "replaced during review"} {
		t.Run(when, func(t *testing.T) {
			gate, task, _ := candidateFixture(t)
			for _, action := range []string{"begin", "submit"} {
				if err := gate.draftCandidate(t.Context(), task.dir, action, "passed", "", io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			change := func() {
				if strings.Contains(when, "replace") {
					if err := atomicReplaceFile(task.resumeReceipt, []byte(`{"Dir":"elsewhere"}`)); err != nil {
						t.Fatal(err)
					}
				} else {
					t.Setenv("TEST_BASE", cachedTip)
				}
			}
			during := strings.Contains(when, "during")
			if !during {
				change()
			}
			called := false
			ok, err := gate.accept(t.Context(), task, func(_ context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
				called = true
				change()
				return draftReadyReview{draftReadyCandidate: c, Approved: &called, Reason: "approved"}, nil
			}, io.Discard)
			if ok || err == nil || called != during {
				t.Fatalf("accepted=%v reviewed=%v err=%v", ok, called, err)
			}
			rounds, err := gate.reviewRounds()
			if err != nil || blockingCount(rounds) != 0 || (!during && len(rounds) != 0) || (during && (len(rounds) != 1 || rounds[0].Outcome != reviewRevisionChanged)) {
				t.Fatalf("rounds=%+v err=%v", rounds, err)
			}
			if a, err := gate.readApproval(); a != nil || err != nil {
				t.Fatalf("approval=%v err=%v", a, err)
			}
		})
	}
}

type candidateLoopForge struct {
	memoryLoopForge
	ready, checksRead int
	afterChecks       func()
}

func (*candidateLoopForge) name() string { return "github" }

func (*candidateLoopForge) target(context.Context, string, int) (prCheckoutTarget, error) {
	return prCheckoutTarget{Number: 17, URL: candidateURL, HeadRefName: "topic"}, nil
}
func (f *candidateLoopForge) revision(ctx context.Context, url string, n int) (genericPRRevision, error) {
	rev, err := githubForge{}.revision(ctx, url, n)
	if f.ready != 0 {
		rev.phase = prReady
	}
	return rev, err
}

func TestDraftCandidateObserveBothLoops(t *testing.T) {
	for _, kind := range []string{"pr-loop", "issue-loop"} {
		t.Run(kind, func(t *testing.T) {
			gate, task, _ := candidateFixture(t)
			staleReady(t, task)
			const fakeTmux = `#!/bin/sh
case "$1 $5" in
 'display-message #{pane_id}') echo "$4";;
 'display-message #{socket_path}'*) printf 'socket\n%%33\n401\n';;
 'display-message '*) echo '0|0||claude';;
 *) echo "$*" >> "$TMPDIR/unexpected"; exit 95;;
esac
`
			if err := os.WriteFile(filepath.Join(os.TempDir(), "tmux"), []byte(fakeTmux), 0700); err != nil {
				t.Fatal(err)
			}
			ctx := context.WithValue(t.Context(), forgeContextKey{}, &candidateLoopForge{})
			options := testPRLoopOptions()
			options.DraftPane, options.ReadyPane = "%33", "%34"
			options.GenericPrompts, options.Observe, options.StablePolls = true, true, 1
			options.MaxActions = 0
			var out bytes.Buffer
			var issues *issueLoop
			number := 17
			if kind == "issue-loop" {
				issues = &issueLoop{out: &out, options: options}
				number = 16
			}
			observe := func() error { return runPRBatch(ctx, options, []int{number}, issues, &out) }
			for range 2 {
				if err := observe(); !errors.Is(err, errDraftHandoff) {
					t.Fatalf("%s: %v", out.String(), err)
				}
			}
			for _, action := range []string{"begin", "submit"} {
				if err := gate.draftCandidate(ctx, task.dir, action, "passed", "", io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			// Model a stop between rejection and repair. A repeated observer must
			// reach the action limit without invoking a reviewer or sending any input.
			_, err := gate.accept(ctx, task, func(_ context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
				return draftReadyReview{draftReadyCandidate: c, Approved: new(bool), Reason: "regression"}, nil
			}, io.Discard)
			if !errors.As(err, new(*draftReadyRejection)) {
				t.Fatal(err)
			}
			for range 2 {
				if err := observe(); err == nil || !strings.Contains(err.Error(), "--max-actions") {
					t.Fatalf("%s: %v", out.String(), err)
				}
			}
			if rounds, err := gate.reviewRounds(); err != nil || len(rounds) != 1 || strings.Count(out.String(), "already rejected") != 2 {
				t.Fatalf("rounds=%v err=%v out=%s", rounds, err, &out)
			}
			if b, err := os.ReadFile(filepath.Join(os.TempDir(), "unexpected")); !os.IsNotExist(err) {
				t.Fatalf("unexpected tmux calls %s %v", b, err)
			}
		})
	}
}

func (f *candidateLoopForge) checks(context.Context, string, bool) ([]draftReadyCheck, error) {
	f.checksRead++
	if f.afterChecks != nil && f.checksRead == 2 {
		f.afterChecks()
	}
	return []draftReadyCheck{{Name: "integration", Bucket: "pass"}}, nil
}
func (*candidateLoopForge) verifyChecks(context.Context, string, []draftReadyCheck) error { return nil }
func (f *candidateLoopForge) setReady(_ context.Context, _ string, ready bool) error {
	if !ready {
		return errors.New("unexpected undo")
	}
	f.ready++
	return nil
}

func TestDraftCandidateReadyAfterChecks(t *testing.T) {
	for _, advance := range []bool{false, true} {
		t.Run(fmt.Sprintf("base moves during checks=%v", advance), func(t *testing.T) {
			gate, task, _ := candidateFixture(t)
			f := &candidateLoopForge{}
			ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
			// The final push may be newer than the dispatch. Only begin pins the candidate.
			t.Setenv("TEST_HEAD", cachedTip)
			if advance {
				f.afterChecks = func() { t.Setenv("TEST_BASE", pushedHead) }
			}
			for _, action := range []string{"begin", "submit"} {
				if err := gate.draftCandidate(ctx, task.dir, action, "passed", "", io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			reviewed := false
			ok, err := gate.accept(ctx, task, func(_ context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
				if c.Head != cachedTip || c.Base != liveTip {
					t.Fatalf("reviewed %+v", c)
				}
				reviewed = true
				return draftReadyReview{draftReadyCandidate: c, Approved: &reviewed, Reason: "approved"}, nil
			}, io.Discard)
			if !reviewed || f.checksRead != 2 || ok == advance || advance && !errors.As(err, new(*draftRevisionChangedError)) || !advance && err != nil {
				t.Fatalf("reviewed=%v checks=%d accepted=%v err=%v", reviewed, f.checksRead, ok, err)
			}
			if advance && f.ready != 0 || !advance && f.ready != 1 {
				t.Fatalf("Ready count %d", f.ready)
			}
		})
	}
}

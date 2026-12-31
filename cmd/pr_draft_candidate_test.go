package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const (
	candidateURL = "https://github.com/example/project/pull/17"
	pushedHead   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	liveTip      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cachedTip    = "cccccccccccccccccccccccccccccccccccccccc"
)

func candidateGitHub(t *testing.T) *draftReadyGate {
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
	return gate
}

func candidateFixture(t *testing.T) (*draftReadyGate, *genericPRTask, *tmux.FakeExecutor) {
	t.Helper()
	gate := candidateGitHub(t)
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
	task.boundCandidate = false // Legacy receipt.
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
				// The recorded expiry reaches the loop through the poll that
				// read the live revision, so it replaces the task instead of
				// stopping the Draft flow for a person.
				phase, err := gate.pollDraftState(t.Context(), false, true)
				var changed *draftRevisionChangedError
				if phase != prDraft || !errors.As(err, &changed) {
					t.Fatalf("poll missed the recorded expiry: %s, %v", phase, err)
				}
				if superseded, err := gate.supersededDraftTask(task); err != nil || !superseded {
					t.Fatalf("expired task was not replaced: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(task.dir, draftVerifiedFile)); !os.IsNotExist(err) {
				t.Fatal("published stale verification")
			}
		})
	}
}

func TestDraftCandidateReviewChanges(t *testing.T) {
	for _, when := range []string{"before", "during", "HEAD suffix during review", "base suffix during review", "replacement", "replaced during review", "reassigned during review", "ready during review"} {
		t.Run(when, func(t *testing.T) {
			gate, task, _ := candidateFixture(t)
			suffixChange := strings.Contains(when, "suffix")
			if suffixChange {
				t.Setenv("TEST_HEAD", sha256Head)
				t.Setenv("TEST_BASE", sha256Base)
			}
			for _, action := range []string{"begin", "submit"} {
				if err := gate.draftCandidate(t.Context(), task.dir, action, "passed", "", io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			change := func() {
				switch when {
				case "HEAD suffix during review":
					t.Setenv("TEST_HEAD", sha256Head[:63]+"0")
					return
				case "base suffix during review":
					t.Setenv("TEST_BASE", sha256Base[:63]+"0")
					return
				case "reassigned during review":
					t.Setenv("TEST_EVENT", "second")
				case "ready during review":
					t.Setenv("TEST_DRAFT", "false")
				}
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
			ctx := withLoopTiming(t.Context(), io.Discard, false)
			timer := timingFor(ctx)
			at := time.Unix(1000, 0)
			timer.now = func() time.Time { return at }
			timer.beginPR(17)
			timer.resume(nil)
			timer.enter("CI wait")
			at = at.Add(time.Minute)
			ok, err := gate.accept(ctx, task, func(_ context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
				at = at.Add(2 * time.Minute)
				called = true
				change()
				return draftReadyReview{draftReadyCandidate: c, Approved: &called, Reason: "approved"}, nil
			}, io.Discard)
			if ok || err == nil || called != during {
				t.Fatalf("accepted=%v reviewed=%v err=%v", ok, called, err)
			}
			wantRetry := when == "before" || when == "during" || suffixChange
			if retry, checkErr := gate.canRevalidateDraft(task, err); checkErr != nil || retry != wantRetry {
				t.Fatalf("retry=%v, check error=%v, review error=%v", retry, checkErr, err)
			}
			rounds, err := gate.reviewRounds()
			if err != nil || blockingCount(rounds) != 0 || (!during && len(rounds) != 0) || (during && (len(rounds) != 1 || rounds[0].Outcome != reviewRevisionChanged)) {
				t.Fatalf("rounds=%+v err=%v", rounds, err)
			}
			if during {
				got := rounds[0].Timing
				if got == nil || !got.Resumed || got.CIWaitMS != 60000 || got.ReviewMS != 120000 {
					t.Fatalf("saved timing = %+v", got)
				}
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
			// A scope decision on the same revision still needs a fresh review.
			for _, baseResult := range []string{"missing", "failed"} {
				r := reviewRound{Head: pushedHead, Base: liveTip, Outcome: reviewNeedsFix, ReviewerRejected: true,
					Reason: "[#250 case 2 HEAD=failed base=" + baseResult + "] incomplete run"}
				if err := gate.recordReviewRound(r, nil); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := observe(); !errors.Is(err, errDraftHandoff) {
					t.Fatalf("%s: %v", out.String(), err)
				}
			}
			if strings.Count(out.String(), "Repeated acceptance gap #250 case 2") != 2 {
				t.Fatalf("missing comparison on resume: %s", &out)
			}
			for _, action := range []string{"begin", "submit"} {
				if err := gate.draftCandidate(ctx, task.dir, action, "maintainer recorded partial delivery", "", io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			// Model a stop between rejection and repair. A repeated observer must
			// reach the action limit without invoking a reviewer or sending any input.
			reviews := 0
			_, err := gate.accept(ctx, task, func(_ context.Context, c draftReadyCandidate, findings string) (draftReadyReview, error) {
				reviews++
				if !strings.Contains(findings, "Repeated acceptance gap #250 case 2") || !strings.Contains(findings, "maintainer recorded partial delivery") {
					t.Fatalf("missing review context: %s", findings)
				}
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
			if rounds, err := gate.reviewRounds(); err != nil || len(rounds) != 3 || reviews != 1 || strings.Count(out.String(), "already rejected") != 2 {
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

func TestDraftCandidateRunnerOwnership(t *testing.T) {
	for _, attack := range []string{"replace pin", "erase pin", "replay legacy", "replace evidence", "lose mirror"} {
		t.Run(attack, func(t *testing.T) {
			g, task, ex := candidateFixture(t)
			t.Setenv("TEST_CACHED", liveTip)
			run := func(action string) error {
				return g.draftCandidate(t.Context(), task.dir, action, "verified original", "", io.Discard)
			}
			if attack != "replay legacy" {
				if err := run("begin"); err != nil {
					t.Fatal(err)
				}
			}
			version := filepath.Join(task.dir, draftVersionFile)
			report := filepath.Join(task.dir, draftVerifiedFile)
			switch attack {
			case "replace pin":
				data, err := os.ReadFile(version)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("TEST_BASE", cachedTip)
				if err := os.WriteFile(version, bytes.ReplaceAll(data, []byte(liveTip), []byte(cachedTip)), 0600); err != nil {
					t.Fatal(err)
				}
				if err := run("submit"); err == nil {
					t.Fatal("relabelled old verification after modifying task snapshot")
				}
				return
			case "erase pin", "replay legacy":
				if attack == "erase pin" {
					if err := os.Remove(version); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("TEST_BASE", cachedTip)
				staleReady(t, task)
			default:
				if err := run("submit"); err != nil {
					t.Fatal(err)
				}
				if attack == "lose mirror" {
					if err := os.Remove(report); err != nil {
						t.Fatal(err)
					}
				} else {
					data, err := os.ReadFile(report)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(report, bytes.ReplaceAll(data, []byte("verified original"), []byte("changed")), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			resumed, err := g.resumeDraftTask(t.Context(), ex, task.pane, nil, testPRLoopOptions(), io.Discard)
			if attack == "erase pin" && err != nil && strings.Contains(err.Error(), "live base mismatch") {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			result, err := g.candidateReport(resumed)
			if attack == "erase pin" || attack == "replay legacy" {
				if err == nil || result.data != nil {
					t.Fatalf("accepted unbound legacy report: %v", err)
				}
			} else if err != nil || result.verified != "verified original" || result.candidate.Base != liveTip {
				t.Fatalf("lost runner evidence on restart: %q %v", result.verified, err)
			}
		})
	}
}

func TestDraftCandidateResumeInvalidatesPin(t *testing.T) {
	for _, tc := range []struct{ key, value, category string }{
		{"TEST_BASE", cachedTip, "live_base"}, {"TEST_HEAD", cachedTip, "head"},
		{"TEST_EVENT", "second", "assignment"}, {"TEST_DRAFT", "false", "phase"},
		{"TEST_FAIL", "yes", "query"}, {"TEST_BASE", "", "query"},
	} {
		t.Run(tc.category, func(t *testing.T) {
			g, task, ex := candidateFixture(t)
			if err := g.draftCandidate(t.Context(), task.dir, "begin", "", "", io.Discard); err != nil {
				t.Fatal(err)
			}
			restore := os.Getenv(tc.key)
			t.Setenv(tc.key, tc.value)
			_, err := g.resumeDraftTask(t.Context(), ex, task.pane, nil, testPRLoopOptions(), io.Discard)
			for _, field := range []string{"category=" + tc.category, "repair=false", "expected phase=draft HEAD=" + pushedHead + " live base=" + liveTip, "actual phase=", "tmux-ai pr-loop"} {
				if err == nil || !strings.Contains(err.Error(), field) {
					t.Errorf("missing %q in %v", field, err)
				}
			}
			t.Setenv(tc.key, restore)
			err = g.draftCandidate(t.Context(), task.dir, "submit", "old results", "", io.Discard)
			if (err == nil) != (tc.category == "query") {
				t.Fatalf("unexpected validity after recovery: %v", err)
			}
		})
	}
}

// A repair push is expired by the task's own begin before the runner polls.
// The recorded expiry must still reach the loop as a Draft revision change.
func TestDraftCandidateExpiryBeforePoll(t *testing.T) {
	g, task, _ := candidateFixture(t)
	if err := g.draftCandidate(t.Context(), task.dir, "begin", "", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := g.draftCandidate(t.Context(), task.dir, "submit", "passed", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	// The pinned HEAD is replaced by the repair commit and re-pinned before
	// the runner observes either change.
	t.Setenv("TEST_HEAD", cachedTip)
	if err := g.draftCandidate(t.Context(), task.dir, "begin", "", "", io.Discard); err == nil {
		t.Fatal("re-pinned an invalidated version")
	}
	phase, err := g.pollDraftState(t.Context(), false, true)
	var changed *draftRevisionChangedError
	if phase != prDraft || !errors.As(err, &changed) || !strings.Contains(err.Error(), "recorded an invalidated Draft version") {
		t.Fatalf("poll did not keep the Draft phase with the recorded expiry: %s, %v", phase, err)
	}
	if superseded, err := g.supersededDraftTask(task); err != nil || !superseded {
		t.Fatalf("expired task was not replaced: %v", err)
	}
}

func TestDraftCandidateCIPrompt(t *testing.T) {
	prompt := (&prDraftCI{dir: t.TempDir()}).prompt()
	if strings.Contains(prompt, "head_sha") || strings.Contains(prompt, "base_sha") || !strings.Contains(prompt, "draft-candidate begin") {
		t.Fatalf("built-in CI still asks the agent to select a revision: %s", prompt)
	}
}

func TestDraftCandidateCIBinding(t *testing.T) {
	t.Run("SHA1", func(t *testing.T) { testDraftCandidateCIBinding(t, pushedHead, liveTip, cachedTip) })
	t.Run("SHA256", func(t *testing.T) { testDraftCandidateCIBinding(t, sha256Head, sha256Base, sha256Base[:63]+"0") })
}

func testDraftCandidateCIBinding(t *testing.T, head, base, movedBase string) {
	g, task, ex := candidateFixture(t)
	t.Setenv("TEST_HEAD", head)
	t.Setenv("TEST_BASE", base)
	ci := &prDraftCI{dir: t.TempDir(), task: task}
	receipt, _, err := g.activeDraft(task.dir)
	if err != nil {
		t.Fatal(err)
	}
	receipt.CIDir = ci.dir
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicReplaceFile(task.resumeReceipt, data); err != nil {
		t.Fatal(err)
	}
	resumed, err := g.resumeDraftTask(t.Context(), ex, task.pane, nil, testPRLoopOptions(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ci.task = resumed
	path := filepath.Join(ci.dir, "handoff.json")
	request := prDraftCIHandoff{Request: strings.Repeat("a", 32), Checks: []string{"CI / build"}}
	write := func() {
		t.Helper()
		data, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicReplaceFile(path, data); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if _, err := ci.readHandoff(path); err == nil {
		t.Fatal("unverified CI request")
	}
	if err := g.draftCandidate(t.Context(), task.dir, "begin", "", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	got, err := ci.readHandoff(path)
	if err != nil || got.Head != head || got.Base != base || ci.prURL != candidateURL {
		t.Fatalf("bound CI: %+v, %v", got, err)
	}
	request.Head, request.Base = head, movedBase
	write()
	if _, err := ci.readHandoff(path); err == nil {
		t.Fatal("accepted agent-selected CI version")
	}
	ci.task = task
	if _, err := ci.readHandoff(path); !errors.Is(err, errDraftAssignmentChanged) {
		t.Fatalf("old receipt: %v", err)
	}
	page := bytes.ReplaceAll(draftCIPageJSON(head, movedBase, "", true, false), []byte(`"number":333`), []byte(`"number":17,"draftTransitions":{"nodes":[{"id":"first"}]}`))
	if response, err := draftCIFollowup(page, 17, got, &task.resumeDraftEvent); err != nil || !strings.Contains(response.prompt, "CI handoff expired") || response.result != nil {
		t.Fatalf("CI kept checks for an invalidated pin: %+v, %v", response, err)
	}
	if err := g.draftCandidate(t.Context(), task.dir, "submit", "old result", "", io.Discard); err == nil {
		t.Fatal("revived old CI after the base returned")
	}
}

func TestDraftCandidateRecheckBeforeMerge(t *testing.T) {
	g, task, _ := candidateFixture(t)
	f := &candidateLoopForge{}
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	for _, action := range []string{"begin", "submit"} {
		if err := g.draftCandidate(ctx, task.dir, action, "verified", "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	staleReady(t, task)
	var out bytes.Buffer
	reviews := 0
	ok, err := g.accept(ctx, task, func(_ context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
		reviews++
		approved := true
		return draftReadyReview{draftReadyCandidate: c, Approved: &approved, Reason: "approved"}, nil
	}, &out)
	if !ok || err != nil || reviews != 1 || f.ready != 1 || !strings.Contains(out.String(), "category=handoff repair=true") {
		t.Fatalf("review=%d ready=%d err=%v %s", reviews, f.ready, err, &out)
	}
	if err := g.verifyManualMergeApproval(ctx, pushedHead, liveTip); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_BASE", cachedTip)
	if err := g.verifyManualMergeApproval(ctx, pushedHead, liveTip); err == nil {
		t.Fatal("manual merge with obsolete approval")
	}
	if _, err := g.verified(ctx, prReady); err == nil {
		t.Fatal("direct merge prompt with obsolete approval")
	}
	if rounds, err := g.reviewRounds(); err != nil || len(rounds) != 1 || blockingCount(rounds) != 0 || rounds[0].Base != liveTip {
		t.Fatalf("rounds=%+v err=%v", rounds, err)
	}
}

func TestDraftCandidatePartialGraphQL(t *testing.T) {
	data := fmt.Appendf(nil, `{"errors":[{"message":"incomplete"}],"data":{"resource":{"number":17,"state":"OPEN","isDraft":true,"isInMergeQueue":false,"headRefOid":%q,"baseRef":{"target":{"oid":%q}},"draftTransitions":{"nodes":[]}}}}`, pushedHead, liveTip)
	if _, err := parseGenericPRRevision(data, 17); err == nil {
		t.Fatal("accepted partial revision")
	}
}

func TestDraftCandidateReplacement(t *testing.T) {
	g, task, ex := candidateFixture(t)
	for _, action := range []string{"begin", "submit"} {
		if err := g.draftCandidate(t.Context(), task.dir, action, "results", "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	next, err := newGenericPRTask(17, prDraft, candidateURL)
	if err != nil {
		t.Fatal(err)
	}
	next.pane = task.pane
	save, _, err := g.prepareDraftTaskReceipt(t.Context(), ex, next, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(next.dir, "received"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{draftVerifiedFile, draftVersionFile} {
		data, err := os.ReadFile(filepath.Join(task.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(next.dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.draftCandidate(t.Context(), task.dir, "submit", "results", "", io.Discard); err == nil {
		t.Fatal("expired task resubmitted")
	}
	if err := g.draftCandidate(t.Context(), next.dir, "submit", "results", "", io.Discard); err == nil {
		t.Fatal("reused old pin")
	}
	if report, err := g.candidateReport(next); err != nil || report.data != nil {
		t.Fatalf("replayed result: %+v %v", report, err)
	}
	other, err := newDraftReadyGate("https://github.com/example/another/pull/17", 17)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.draftCandidate(t.Context(), next.dir, "begin", "", "", io.Discard); err == nil {
		t.Fatal("accepted a different repository")
	}
}

func TestDraftCandidateRestartAfterReview(t *testing.T) {
	g, task, ex := candidateFixture(t)
	f := &candidateLoopForge{}
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	for _, action := range []string{"begin", "submit"} {
		if err := g.draftCandidate(ctx, task.dir, action, "verified", "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	reviews := 0
	review := func(_ context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
		reviews++
		approved := true
		return draftReadyReview{draftReadyCandidate: c, Approved: &approved, Reason: "approved"}, nil
	}
	// Interrupt the write immediately after the review is durable but
	// before recording or sending the Ready request.
	path := filepath.Join(g.dir, "approved.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if ok, err := g.accept(ctx, task, review, io.Discard); ok || err == nil || reviews != 1 || f.ready != 0 {
		t.Fatalf("review=%d ready=%d error=%v", reviews, f.ready, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	resumed, err := g.resumeDraftTask(ctx, ex, task.pane, nil, testPRLoopOptions(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := g.accept(ctx, resumed, review, io.Discard); !ok || err != nil {
		t.Fatalf("resume=%v %v", ok, err)
	}
	if rounds, err := g.reviewRounds(); err != nil || len(rounds) != 1 || reviews != 1 || f.ready != 1 || f.checksRead != 4 {
		t.Fatalf("review=%d rounds=%d ready=%d checks=%d err=%v", reviews, len(rounds), f.ready, f.checksRead, err)
	}
}

// A task that asked for a CI result cannot read anything else until the runner
// answers that request. When the pinned version expires while the request is
// outstanding, the notice must still be published: the loop replaces a
// superseded task, so a task blocked on its CI result would never read the
// replacement prompt.
type draftCICandidateFixture struct {
	gate   *draftReadyGate
	task   *genericPRTask
	ex     *tmux.FakeExecutor
	ci     *prDraftCI
	agents *managedPRAgents
	ciDir  string
}

const draftCITestRequest = "0123456789abcdef0123456789abcdef"

// draftCICandidateFixture prepares a verified Draft task whose only remaining
// pre-Ready work is one --wait-ci request, with mocked GitHub and pane identity.
func newDraftCICandidateFixture(t *testing.T) *draftCICandidateFixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("TEST_HEAD", pushedHead)
	t.Setenv("TEST_BASE", liveTip)
	t.Setenv("TEST_CACHED", cachedTip)
	const gh = `#!/bin/sh
case "$*" in
*"owner=example -f name=project"*)
	printf '{"data":{"repository":{"pullRequest":{"number":17,"state":"OPEN","isDraft":true,"headRefOid":"%s","baseRef":{"target":{"oid":"%s"}},"draftTransitions":{"nodes":[{"id":"first"}]},"commits":{"nodes":[{"commit":{"oid":"%s","statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[{"__typename":"StatusContext","context":"build","state":"SUCCESS"}]}}}}]}}}}}' "$TEST_HEAD" "$TEST_BASE" "$TEST_HEAD" ;;
*)
	printf '{"data":{"resource":{"number":17,"state":"OPEN","isDraft":true,"isInMergeQueue":false,"headRefOid":"%s","baseRefOid":"%s","baseRef":{"target":{"oid":"%s"}},"draftTransitions":{"nodes":[{"id":"first"}]},"timelineItems":{"nodes":[],"pageInfo":{"hasPreviousPage":false}}}}}' "$TEST_HEAD" "$TEST_CACHED" "$TEST_BASE" ;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	// The pane PID is 401. A fake ps reports the foreground group and the
	// process identity the saved receipt records.
	psDir := t.TempDir()
	groupFile, processFile := filepath.Join(psDir, "group"), filepath.Join(psDir, "process")
	if err := os.WriteFile(groupFile, []byte("401"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(processFile, []byte("Mon Dec 9 10:00:00 2026 claude --resume"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakePS := "#!/bin/sh\ncase \"$*\" in *tpgid*) cat \"" + groupFile + "\" || exit 1;; *) cat \"" + processFile + "\" || exit 1;; esac\n"
	if err := os.WriteFile(filepath.Join(psDir, "ps"), []byte(fakePS), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+psDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Pane PID 401 is a fixture: its exec image lives under a private proc root.
	procRoot := t.TempDir()
	image := filepath.Join(procRoot, "401")
	if err := os.Mkdir(image, 0o700); err != nil {
		t.Fatal(err)
	}
	fields := make([]string, 50)
	for i := range fields {
		fields[i] = "0"
	}
	fields[25] = "1000"
	for name, content := range map[string]string{"auxv": "auxv-1000", "stat": "401 (claude) S " + strings.Join(fields, " ")} {
		if err := os.WriteFile(filepath.Join(image, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	previousProcRoot := draftProcRoot
	draftProcRoot = procRoot
	t.Cleanup(func() { draftProcRoot = previousProcRoot })

	ctx := t.Context()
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
	t.Cleanup(func() { task.cleanup(io.Discard) })
	task.pane = "%33"
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
	ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n%33\n401"
	ciDir := filepath.Join(root, "tmux-ai-pr-ci-candidate")
	if err := os.Mkdir(ciDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ci := &prDraftCI{dir: ciDir}
	agents := &managedPRAgents{executor: ex, out: io.Discard, options: testPRLoopOptions(), draftCI: ci}
	save, _, err := gate.prepareDraftTaskReceipt(ctx, ex, task, agents, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := gate.draftCandidate(ctx, task.dir, "begin", "verified", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	handoffPath := filepath.Join(ciDir, "handoff.json")
	if err := os.WriteFile(handoffPath, fmt.Appendf(nil, `{"request":%q,"checks":["build"]}`, draftCITestRequest), 0o600); err != nil {
		t.Fatal(err)
	}
	ci.task = task
	return &draftCICandidateFixture{gate: gate, task: task, ex: ex, ci: ci, agents: agents, ciDir: ciDir}
}

func (f *draftCICandidateFixture) verify(ctx context.Context, result *prDraftCIHandoff) error {
	return f.gate.verifyDraftCIResult(ctx, f.ex, f.task, f.ciDir, result, time.Second)
}

func (f *draftCICandidateFixture) result(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.ciDir, "result-"+draftCITestRequest+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestDraftCIExpiryAnswersTheWaitingTask(t *testing.T) {
	movedTip := strings.Repeat("d", 40)
	t.Run("a pending request is told its handoff expired", func(t *testing.T) {
		f := newDraftCICandidateFixture(t)
		f.ci.verifyPublish = f.verify
		// The target branch advances while the task waits for its CI result.
		t.Setenv("TEST_BASE", movedTip)
		waiting, err := f.agents.pollDraftCI(t.Context(), 17, &f.task.resumeDraftEvent, f.verify)
		if err != nil || !waiting {
			t.Fatalf("waiting=%v err=%v", waiting, err)
		}
		if got := f.result(t); !strings.Contains(got, "CI handoff expired") {
			t.Fatalf("waiting task was not told its handoff expired: %q", got)
		}
		if f.ci.handoff != nil {
			t.Fatal("kept the handoff after answering its request")
		}
		// A result that reports checks must not reach a version that no longer
		// attests it.
		verdict := &prDraftCIHandoff{Request: draftCITestRequest, Head: pushedHead, Base: liveTip, Checks: []string{"build"}}
		if err := f.verify(t.Context(), verdict); !errors.Is(err, errDraftCIRevisionChanged) {
			t.Fatalf("published a verdict for an expired pin: %v", err)
		}
	})
	t.Run("a verdict that expires before publication answers with the expiry", func(t *testing.T) {
		f := newDraftCICandidateFixture(t)
		f.ci.verifyPublish = func(ctx context.Context, result *prDraftCIHandoff) error {
			if result != nil {
				// The live base advances after the CI query, before the last
				// check that separates verification from publication.
				t.Setenv("TEST_BASE", movedTip)
			}
			return f.verify(ctx, result)
		}
		waiting, err := f.agents.pollDraftCI(t.Context(), 17, &f.task.resumeDraftEvent, f.verify)
		if err != nil || !waiting {
			t.Fatalf("waiting=%v err=%v", waiting, err)
		}
		if got := f.result(t); !strings.Contains(got, "CI handoff expired") || strings.Contains(got, "checks passed") {
			t.Fatalf("published a verdict for an expired pin: %q", got)
		}
	})
}

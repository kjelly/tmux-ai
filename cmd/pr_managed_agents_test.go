package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestManagedAgentCommandPreservesShellLaunch(t *testing.T) {
	const launch = `MODE=review exec /bin/sh -c 'printf "%s" "$MODE"'`
	command, err := managedAgentCommand(launch)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/sh", "-c", command).CombinedOutput()
	if err != nil || string(out) != "review" {
		t.Fatalf("managed agent launch output = %q, error = %v", out, err)
	}
}

func TestPRLoopManagedDryRun(t *testing.T) {
	dir := fakePRGH(t)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("TMUXAI_TEST_PR_JSON", `{"number":333,"state":"OPEN","isDraft":false}`)
	args := []string{"333", "--repo", "owner/repo", "--draft-agent", "test-fixer",
		"--ready-agent", "test-reviewer", "--draft-command", "/prepare {pr}", "--ready-command", "review {pr}", "--stable-polls", "1", "--dry-run"}
	command := newPRLoopCommand()
	command.SetArgs(args)
	var out bytes.Buffer
	command.SetOut(&out)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ready -> test-reviewer: review 333") ||
		!strings.Contains(out.String(), "Would check out the PR in the current working directory") {
		t.Fatalf("unexpected dry-run output: %s", out.String())
	}
	out.Reset()
	command = newPRLoopCommand()
	command.SetArgs(append(args, "--isolated-checkout"))
	command.SetOut(&out)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Would prepare a dedicated clone") {
		t.Fatalf("unexpected isolated dry-run output: %s", out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "cache")); !os.IsNotExist(err) {
		t.Fatalf("dry run accessed the managed workspace: %v", err)
	}

	command = newPRLoopCommand()
	command.SetArgs(append(args, "--draft-pane", "%1"))
	command.SetOut(&out)
	command.SetErr(&out)
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "choose either") {
		t.Fatalf("expected mixed modes to be rejected: %v", err)
	}
}

func TestPRLoopManagedStartupRejectsMenu(t *testing.T) {
	for _, tc := range []struct {
		name, screen string
		ready        bool
	}{
		{"ASCII space", "Claude Code\n❯ Try reviewing a PR\n──────────────────", true},
		{"Claude non-breaking space", "✔ Update installed · Restart to update\n──────────────────\n❯\u00a0Try \"fix typecheck errors\"\n──────────────────\n  Opus | effort:high\n  ⏵⏵ auto mode on", true},
		{"narrow non-breaking space", "❯\u202fTry reviewing a PR", true},
		{"ASCII trust menu", "Quick safety check\n Do you trust this folder?\n ❯ 1. Yes, I trust this folder\n   2. No, exit\n Enter to confirm", false},
		{"Claude trust menu", "Quick safety check\n Do you trust this folder?\n ❯\u00a01.\u00a0Yes, I trust this folder\n   2. No, exit\n Enter to confirm", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := managedPRStartupReady(tc.screen); got != tc.ready {
				t.Fatalf("startup readiness = %t, want %t", got, tc.ready)
			}
		})
	}
}

func TestPRLoopManagedCallerCheckout(t *testing.T) {
	dir := fakePRGH(t)
	repo := initPRCheckoutRepository(t, filepath.Join(dir, "repo"))
	useManagedPRWorkingDirectory(t, repo)
	t.Setenv("TMUXAI_TEST_PR_HEAD", checkoutGit(t, repo, "rev-parse", "HEAD"))

	agents := managedPRAgents{options: prLoopOptions{Repo: "owner/repo"}, out: io.Discard}
	ctx := context.Background()
	worktree := filepath.Join(dir, "other-worktree")
	checkoutGit(t, repo, "worktree", "add", worktree, "pr-333")
	if err := agents.prepareCheckout(ctx, 333); err == nil || !strings.Contains(err.Error(), worktree) {
		t.Fatalf("expected occupied worktree in error, got %v", err)
	}
	if branch := checkoutGit(t, repo, "branch", "--show-current"); branch != "main" {
		t.Fatalf("caller branch after refusal = %q, want main", branch)
	}
	checkoutGit(t, repo, "worktree", "remove", worktree)
	if err := agents.prepareCheckout(ctx, 333); err != nil {
		t.Fatal(err)
	}
	agents.cleanupCheckout(ctx)
	if branch := checkoutGit(t, repo, "branch", "--show-current"); branch != "pr-333" {
		t.Fatalf("branch after batch = %q, want pr-333", branch)
	}
}

func TestPRLoopManagedCheckoutRejectsUnpublishedHead(t *testing.T) {
	dir := fakePRGH(t)
	repo := initPRCheckoutRepository(t, filepath.Join(dir, "repo"))
	useManagedPRWorkingDirectory(t, repo)
	checkoutGit(t, repo, "update-ref", "refs/pull/333/head", "pr-333")
	checkoutGit(t, repo, "config", "url."+repo+".insteadOf", "https://github.com/owner/repo")
	t.Setenv("TMUXAI_TEST_PR_HEAD", checkoutGit(t, repo, "rev-parse", "pr-333"))
	checkoutGit(t, repo, "switch", "pr-333")
	checkoutGit(t, repo, "-c", "user.name=PR loop test", "-c", "user.email=pr-loop@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "-qm", "unpublished", "--allow-empty")

	agents := managedPRAgents{options: prLoopOptions{Repo: "owner/repo"}, out: io.Discard}
	err := agents.prepareCheckout(context.Background(), 333)
	if err == nil || !strings.Contains(err.Error(), "is not an ancestor") {
		t.Fatalf("prepare checkout = %v", err)
	}
}

func TestPRLoopManagedCurrentCheckoutReadyHandoff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr string
	}{
		{name: "fast-forward"},
		{name: "already current"},
		{name: "diverged", wantErr: "is not an ancestor"},
		{name: "dirty tracked", wantErr: "has uncommitted changes"},
		{name: "dirty untracked", wantErr: "has uncommitted changes"},
		{name: "wrong branch", wantErr: "expected PR branch"},
		{name: "head moved before fetch", wantErr: "PR head changed"},
		{name: "head moved during startup", wantErr: "PR head changed"},
		{name: "checkout moved during startup", wantErr: "does not match PR head"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fakePRGH(t)
			repo := initPRCheckoutRepository(t, filepath.Join(dir, "repo"))
			remote := filepath.Join(dir, "remote")
			checkoutGit(t, dir, "clone", "-q", repo, remote)
			checkoutGit(t, repo, "config", "url."+remote+".insteadOf", "https://github.com/owner/repo")
			checkoutGit(t, repo, "config", "fetch.prune", "true")
			checkoutGit(t, repo, "config", "fetch.pruneTags", "true")
			checkoutGit(t, repo, "switch", "pr-333")
			base := checkoutGit(t, repo, "rev-parse", "HEAD")
			checkoutGit(t, repo, "tag", "local-only", base)
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(remote, "tracked.txt"), "published\n")
			checkoutGit(t, remote, "-c", "user.name=PR loop test", "-c", "user.email=pr-loop@example.invalid",
				"-c", "commit.gpgsign=false", "commit", "-qam", "published")
			head := checkoutGit(t, remote, "rev-parse", "HEAD")
			checkoutGit(t, remote, "update-ref", "refs/pull/333/head", head)
			t.Setenv("TMUXAI_TEST_PR_HEAD", head)

			switch tc.name {
			case "already current":
				checkoutGit(t, repo, "pull", "--no-prune", "--ff-only", remote, "refs/pull/333/head")
			case "diverged":
				checkoutGit(t, repo, "-c", "user.name=PR loop test", "-c", "user.email=pr-loop@example.invalid",
					"-c", "commit.gpgsign=false", "commit", "-qm", "unpublished", "--allow-empty")
			case "dirty tracked":
				write(filepath.Join(repo, "tracked.txt"), "local work\n")
			case "dirty untracked":
				write(filepath.Join(repo, "untracked.txt"), "local work\n")
			case "wrong branch":
				checkoutGit(t, repo, "switch", "main")
			case "head moved before fetch":
				checkoutGit(t, remote, "update-ref", "refs/pull/333/head", base)
			}
			wantHead := checkoutGit(t, repo, "rev-parse", "HEAD")
			wantStatus := checkoutGit(t, repo, "status", "--porcelain=v1")
			wantBranch := checkoutGit(t, repo, "branch", "--show-current")

			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude"
			ex.ExecResult["display-message -p -t %2 "+paneStateFormat] = "0|0||codex"
			ex.CaptureHook = func(string, int) (string, error) { return "> ", nil }
			ex.ExecHook = func(args []string) (string, bool, error) {
				if args[0] != "new-window" {
					return "", false, nil
				}
				switch tc.name {
				case "head moved during startup":
					t.Setenv("TMUXAI_TEST_PR_HEAD", base)
				case "checkout moved during startup":
					checkoutGit(t, repo, "reset", "--hard", base)
				}
				return "%2", true, nil
			}
			shortenPRStartupStable(t)
			opts := testPRLoopOptions()
			opts.Repo, opts.ReadyAgent = "owner/repo", "test-reviewer"
			opts.AgentStartTimeout = time.Second
			var out bytes.Buffer
			agents := managedPRAgents{executor: ex, options: opts, out: &out, checkout: repo, checkedOutPR: 333,
				session: "$1", panes: map[prPhase]string{prDraft: "%1"}, activePane: "%1"}
			delivered := false
			err := agents.send(context.Background(), 333, prReady, "review", func(_ context.Context, pane, _ string) error {
				delivered = true
				if got := checkoutGit(t, repo, "rev-parse", "HEAD"); pane != "%2" || got != head {
					t.Errorf("dispatch to %s with HEAD %s, want %%2 at %s", pane, got, head)
				}
				return nil
			})
			if tc.wantErr == "" {
				if err != nil || !delivered {
					t.Fatalf("Ready handoff: delivered=%v, err=%v\n%s", delivered, err, &out)
				}
				wantHead = head
				data, err := os.ReadFile(filepath.Join(repo, "tracked.txt"))
				if err != nil || string(data) != "published\n" {
					t.Fatalf("tracked file = %q, err=%v", data, err)
				}
			} else if !errors.Is(err, errPRBranchPreparation) || !strings.Contains(err.Error(), tc.wantErr) || delivered {
				t.Fatalf("Ready handoff: delivered=%v, err=%v, want %q", delivered, err, tc.wantErr)
			}
			if tc.name == "head moved during startup" {
				wantHead = head
			}
			if got := checkoutGit(t, repo, "rev-parse", "HEAD"); got != wantHead {
				t.Errorf("HEAD = %s, want %s", got, wantHead)
			}
			if got := checkoutGit(t, repo, "branch", "--show-current"); got != wantBranch {
				t.Errorf("branch = %q, want %q", got, wantBranch)
			}
			if got := checkoutGit(t, repo, "status", "--porcelain=v1"); got != wantStatus {
				t.Errorf("status = %q, want %q", got, wantStatus)
			}
			if got := checkoutGit(t, repo, "rev-parse", "refs/tags/local-only"); got != base {
				t.Errorf("local-only tag points to %s, want %s", got, base)
			}
		})
	}
}

// A person who adds the label while the runner waits for the Draft agent to
// finish pauses the PR before the Ready agent starts.
func TestPRLoopManagedReadyHandoffPausesForPerson(t *testing.T) {
	dir := fakePRGH(t)
	repo := initPRCheckoutRepository(t, filepath.Join(dir, "repo"))
	remote := filepath.Join(dir, "remote")
	checkoutGit(t, dir, "clone", "-q", repo, remote)
	checkoutGit(t, repo, "config", "url."+remote+".insteadOf", "https://github.com/owner/repo")
	checkoutGit(t, repo, "switch", "pr-333")
	checkoutGit(t, remote, "update-ref", "refs/pull/333/head", checkoutGit(t, repo, "rev-parse", "pr-333"))
	t.Setenv("TMUXAI_TEST_PR_HEAD", checkoutGit(t, repo, "rev-parse", "HEAD"))
	labels := filepath.Join(dir, "labels.json")
	if err := os.WriteFile(labels, []byte(`{"labels":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUXAI_TEST_GH_ARGS", "pr view 333 --json labels --repo owner/repo")
	t.Setenv("TMUXAI_TEST_PR_STATE", labels)

	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude"
	ex.CaptureHook = func(string, int) (string, error) {
		// The Draft agent is finishing its turn when the person adds the label.
		if err := os.WriteFile(labels, []byte(`{"labels":[{"name":"needs-human"}]}`), 0o600); err != nil {
			t.Error(err)
		}
		return "> ", nil
	}
	started := false
	ex.ExecHook = func(args []string) (string, bool, error) {
		if args[0] == "new-window" {
			started = true
			return "%2", true, nil
		}
		return "", false, nil
	}
	shortenPRStartupStable(t)
	opts := testPRLoopOptions()
	opts.Repo, opts.ReadyAgent, opts.NeedsHumanLabel = "owner/repo", "test-reviewer", "needs-human"
	opts.AgentStartTimeout = time.Second
	var out bytes.Buffer
	agents := managedPRAgents{executor: ex, options: opts, out: &out, checkout: repo, checkedOutPR: 333,
		session: "$1", panes: map[prPhase]string{prDraft: "%1"}, activePane: "%1"}
	delivered := false
	err := agents.send(context.Background(), 333, prReady, "review", func(context.Context, string, string) error {
		delivered = true
		return nil
	})
	var pause *personPause
	if !errors.As(err, &pause) || started || delivered {
		t.Fatalf("Ready handoff: started=%v, delivered=%v, err=%v\n%s", started, delivered, err, &out)
	}
}

func useManagedPRWorkingDirectory(t *testing.T, dir string) {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previous); err != nil {
			t.Error(err)
		}
	})
}

func TestPRLoopIsolatedCheckoutKeepsUnpublishedCommit(t *testing.T) {
	dir := initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "repo"))
	checkoutGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	checkoutGit(t, dir, "switch", "-q", "pr-333")
	checkoutGit(t, dir, "-c", "user.name=PR loop test", "-c", "user.email=pr-loop@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "-qm", "unpublished", "--allow-empty")
	var out bytes.Buffer
	agents := managedPRAgents{options: prLoopOptions{IsolatedCheckout: true}, checkout: dir, ownedCheckout: true, out: &out}
	agents.cleanupCheckout(context.Background())
	if _, err := os.Stat(dir); err != nil || !strings.Contains(out.String(), "Retained managed checkout") {
		t.Fatalf("unpublished work was not retained: %v, %s", err, out.String())
	}
}

// The prompt names the running executable, which is the test binary here.
// Execute the same Cobra command in a new process with the pane's environment.
func TestManagedDraftSubmission(t *testing.T) {
	if os.Getenv("TMUXAI_TEST_DRAFT_SUBMISSION") == "" {
		return
	}
	command := newDraftCandidateCommand()
	command.SetArgs(os.Args[3:])
	if err := command.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestLivePRLoopLaunchesManagedAgents(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to run live PR loop tests")
	}
	for _, scenario := range []string{"empty", "syntax", "type", "invalid", "pass", "block", "head", "base", "assignment", "pause", "cancel", "timeout"} {
		for _, suffix := range []string{"", "-issue"} {
			mode := "draft-review-json-" + scenario + suffix
			t.Run(mode, func(t *testing.T) { testLivePRLoopManagedAgents(t, mode) })
		}
	}
	for _, mode := range []string{"native", "native-superseded-ci", "generic", "blocked", "repair", "draft-review-base", "draft-review-base-issue", "draft-review-moved", "draft-review-moved-issue", "draft-review-moved-stale", "draft-review-repair", "draft-review-stop", "draft-review-stop-issue", "draft-review-repeat", "draft-review-limit", "draft-review-late", "draft-review-late-issue", "draft-review-interrupted", "draft-review-interrupted-issue", "draft-review-interrupted-received", "draft-review-interrupted-received-issue", "recommend-close", "manual-merge", "late-receipt", "superseded-ci", "superseded-ci-during-delivery", "superseded-ci-head", "superseded-ci-base"} {
		t.Run(mode, func(t *testing.T) { testLivePRLoopManagedAgents(t, mode) })
	}
}

// Synchronize the fake reviewer with the runner's first rejected file.
type verdictTestOutput struct {
	io.Writer
	rejected func()
}

func (w verdictTestOutput) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if bytes.Contains(p, []byte("allowing verdict retry")) {
		w.rejected()
	}
	return n, err
}

func testLivePRLoopManagedAgents(t *testing.T, mode string) {
	t.Helper()
	scenario := strings.TrimSuffix(strings.TrimPrefix(mode, "draft-review-json-"), "-issue")
	jsonReview := strings.HasPrefix(mode, "draft-review-json-")
	ex := useIsolatedPRTestTmux(t)
	if jsonReview {
		setupLoopRunTest(t)
		root, err := os.MkdirTemp("", "review-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(root) })
		t.Setenv("TMPDIR", root)
	} else {
		t.Setenv("TMPDIR", t.TempDir())
	}
	dir := fakePRGH(t)
	repo := initPRCheckoutRepository(t, filepath.Join(dir, "repo"))
	if jsonReview && (scenario == "pass" || scenario == "block") {
		addProjectGuidance(t, repo, scenario == "block")
		checkoutGit(t, repo, "branch", "-f", "pr-333", "HEAD")
	}
	checkoutGit(t, repo, "branch", "pr-334")
	checkoutGit(t, repo, "update-ref", "refs/pull/333/head", "pr-333")
	checkoutGit(t, repo, "update-ref", "refs/pull/334/head", "pr-334")
	t.Setenv("TMUXAI_TEST_PR_SOURCE", repo)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "git-config"))
	checkoutGit(t, repo, "config", "--global", "url."+repo+".insteadOf", "https://github.com/owner/repo")
	useManagedPRWorkingDirectory(t, repo)
	t.Setenv("TMUXAI_TEST_PR_HEAD", checkoutGit(t, repo, "rev-parse", "HEAD"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(repo, ".git", "index"))
	state := filepath.Join(dir, "state")
	logPath := filepath.Join(dir, "commands")
	cache := filepath.Join(dir, "cache")
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "xdg-state"))
	t.Setenv("TMUXAI_TEST_PR_STATE", state)
	t.Setenv("TMUXAI_TEST_PR_STATE_NEXT", state+"-next")
	t.Setenv("TMUXAI_TEST_PR_LOOP_MODE", mode)
	lateReceipt := mode == "late-receipt" || strings.HasPrefix(mode, "superseded-ci")
	draftReviewRetry := strings.HasPrefix(mode, "draft-review-")
	firstState := `{"number":333,"state":"OPEN","isDraft":false}`
	if mode == "recommend-close" {
		firstState = `{"number":333,"state":"OPEN","isDraft":true}`
	}
	if draftReviewRetry {
		firstState = `{"number":333,"state":"OPEN","isDraft":true,"enteredDraft":true}`
	}
	if lateReceipt {
		firstState = `{"number":333,"state":"OPEN","isDraft":true,"enteredDraft":true}`
	}
	for path, json := range map[string]string{
		state:           firstState,
		state + "-next": `{"number":334,"state":"OPEN","isDraft":false}`,
	} {
		if err := os.WriteFile(path, []byte(json), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ghPath := filepath.Join(dir, "gh")
	gh, err := os.ReadFile(ghPath)
	if err != nil {
		t.Fatal(err)
	}
	const checksAndMergeTrain = `case "$*" in
  'pr view 333 --json labels --repo '*)
    if [ -f "$TMUXAI_TEST_PR_STATE.pause" ]; then echo '{"labels":[{"name":"needs-human"}]}'; else echo '{"labels":[]}'; fi
    exit 0 ;;
  *issues/12/dependencies/blocked_by*) echo "[]"; exit 0 ;;
esac
if [ "$1 $2" = "api graphql" ] && [ "${TMUXAI_TEST_PR_LOOP_MODE##*-}" = issue ]; then
  exec python3 - <<'PY'
import json, os, pathlib
repo = dict(id="repo-id")
state = json.loads(pathlib.Path(os.environ["TMUXAI_TEST_PR_STATE"]).read_text())
pr = dict(state, url="https://github.com/owner/repo/pull/333", baseRefName="main", headRefName="pr-333",
          baseRepository=repo, headRepository=repo,
          closingIssuesReferences=dict(totalCount=1, nodes=[dict(number=12, repository=repo)]))
issue = dict(number=12, url="https://github.com/owner/repo/issues/12", state="OPEN")
if state["state"] == "MERGED":
    issue.update(state="CLOSED", timelineItems=dict(nodes=[dict(closer=pr)]))
else:
    issue.update(closedByPullRequestsReferences=dict(totalCount=1, nodes=[pr]))
print(json.dumps(dict(data=dict(node=dict(issue=issue)))))
PY
fi
if [ "$TMUXAI_TEST_PR_LOOP_MODE" = recommend-close ] || [ "$TMUXAI_TEST_PR_LOOP_MODE" = manual-merge ]; then
  if [ "$*" = 'pr view 334 --repo owner/repo --json number,state,isDraft,labels' ]; then
    exec cat "$TMUXAI_TEST_PR_STATE_NEXT"
  fi
  case "$6" in
    *'query($url: URI!, $label:'*)
      case "$8" in
        */333) number=333; draft=false
               if [ "$TMUXAI_TEST_PR_LOOP_MODE" = recommend-close ]; then draft=true; fi ;;
        */334) number=334; draft=false ;;
        *) exit 2 ;;
      esac
      label=ready-to-merge
      if [ "$TMUXAI_TEST_PR_LOOP_MODE" = recommend-close ]; then label=recommended-close; fi
      [ "${10} ${12}" = "label=$label applyLabel=true" ] || exit 2
      printf '{"data":{"resource":{"id":"pr-%s","number":%s,"state":"OPEN","isDraft":%s,"isInMergeQueue":false,"headRefOid":"%s","baseRef":{"target":{"oid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}},"draftTransitions":{"nodes":[]},"repository":{"label":{"id":"existing-label"}}}}}' "$number" "$number" "$draft" "$TMUXAI_TEST_PR_HEAD"
      exit 0 ;;
    *addLabelsToLabelable*)
      case "$6" in
        *'labelable { ... on PullRequest { id } }'*) ;;
        *) echo 'Labelable has no id field' >&2; exit 2 ;;
      esac
      [ "${10}" = 'label=existing-label' ] || exit 2
      printf '%s\n' "$8" >> "$TMUXAI_TEST_PR_STATE.labels"
      if [ "$8" = pr=pr-334 ] && [ "$TMUXAI_TEST_PR_LOOP_MODE" = recommend-close ]; then
        echo 'label permission denied' >&2
        exit 1
      fi
      printf '%s' '{"data":{"addLabelsToLabelable":{"labelable":{"id":"pr-333"}}}}'
      exit 0 ;;
  esac
fi
case "$*" in
  'pr view 333 --json number,state,isDraft,labels,headRefOid,url --repo owner/repo'|'pr view 334 --json number,state,isDraft,labels,headRefOid,url --repo owner/repo')
    exec python3 - "$3" <<'PY'
import json, os, pathlib, sys
number = int(sys.argv[1])
path = pathlib.Path(os.environ["TMUXAI_TEST_PR_STATE"] + ("" if number == 333 else "-next"))
view = json.loads(path.read_text())
view.update(headRefOid=os.environ["TMUXAI_TEST_PR_HEAD"], url=f"https://github.com/owner/repo/pull/{number}")
# The agent pushes a repair commit during the Draft task.
pushed = pathlib.Path(str(path) + ".pushed-head")
if pushed.exists():
    view["headRefOid"] = pushed.read_text().strip()
print(json.dumps(view))
if number == 334 and view.get("labels"):
    path.write_text(json.dumps({"number": number, "state": "MERGED"}))
PY
    ;;
  'pr ready https://github.com/owner/repo/pull/333')
    exec python3 - <<'PY'
import json, os, pathlib
path = pathlib.Path(os.environ["TMUXAI_TEST_PR_STATE"])
state = json.loads(path.read_text())
if os.environ["TMUXAI_TEST_PR_LOOP_MODE"].startswith("draft-review-base"):
    assert state["isDraft"] and path.with_suffix(".draft-reviews").read_text() == "2"
state["isDraft"] = False
path.write_text(json.dumps(state))
PY
    ;;
esac
if [ "$1 $2" = 'pr checks' ]; then
  printf '%s' '[]'
  exit 0
fi
case "$6" in
  *refUpdateRule*)
    printf '%s' '{"data":{"resource":{"mergeStateStatus":"CLEAN","baseRef":{"rules":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}'
    exit 0 ;;
esac
if [ "$1 $2 $3 $4 $5" = 'api --hostname github.com graphql --paginate' ]; then
  counter="$TMUXAI_TEST_PR_STATE.ci-count"
  count=$(cat "$counter" 2>/dev/null || printf 0)
  count=$((count + 1))
  printf '%s' "$count" > "$counter"
  head=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  base=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
  conclusion=
  case "$count" in
    2) conclusion=FAILURE ;;
    3|4) head=dddddddddddddddddddddddddddddddddddddddd ;;
    5) head=dddddddddddddddddddddddddddddddddddddddd; conclusion=SKIPPED ;;
  esac
  case "$TMUXAI_TEST_PR_LOOP_MODE" in
    superseded-ci-head|superseded-ci-base)
      # The first query still reports the pinned revision while GitHub's own
      # revision moves. One expiry answers that request; the replacement task
      # then polls fresh CI and reviews the moved revision.
      head="$TMUXAI_TEST_PR_HEAD"
      conclusion=
      case "$count" in
        3|4) conclusion=FAILURE ;;
        6) conclusion=SKIPPED ;;
      esac
      if [ -f "$TMUXAI_TEST_PR_STATE.ci-followup" ]; then
        if [ "$TMUXAI_TEST_PR_LOOP_MODE" = superseded-ci-head ]; then
          head=eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee
        else
          base=eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee
        fi
      fi ;;
    native*) ;;
    *)
      head="$TMUXAI_TEST_PR_HEAD"
      if [ -f "$TMUXAI_TEST_PR_STATE.pushed-head" ]; then
        head=$(cat "$TMUXAI_TEST_PR_STATE.pushed-head")
      elif [ "$count" = 3 ]; then
        conclusion=FAILURE
      fi ;;
  esac
  status=COMPLETED
  if [ -z "$conclusion" ]; then status=IN_PROGRESS; fi
  draft_events='[]'
  if [ "$TMUXAI_TEST_CI_DRAFT_CHANGED" = true ]; then
    draft_events='[{"id":"new-draft-assignment"}]'
    conclusion=FAILURE
    status=COMPLETED
  elif grep -Eq '"enteredDraft"[[:space:]]*:[[:space:]]*true' "$TMUXAI_TEST_PR_STATE"; then
    draft_events='[{"id":"draft-assignment"}]'
  fi
  if [ "$TMUXAI_TEST_CI_CHANGES_DURING_DELIVERY" = true ] && [ ! -f "$TMUXAI_TEST_PR_STATE.ci-followup" ]; then
    : > "$TMUXAI_TEST_PR_STATE.ci-followup"
    conclusion=FAILURE
    status=COMPLETED
  fi
  if [ "$status" = COMPLETED ]; then
    printf '%s' "$head" > "$TMUXAI_TEST_PR_STATE.ci-result-head"
  fi
  printf '{"data":{"repository":{"pullRequest":{"number":333,"state":"OPEN","isDraft":true,"headRefOid":"%s","baseRef":{"target":{"oid":"%s"}},"draftTransitions":{"nodes":%s},"commits":{"nodes":[{"commit":{"oid":"%s","statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[{"__typename":"CheckRun","checkSuite":{"workflowRun":{"workflow":{"name":"CI"}}},"name":"ci-success","status":"%s","conclusion":"%s"}]}}}}]}}}}}' "$head" "$base" "$draft_events" "$head" "$status" "$conclusion"
  exit 0
fi
if [ "$1 $2 $3 $4 $5 $7 $8" = 'api --hostname github.com graphql -f -f url=https://github.com/owner/repo/pull/333' ]; then
  exec python3 - <<'PY'
import json, os, pathlib
path = pathlib.Path(os.environ["TMUXAI_TEST_PR_STATE"])
# Release a late receipt once a resumed runner reads the PR revision.
if path.with_suffix(".arm-release").exists():
    path.with_suffix(".arm-release").replace(path.with_suffix(".release-receipt"))
view = json.loads(path.read_text())
view.update(isInMergeQueue=False, headRefOid=os.environ["TMUXAI_TEST_PR_HEAD"],
            baseRef={"target": {"oid": "b" * 40}}, labels={"nodes": view.get("labels", [])},
            draftTransitions={"nodes": [{"id": "draft-assignment"}] if view.get("enteredDraft") else []},
            timelineItems={"nodes": [], "pageInfo": {"hasPreviousPage": False}})
if path.with_suffix(".head").exists():
    view["headRefOid"] = "e" * 40
if path.with_suffix(".base").exists():
    view["baseRef"]["target"]["oid"] = "e" * 40
if path.with_suffix(".assignment").exists():
    view["draftTransitions"]["nodes"] = [{"id":"new-draft-assignment"}]
# A repair push during the Draft task moves the PR HEAD.
pushed = path.with_suffix(".pushed-head")
if pushed.exists():
    view["headRefOid"] = pushed.read_text().strip()
# A different PR merges while the first reviewer is preparing its verdict.
if os.environ["TMUXAI_TEST_PR_LOOP_MODE"].startswith("draft-review-base") and path.with_suffix(".draft-reviews").exists():
    view["baseRef"]["target"]["oid"] = "e" * 40
# Publish a replacement after the rejection is durable, before repair delivery.
if os.environ["TMUXAI_TEST_PR_LOOP_MODE"].startswith("draft-review-moved"):
    root = pathlib.Path(os.environ["XDG_STATE_HOME"])
    moved = bool(list(root.rglob("review-rounds.json")))
    if os.environ["TMUXAI_TEST_PR_LOOP_MODE"] == "draft-review-moved-issue":
        if not moved:
            view["headRefOid"] = "a" * 40
    elif moved:
        view["baseRef"]["target"]["oid"] = "e" * 40
ci_head = path.with_suffix(".ci-result-head")
if ci_head.exists():
    view["headRefOid"] = ci_head.read_text()
# The CI query still reports the old assignment or revision. The last
# GitHub verification before writing the result sees the replacement.
if path.with_suffix(".ci-followup").exists():
    case = os.environ["TMUXAI_TEST_PR_LOOP_MODE"]
    if case == "superseded-ci-head":
        view["headRefOid"] = "e" * 40
    elif case == "superseded-ci-base":
        view["baseRef"]["target"]["oid"] = "e" * 40
    else:
        view["draftTransitions"]["nodes"] = [{"id": "new-draft-assignment"}]
print(json.dumps({"data": {"resource": view}}))
# GitHub reports the Ready agent's Draft conversion on a later poll.
repair = path.with_suffix(".repair")
if repair.exists():
    repair.replace(path)
PY
fi
if [ "$*" = 'pr view https://github.com/owner/repo/pull/333 --json headRefOid' ] &&
   [ "$(cat "$TMUXAI_TEST_PR_STATE.ci-count" 2>/dev/null)" = 3 ]; then
  printf '{"headRefOid":"dddddddddddddddddddddddddddddddddddddddd"}'
  exit 0
fi
if [ "$*" = 'pr view 334 --repo owner/repo --json number,state,isDraft,labels' ]; then
  case "$(cat "$TMUXAI_TEST_PR_STATE_NEXT")" in
    *merge-queue*)
      cat "$TMUXAI_TEST_PR_STATE_NEXT"
      printf '%s' '{"number":334,"state":"MERGED"}' > "$TMUXAI_TEST_PR_STATE_NEXT.train"
      mv "$TMUXAI_TEST_PR_STATE_NEXT.train" "$TMUXAI_TEST_PR_STATE_NEXT"
      exit 0 ;;
  esac
fi
`
	script := strings.Replace(string(gh), "case \"$*\" in", checksAndMergeTrain+"case \"$*\" in", 1)
	if strings.HasSuffix(mode, "-issue") {
		script = strings.ReplaceAll(script, "--repo owner/repo", "--repo github.com/owner/repo")
		t.Setenv("TMUXAI_TEST_GH_ARGS", strings.ReplaceAll(os.Getenv("TMUXAI_TEST_GH_ARGS"), "--repo owner/repo", "--repo github.com/owner/repo"))
	}
	if err := os.WriteFile(ghPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(dir, "fake agent.py")
	const agent = `import json, os, pathlib, re, shlex, subprocess, sys, time
flag, role, first, log, repo, mode = sys.argv[1:7]
import inspect
` + validationExample + `
oneshot = role == "review"
if oneshot:
    role = "ready"
    lock = pathlib.Path(first + ".running")
    lock.mkdir()
    import atexit
    atexit.register(lock.rmdir)
native = mode.startswith("native")
assert flag == "--dangerously-skip-permissions"
if role == "draft":
    assert os.environ["TMUXAI_TEST_AGENT_MODE"] == "draft mode"
assert not os.path.samefile(os.getcwd(), repo)
assert "GIT_INDEX_FILE" not in os.environ
local = subprocess.check_output(["git", "branch", "--show-current"], text=True).strip()
published_head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
branch = subprocess.check_output(["git", "config", f"branch.{local}.merge"], text=True).strip().removeprefix("refs/heads/")
number = int(branch.removeprefix("pr-"))
path = first if number == 333 else first + "-next"
def log_line(message):
    with open(log, "a") as out:
        out.write(f"{role}:{message}\n")
started = False
count = 0
while True:
    if oneshot and started:
        break
    prompt = sys.argv[-1] if oneshot else input("❯\u00a0Try \"fix typecheck errors\" " if role == "draft" else "> ")
    if not native:
        assert oneshot or len(prompt) < 500
        pointer = prompt
        task = pathlib.Path(json.loads(prompt.split("task at ", 1)[1].split(" and follow", 1)[0]))
        # A recorded Draft task appears only after the runner confirms Enter
        # reached this agent.
        while not task.exists():
            time.sleep(0.01)
        prompt = task.read_text()
        receipt = pathlib.Path(json.loads(prompt.split("create the empty directory ", 1)[1].split(" to confirm receipt", 1)[0]))
        # The task opens with the receipt step; the checks below read the body.
        assert prompt.startswith("Receipt first:"), prompt[:80]
        prompt = prompt.split("\n\n", 1)[1]
        if (mode == "late-receipt" or mode.startswith("superseded-ci")) and role == "draft" and count == 0:
            # Model an agent that reaches the queued task after the runner stopped.
            while not pathlib.Path(first + ".release-receipt").exists():
                time.sleep(0.02)
            time.sleep(0.5)
        if mode.startswith(("draft-review-late", "draft-review-interrupted")) and role == "draft" and count == 1:
            # The agent skips the receipt step and starts on the repair.
            print("working (esc to interrupt)", flush=True)
            pathlib.Path(first + ".late-started").touch(exist_ok=False)
            while not pathlib.Path(first + ".late-release").exists():
                time.sleep(0.02)
            print("\033[2J\033[H", end="", flush=True)
        receipt.mkdir()
        assert "Skill or workflow for your assigned stage" in prompt and "stop where this task says to stop" in prompt
        if mode.startswith("draft-review-base") and (prompt.startswith("Independently review Draft PR ") or role == "draft"):
            assert "skills.json" in prompt
            report = task.with_name("skills.json")
            if role == "ready":
                report.write_text('["review-test"]')
            elif count == 0:
                report.write_text('["draft-test","draft-test"]')
                assert "before draft-candidate submit" in prompt
                assert "validation.json" in prompt and "Never include credentials, raw commands or output" in prompt
                pathlib.Path(first + ".draft-task").write_text(str(task.parent))
                assert inspect.getsource(record) in prompt
                check = ["git", "rev-parse", "--verify", "--quiet", "refs/heads/SECRET"]
                result = subprocess.run(check)
                record(task, published_head, "b"*40, True, " ".join(check), "all", "linux", 21, result.returncode)
            else:
                report.mkdir() # unreadable report must not affect the second dispatch
        if mode.startswith(("draft-review-json-pass", "draft-review-json-block")):
            assert pathlib.Path("AGENTS.md").exists()
            assert pathlib.Path("stages.md").exists() == mode.startswith("draft-review-json-block")
        if prompt.startswith("Independently review Draft PR "):
            assert "Do not modify files in the checkout or change GitHub state" in prompt
            assert "Do not query branch protection settings" in prompt and "repository rules" not in prompt
            assert "do not reject only because your environment cannot run" in prompt and '"checks"' not in prompt
            head, base = re.search(r"at HEAD ([a-f0-9]+) against live base ([a-f0-9]+)", prompt).groups()
            verdict = pathlib.Path(json.loads(prompt.split("Atomically write ", 1)[1].split(" as ", 1)[0]))
            temp = verdict.with_suffix(".tmp")
            approved, reason = True, "verified by fake reviewer"
            if mode.startswith("draft-review-"):
                attempts = pathlib.Path(first + ".draft-reviews")
                previous = int(attempts.read_text()) if attempts.exists() else 0
                attempts.write_text(str(previous + 1))
                if mode.startswith("draft-review-json-"):
                    started = True
                    case = mode.removesuffix("-issue").removeprefix("draft-review-json-")
                    approved = case != "block" or previous > 0
                    if previous == 0 and case not in ("pass", "block") or case == "invalid" and previous == 1:
                        temp.write_text({"syntax": '{"reason":"secret', "type": '{"approved":"secret"}'}.get(case, ""))
                        temp.replace(verdict)
                        if case in ("syntax", "type"):
                            while not pathlib.Path(first + ".rejected").exists():
                                time.sleep(0.02)
                        else:
                            log_line("draft-review")
                            if case in ("head", "base", "assignment", "pause"):
                                pathlib.Path(first + "." + case).touch()
                            if case == "timeout":
                                time.sleep(15)
                            continue
                elif mode.startswith("draft-review-base"):
                    assert base == ("b" if previous == 0 else "e") * 40
                else:
                    if previous > 0:
                        assert "a missing regression test" in prompt
                    approved = previous > 0 and mode != "draft-review-repeat"
                if not approved:
                    reason = "a missing regression test"
                log_line("draft-review")
            temp.write_text(json.dumps({"pr": number, "head_sha": head, "base_sha": base,
                                        "approved": approved, "reason": reason, "checks": []}))
            temp.replace(verdict)
            continue
    if not started:
        log_line(f"start:{branch}")
        started = True
    if not native:
        if mode == "manual-merge":
            assert role == "ready"
            assert prompt.startswith(f"Review Ready PR #{number}")
            assert "Do not merge, enqueue, enable auto-merge" in prompt
            assert "--match-head-commit" not in prompt
            report = task.with_name("ready-to-merge.json")
            assert json.dumps(str(report)) in prompt
            tmp = report.with_suffix(".tmp")
            tmp.write_text(json.dumps({
                "pr": number,
                "head_sha": published_head,
                "base_sha": "b" * 40,
            }))
            os.replace(tmp, report)
            continue
        if mode == "recommend-close":
            assert prompt.startswith(f"Handle Draft PR #{number}" if role == "draft" else f"Review Ready PR #{number}")
            assert "You can recommend closing this PR" in prompt
            instructions = prompt.split("You can recommend closing this PR", 1)[1]
            report = pathlib.Path(json.loads(instructions.split("Atomically write ", 1)[1].split(" as ", 1)[0]))
            assert report.name == "recommend-close.json"
            tmp = report.with_suffix(".tmp")
            tmp.write_text(json.dumps({
                "pr": number,
                "head_sha": published_head,
                "base_sha": "b" * 40,
                "reason": "superseded",
                "replacement_pr_url": "https://github.com/owner/repo/pull/332",
            }))
            os.replace(tmp, report)
            continue
    count += 1
    url = f"https://github.com/owner/repo/pull/{number}"
    if role == "draft":
        if not native:
            assert prompt.startswith(f"Handle Draft PR #{number} at {url} ")
            assert "Only the runner may mark it Ready" in prompt
            assert "submit the Ready candidate" in prompt
        else:
            assert prompt.startswith(f"/repair {number} ")
        if mode == "repair":
            assert count == 1
            assert "for repair at HEAD " + published_head + " with this finding: invalid probabilities stop the collector." in prompt
        if mode.startswith("draft-review-") and count == 2:
            if mode.startswith("draft-review-base"):
                assert "Revalidate the current revision" in prompt
            else:
                assert "a missing regression test" in prompt
        log_line(f"/repair {number} turn {count}")
        if not native:
            def candidate(action):
                line = next(s for s in prompt.splitlines() if s.startswith("env ") and " draft-candidate " + action + " " in s)
                argv = shlex.split(line)
                i = argv.index("draft-candidate")
                argv[i:i+1] = ["-test.run=^TestManagedDraftSubmission$", "--"]
                subprocess.run(argv, check=True, env=dict(os.environ, TMUXAI_TEST_DRAFT_SUBMISSION="1"))
            candidate("begin")
        if mode != "repair" and not mode.startswith("draft-review-"):
            handoff = pathlib.Path(json.loads(prompt.split("atomically write ", 1)[1].split(" as ", 1)[0]))
            if mode == "generic":
                # One handoff per task: the failed run is repaired by pushing a
                # new HEAD, which the runner must revalidate in a fresh task.
                heads = ("a",) if count == 1 else ("d",)
            else:
                heads = ("a", "c", "d")
            repaired = expired = False
            for round_number, head in enumerate(heads, 1):
                request = f"{count if mode == 'generic' else round_number:032x}"
                tmp_handoff = handoff.with_suffix(".tmp")
                tmp_handoff.write_text(json.dumps({
                    "request": request,
                    **({"head_sha": head * 40, "base_sha": "b" * 40} if native else {}),
                    "checks": ["CI / ci-success"],
                }))
                os.replace(tmp_handoff, handoff)
                result = handoff.with_name(f"result-{request}.txt")
                deadline = time.monotonic() + 25
                while handoff.parent.exists() and not result.exists():
                    assert time.monotonic() < deadline
                    time.sleep(0.02)
                assert result.exists()
                message = result.read_text()
                if not native and "CI handoff expired" in message:
                    # The runner answered the waiting request instead of
                    # replacing the task under it: return to the prompt and
                    # let the replacement task revalidate the moved revision.
                    assert round_number == 1
                    log_line("expired")
                    expired = True
                    break
                if mode == "generic":
                    if count == 1:
                        assert '"CI / ci-success" (FAILURE)' in message
                        assert "Investigate and repair" in message
                        pathlib.Path(first + ".ci-result-head").unlink(missing_ok=True)
                        pathlib.Path(first + ".pushed-head").write_text("d" * 40 + "\n")
                        repaired = True
                    else:
                        assert "CI checks passed at HEAD " + "d" * 40 in message
                        assert "all repository Ready requirements" in message
                else:
                    if round_number == 1:
                        assert '"CI / ci-success" (FAILURE)' in message
                    if round_number == 2:
                        assert ("CI handoff expired" if native else "CI did not pass") in message
                    moved_head = "e" * 40 if mode == "superseded-ci-head" and count > 1 else published_head
                    if round_number == 3:
                        assert "CI checks passed at HEAD " + ("d" * 40 if native else moved_head) in message
                        assert "all repository Ready requirements" in message
                pathlib.Path(first + ".ci-result-head").unlink(missing_ok=True)
                if mode != "generic":
                    log_line(f"/repair {number} turn {round_number + 1}")
                if repaired:
                    break
            if repaired or expired:
                continue
        if not native:
            report = task.with_name("ready.json")
            if mode == "draft-review-repair":
                assert "draft-candidate begin and submit for this prompt.txt only" in pointer
                assert "read back " + json.dumps(str(task.with_name("verified.json"))) in prompt
                assert receipt.parent == report.parent
            if mode == "draft-review-moved-stale" and count == 2:
                # The agent cannot change its new verification revision by editing the copy.
                task.with_name("draft-version.json").write_text("{}")
            candidate("submit")
            continue
    else:
        if not native:
            assert prompt.startswith(f"Review Ready PR #{number} at {url} ")
            assert "When the PR qualifies, merge it" in prompt and "--match-head-commit" in prompt
            if mode == "blocked":
                blocker = pathlib.Path(json.loads(prompt.split("atomically write ", 1)[1].split(" as ", 1)[0]))
                tmp = blocker.with_suffix(".tmp")
                tmp.write_text(json.dumps({
                    "pr": number,
                    "head_sha": published_head,
                    "reason": "PR has a merge conflict",
                }))
                os.replace(tmp, blocker)
                continue
            if mode == "repair" and number == 333 and count == 1:
                report = pathlib.Path(json.loads(prompt.split("first atomically write ", 1)[1].split(" as ", 1)[0]))
                assert report.name == "repair.json"
                tmp = report.with_suffix(".tmp")
                tmp.write_text(json.dumps({
                    "pr": number,
                    "head_sha": published_head,
                    "reason": "invalid probabilities stop the collector",
                }))
                os.replace(tmp, report)
                # Publish the Draft conversion that GitHub reports later.
                with open(path + ".repair.tmp", "w") as out:
                    json.dump({"number": number, "state": "OPEN", "isDraft": True, "enteredDraft": True, "labels": []}, out)
                os.replace(path + ".repair.tmp", path + ".repair")
                log_line(f"repair {number}")
                continue
        else:
            assert prompt == f"$review {number}"
        log_line(f"$review {number}")
    queued = role == "ready" and number == 334
    merged = role == "ready" and not queued and (count == 2 or mode == "late-receipt" or mode.startswith("draft-review-"))
    with open(path + ".tmp", "w") as out:
        json.dump({"number": number, "state": "MERGED" if merged else "OPEN",
                   "isDraft": role == "ready" and not (queued or merged), "enteredDraft": number == 333,
                   "labels": [{"name": "merge-queue"}] if queued else []}, out)
    os.replace(path + ".tmp", path)
    if queued:
        sys.exit(0)
`
	if err := os.WriteFile(agentPath, []byte(agent), 0o600); err != nil {
		t.Fatal(err)
	}
	agentCommand := "python3 " + shellQuote(agentPath) + " --dangerously-skip-permissions "
	promptArgs := []string{"--draft-command", "/repair {pr}", "--ready-command", "$review {pr}"}
	if !strings.HasPrefix(mode, "native") {
		promptArgs = []string{"--generic-prompts"}
	}
	if mode == "recommend-close" {
		promptArgs = append(promptArgs, "--recommend-close-label", "recommended-close")
	}
	if mode == "manual-merge" {
		promptArgs = []string{"--ready-to-merge-label", "ready-to-merge"}
	}
	if mode == "superseded-ci-head" || mode == "superseded-ci-base" {
		// Stop the run where the finding ends: the initial Draft task and its
		// revalidation are both dispatched, so the review exceeds the limit.
		promptArgs = append(promptArgs, "--max-actions", "2")
	}
	agentArgs := " " + shellQuote(state) + " " + shellQuote(logPath) + " " + shellQuote(repo) + " " + mode
	draftAgent := "TMUXAI_TEST_AGENT_MODE='draft mode' " + agentCommand + "draft" + agentArgs
	readyAgent := agentCommand + "ready" + agentArgs
	if jsonReview {
		reviewer := filepath.Join(dir, "opencode")
		if err := os.WriteFile(reviewer, []byte("#!/bin/sh\nexec "+agentCommand+"review"+agentArgs+" \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		promptArgs = append(promptArgs, "--reviewer-agent", reviewer+" run {prompt}")
	}
	sessionName := func(number int) string {
		t.Helper()
		target, err := prSessionIdentity(fmt.Sprintf("https://github.com/owner/repo/pull/%d", number), number)
		if err != nil {
			t.Fatal(err)
		}
		return target.name
	}
	for _, number := range []int{333, 334} {
		name := sessionName(number)
		t.Cleanup(func() { _, _ = ex.Exec("kill-session", "-t", "="+name) })
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	// The python stand-ins have no session adapter: their panes close without
	// archiving, so a successful batch still removes its clone.
	args := append([]string{"333", "334", "--repo", "owner/repo", "--draft-agent", draftAgent,
		"--ready-agent", readyAgent, "--isolated-checkout", "--wait-draft-ci", "--stable-polls", "1", "--poll-interval", "40ms", "--submit-delay", "30ms"},
		promptArgs...)
	var out interruptOutput
	run := func(args []string) error {
		command := newPRLoopCommand()
		if strings.HasSuffix(mode, "-issue") {
			command = newIssueLoopCommand()
			args[0] = "12"
		}
		command.SetContext(ctx)
		command.SetArgs(args)
		command.SetOut(&out)
		if jsonReview {
			command.SetOut(verdictTestOutput{&out, func() {
				if scenario == "cancel" {
					cancel()
				}
				if err := os.WriteFile(state+".rejected", nil, 0600); err != nil {
					t.Error(err)
				}
			}})
		}
		return command.Execute()
	}
	if draftReviewRetry {
		args = append(args[:1], args[2:]...)
		if mode == "draft-review-limit" {
			args = append(args, "--max-actions", "1")
		} else if strings.HasPrefix(mode, "draft-review-moved") {
			// All three cases need a fresh verification task for the moved version.
			args = append(args, "--max-actions", "3")
		}
		if strings.HasPrefix(mode, "draft-review-stop") {
			out.trigger = "confirm receipt of the generic PR task."
			if err := run(args); err != nil {
				t.Fatalf("stop: %v\n%s", err, out.String())
			}
			rerun := "Rerun: tmux-ai pr-loop 333 "
			if strings.HasSuffix(mode, "-issue") {
				rerun = "Rerun: tmux-ai issue-loop 12 "
			}
			if !strings.Contains(out.String(), rerun) || !strings.Contains(out.String(), " --observe") || strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("unexpected handoff:\n%s", out.String())
			}
			args = append(args, "--observe")
		}
		revisionChange := scenario == "head" || scenario == "base" || scenario == "assignment"
		if revisionChange {
			args = append(args, "--max-actions", "1")
		}
		if scenario == "timeout" {
			args = append(args, "--phase-timeout", "5s")
		}
		err := runWithLateReceipt(t, mode, state, args, &ctx, run)
		// Issue #106: independent reviews open in the PR's session.
		if strings.Contains(out.String(), "Review #333 tmux session") || !strings.Contains(out.String(), "PR #333 tmux session") {
			t.Fatalf("independent review opened its own tmux session:\n%s", &out)
		}
		want := []string{"draft:start:pr-333", "draft:/repair 333 turn 1", "ready:draft-review"}
		if jsonReview {
			gate, gateErr := newDraftReadyGate("https://github.com/owner/repo/pull/333", 333)
			if gateErr != nil {
				t.Fatal(gateErr)
			}
			rounds, readErr := gate.reviewRounds()
			if readErr != nil || len(rounds) == 0 || strings.Contains(out.String(), "secret") {
				t.Fatalf("rounds %+v: %v, run %v\n%s", rounds, readErr, err, &out)
			}
			if scenario != "pass" && scenario != "block" {
				summary := map[string]string{"syntax": "JSON syntax error at byte", "type": "wrong JSON type for approved"}[scenario]
				if summary == "" {
					summary = "empty verdict"
				}
				if len(rounds[0].VerdictErrors) == 0 || !strings.HasPrefix(rounds[0].VerdictErrors[0], summary) || !strings.Contains(out.String(), summary) || strings.Contains(fmt.Sprint(rounds[0].VerdictErrors), "secret") {
					t.Fatalf("diagnostic %+v: %v\n%s", rounds, err, &out)
				}
			}
			if revisionChange || scenario == "pause" || scenario == "cancel" || scenario == "timeout" {
				expected := reviewAborted
				if revisionChange {
					expected = reviewRevisionChanged
				}
				log, logErr := os.ReadFile(logPath)
				if logErr != nil || strings.TrimSpace(string(log)) != strings.Join(want, "\n") || len(rounds) != 1 || rounds[0].Outcome != expected || blockingCount(rounds) != 0 ||
					scenario == "cancel" && !errors.Is(err, context.Canceled) ||
					scenario == "timeout" && !errors.Is(err, context.DeadlineExceeded) ||
					scenario == "pause" && !strings.Contains(out.String(), "needs-human") {
					t.Fatalf("stopped review %+v: %v, log %s\n%s", rounds, err, log, &out)
				}
				return
			}
			if scenario != "pass" && scenario != "block" && rounds[0].VerdictRetries != 1 {
				t.Fatalf("retry count: %+v", rounds)
			}
			if scenario == "empty" || scenario == "invalid" {
				want = append(want, "ready:draft-review")
			}
			if scenario == "invalid" {
				if err == nil || len(rounds) != 1 || len(rounds[0].VerdictErrors) != 2 || rounds[0].Outcome != reviewAborted || blockingCount(rounds) != 0 || !strings.Contains(rounds[0].Next, "--observe") {
					t.Fatalf("abort %+v %v\n%s", rounds, err, &out)
				}
				err = run(append(args, "--observe"))
				want = append(want, "ready:draft-review")
				rounds, readErr = gate.reviewRounds()
			}
			if scenario == "block" {
				if rounds[0].Outcome != reviewNeedsFix {
					t.Fatalf("expected rejection: %+v", rounds)
				}
				want = append(want, "draft:/repair 333 turn 2", "ready:draft-review")
			}
			wantRounds := 1
			if scenario == "block" || scenario == "invalid" {
				wantRounds = 2
			}
			if err != nil || readErr != nil || len(rounds) != wantRounds || rounds[len(rounds)-1].Outcome != reviewPassed || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("review %+v %v %v\n%s", rounds, err, readErr, &out)
			}
			want = append(want, "ready:start:pr-333", "ready:$review 333")
		} else if mode != "draft-review-limit" {
			want = append(want, "draft:/repair 333 turn 2", "ready:draft-review")
		}
		switch mode {
		case "draft-review-base", "draft-review-base-issue":
			if err != nil || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("Draft did not recover after base moved during review: %v\n%s", err, &out)
			}
			gate, err := newDraftReadyGate("https://github.com/owner/repo/pull/333", 333)
			if err != nil {
				t.Fatal(err)
			}
			rounds, err := gate.reviewRounds()
			if err != nil || len(rounds) != 2 || blockingCount(rounds) != 0 ||
				rounds[0].Outcome != reviewRevisionChanged || rounds[0].Base != strings.Repeat("b", 40) ||
				rounds[1].Outcome != reviewPassed || rounds[1].Base != strings.Repeat("e", 40) ||
				rounds[0].Head != rounds[1].Head || rounds[0].Submission == rounds[1].Submission {
				t.Fatalf("unexpected reviews after base change: %+v, err %v", rounds, err)
			}
			data, err := gate.reviewData()
			if err != nil || strings.Count(string(data), `"draft-test"`) != 1 || strings.Count(string(data), `"review-test"`) != 2 {
				t.Fatalf("dispatch reports after base change: %s, err %v", data, err)
			}
			checkValidationHandoff(t, state+".draft-task", "333", "draft_dispatch", 21, 1)
			want = append(want, "ready:start:pr-333", "ready:$review 333")
		case "draft-review-late", "draft-review-late-issue", "draft-review-interrupted", "draft-review-interrupted-issue",
			"draft-review-interrupted-received", "draft-review-interrupted-received-issue":
			want = append(want, "ready:start:pr-333", "ready:$review 333")
			if err != nil || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("Draft with a late receipt did not merge: %v\n%s", err, &out)
			}
			extended := strings.Contains(out.String(), "original agent still looks busy")
			resumed := strings.Contains(out.String(), "resumed Draft handoff from pane")
			if interrupted := strings.Contains(mode, "interrupted"); resumed != interrupted || !strings.Contains(mode, "received") && !extended {
				t.Fatalf("unexpected receipt wait: extended=%t resumed=%t\n%s", extended, resumed, &out)
			}
		case "draft-review-stop", "draft-review-stop-issue", "draft-review-repair", "draft-review-moved", "draft-review-moved-issue", "draft-review-moved-stale":
			want = append(want, "ready:start:pr-333", "ready:$review 333")
			if err != nil || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("repaired Draft did not merge: %v\n%s", err, &out)
			}
		case "draft-review-repeat":
			if err == nil || !strings.Contains(err.Error(), "same finding after a repair task") {
				t.Fatalf("unchanged rejection did not stop: %v\n%s", err, &out)
			}
		case "draft-review-limit":
			if err == nil || !strings.Contains(err.Error(), "--max-actions=1") {
				t.Fatalf("Draft follow-up ignored dispatch limit: %v\n%s", err, &out)
			}
		}
		log, err := os.ReadFile(logPath)
		if got := strings.Split(strings.TrimSpace(string(log)), "\n"); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("Draft review lifecycle = %v, want %v, err %v\n%s", got, want, err, &out)
		}
		return
	}
	if lateReceipt {
		args = append(args[:1], args[2:]...)
		err := run(append(args, "--task-receipt-timeout", "300ms"))
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "receipt still pending") ||
			!strings.Contains(out.String(), "rerun with --observe") {
			t.Fatalf("receipt timeout did not keep the Draft task for --observe: %v\n%s", err, &out)
		}
		name := sessionName(333)
		pane, err := ex.Exec("list-panes", "-s", "-t", "="+name, "-F", "#{pane_id}")
		if err != nil || len(strings.Fields(pane)) != 1 {
			t.Fatalf("expected one Draft pane after receipt timeout: %q, %v", pane, err)
		}
		pane = strings.TrimSpace(pane)
		if _, err := ex.Exec("copy-mode", "-t", pane); err != nil {
			t.Fatal(err)
		}
		err = run(append(args, "--observe", "--task-receipt-timeout", "300ms"))
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "receipt still pending") {
			t.Fatalf("--observe did not wait in copy mode: %v\n%s", err, &out)
		}
		if mode, err := ex.Exec("display-message", "-p", "-t", pane, "#{pane_in_mode}"); err != nil || strings.TrimSpace(mode) != "1" {
			t.Fatalf("waiting for the receipt changed copy mode: %q, %v", mode, err)
		}
		if err := os.WriteFile(state+".arm-release", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		gate, err := newDraftReadyGate("https://github.com/owner/repo/pull/333", 333)
		if err != nil {
			t.Fatal(err)
		}
		data, err := readGenericPRReport(filepath.Join(gate.dir, "active-draft.json"))
		var saved draftTaskReceipt
		if err != nil || json.Unmarshal(data, &saved) != nil {
			t.Fatalf("read saved Draft handoff: %v", err)
		}
		if _, err := gate.readRevision(ctx); err != nil {
			t.Fatal(err)
		}
		receiptOptions := testPRLoopOptions()
		receiptOptions.TaskReceiptTimeout = 5 * time.Second
		if err := waitForTaskReceipt(ctx, ex, pane, saved.Dir, "generic PR", receiptOptions, saved.Submitted, io.Discard); err != nil {
			t.Fatal(err)
		}
		observed := &managedPRAgents{executor: ex, options: prLoopOptions{IsolatedCheckout: true}}
		if task, err := gate.resumeDraftTask(ctx, ex, pane, observed, receiptOptions, io.Discard); err != nil || task.dir != saved.Dir || observed.draftCI == nil {
			t.Fatalf("could not adopt the received Draft task and CI in copy mode: %v", err)
		}
		if _, err := ex.Exec("send-keys", "-t", pane, "-X", "cancel"); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(mode, "superseded-ci") {
			// The saved handoff stays the same while GitHub reports a new
			// assignment or revision at a specific point in the CI flow.
			if mode == "superseded-ci" {
				t.Setenv("TMUXAI_TEST_CI_DRAFT_CHANGED", "true")
			} else {
				t.Setenv("TMUXAI_TEST_CI_CHANGES_DURING_DELIVERY", "true")
			}
			start := out.Len()
			err := run(append(args, "--observe"))
			if mode == "superseded-ci-head" || mode == "superseded-ci-base" {
				// The pending request is answered with one expiry, so the
				// replacement task can revalidate and poll fresh CI on the moved
				// revision instead of leaving the waiting task to time out.
				if err == nil || !strings.Contains(err.Error(), "--max-actions=2") {
					t.Fatalf("expired handoff did not continue to the review limit: %v\n%s", err, &out)
				}
				if n := strings.Count(out.String()[start:], "recorded Draft CI result. CI handoff expired"); n != 1 {
					t.Fatalf("expiry notices = %d, want 1:\n%s", n, &out)
				}
				notice := "recorded Draft CI result. CI handoff expired"
				before, after, _ := strings.Cut(out.String()[start:], notice)
				// The stale request was answered by the notice alone, and only the
				// replacement task's handoff was answered with checks.
				if strings.Contains(before, "recorded Draft CI result.") || !strings.Contains(after, "CI checks passed") {
					t.Fatalf("the first request did not get the expiry alone:\n%s", &out)
				}
				log, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(strings.TrimSpace(string(log)), "\n")
				if lines[0] != "draft:start:pr-333" || strings.Count(string(log), "draft:start:pr-333") != 1 {
					t.Fatalf("Draft lifecycle = %v\n%s", lines, &out)
				}
				expiry := slices.Index(lines, "draft:expired")
				if expiry <= slices.Index(lines, "draft:/repair 333 turn 1") || expiry > slices.Index(lines, "draft:/repair 333 turn 2") {
					t.Fatalf("expiry did not answer the waiting request first: %v\n%s", lines, &out)
				}
				if count, err := os.ReadFile(state + ".ci-count"); err != nil || string(count) != "6" {
					t.Fatalf("CI polls = %q, err = %v\n%s", count, err, &out)
				}
				moved := "CI checks passed at HEAD " + strings.Repeat("e", 40)
				if mode == "superseded-ci-base" {
					moved = "at base " + strings.Repeat("e", 40)
				}
				if !strings.Contains(out.String(), moved) {
					t.Fatalf("fresh CI was not evaluated on the moved revision %q:\n%s", moved, &out)
				}
				return
			}
			if !errors.Is(err, errDraftAssignmentChanged) {
				t.Fatalf("--observe did not reject the stale CI result: %v\n%s", err, &out)
			}
			if preserved := strings.Contains(out.String()[start:], "saved Draft handoff; rerun with --observe"); preserved {
				t.Fatalf("saved handoff preservation = %t after %v\n%s", preserved, err, &out)
			}
			log, err := os.ReadFile(logPath)
			want := []string{"draft:start:pr-333", "draft:/repair 333 turn 1"}
			if got := strings.Split(strings.TrimSpace(string(log)), "\n"); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("stale CI lifecycle = %v, want %v, err %v\n%s", got, want, err, &out)
			}
			return
		}
		if err := run(append(args, "--observe")); err != nil {
			t.Fatalf("--observe did not resume the original Draft task: %v\n%s", err, &out)
		}
		data, err = os.ReadFile(logPath)
		want := []string{"draft:start:pr-333", "draft:/repair 333 turn 1", "draft:/repair 333 turn 2",
			"draft:/repair 333 turn 3", "draft:/repair 333 turn 4", "ready:start:pr-333", "ready:$review 333"}
		if got := strings.Split(strings.TrimSpace(string(data)), "\n"); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("late receipt lifecycle = %v, want %v, err %v\n%s", got, want, err, &out)
		}
		for _, want := range []string{"has no receipt yet", "resumed Draft handoff from pane", "confirmed receipt; waiting for the independent Draft review verdict", "merged; stopped"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("late receipt output is missing %q:\n%s", want, &out)
			}
		}
		return
	}
	if mode == "native-superseded-ci" {
		t.Setenv("TMUXAI_TEST_CI_DRAFT_CHANGED", "true")
		err := run(args)
		if !errors.Is(err, errDraftAssignmentChanged) || strings.Contains(out.String(), "recorded Draft CI result") {
			t.Fatalf("custom Draft task received a result after its assignment changed: %v\n%s", err, &out)
		}
		data, err := os.ReadFile(logPath)
		if want := "ready:start:pr-333\nready:$review 333\ndraft:start:pr-333\ndraft:/repair 333 turn 1\n"; err != nil || string(data) != want {
			t.Fatalf("custom Draft lifecycle = %q, want %q, err = %v", data, want, err)
		}
		return
	}
	err = run(args)
	if mode == "blocked" {
		if err == nil || !strings.Contains(err.Error(), "PR has a merge conflict") {
			t.Fatalf("expected verified blocker, got %v\n%s", err, &out)
		}
		name := sessionName(333)
		if _, err := ex.Exec("list-panes", "-t", "="+name); err != nil {
			t.Fatalf("blocker should leave the reviewer pane for inspection: %v", err)
		}
		return
	}
	if err != nil {
		for _, number := range []int{333, 334} {
			name := sessionName(number)
			panes, _ := ex.Exec("list-panes", "-s", "-t", "="+name, "-F", "#{pane_id}")
			for _, pane := range strings.Fields(panes) {
				if screen, captureErr := ex.CaptureScreenClean(pane); captureErr == nil {
					t.Logf("last output in %s pane %s:\n%s", name, pane, screen)
				}
			}
		}
		t.Fatalf("managed PR loop failed: %v\n%s", err, out.String())
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode == "recommend-close" || mode == "manual-merge" {
		if mode == "manual-merge" {
			if string(data) != "ready:start:pr-333\nready:start:pr-334\n" || strings.Count(out.String(), "ready for manual merge") != 2 {
				t.Fatalf("manual merge review did not complete both PRs: %q\n%s", data, &out)
			}
		} else if string(data) != "draft:start:pr-333\nready:start:pr-334\n" || strings.Count(out.String(), "recommend closing") != 2 ||
			!strings.Contains(out.String(), "applied close recommendation label") ||
			!strings.Contains(out.String(), "label permission denied") || strings.Contains(out.String(), "merged; stopped") {
			t.Fatalf("recommendations did not complete both phases without merging: %q\n%s", data, &out)
		}
		if labels, err := os.ReadFile(state + ".labels"); err != nil || string(labels) != "pr=pr-333\npr=pr-334\n" {
			t.Fatalf("label attempts = %q, err = %v", labels, err)
		}
		for file, want := range map[string]string{state: firstState, state + "-next": `{"number":334,"state":"OPEN","isDraft":false}`} {
			if contents, err := os.ReadFile(file); err != nil || string(contents) != want {
				t.Fatalf("PR state = %q, want %q, err = %v", contents, want, err)
			}
		}
		return
	}
	if mode == "repair" {
		want := []string{"ready:start:pr-333", "ready:repair 333", "draft:start:pr-333", "draft:/repair 333 turn 1",
			"ready:$review 333", "ready:start:pr-334", "ready:$review 334"}
		if got := strings.Split(strings.TrimSpace(string(data)), "\n"); !reflect.DeepEqual(got, want) {
			t.Fatalf("repair handoff lifecycle = %v, want %v\n%s", got, want, out.String())
		}
		for _, want := range []string{"waiting for GitHub to report Draft", "to Draft for repair: invalid probabilities stop the collector",
			"[2/2] PR #334", "PR #334 is in the merge train"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("repair handoff output is missing %q:\n%s", want, out.String())
			}
		}
		return
	}
	// A built-in Draft task hands off twice; a failed run is repaired by a push
	// that expires the pinned version, so the runner revalidates the new HEAD in
	// a fresh task instead of stopping for a manual restart.
	want := []string{"ready:start:pr-333", "ready:$review 333", "draft:start:pr-333", "draft:/repair 333 turn 1",
		"draft:/repair 333 turn 2", "ready:$review 333", "ready:start:pr-334", "ready:$review 334"}
	if mode != "generic" {
		want = []string{"ready:start:pr-333", "ready:$review 333", "draft:start:pr-333", "draft:/repair 333 turn 1",
			"draft:/repair 333 turn 2", "draft:/repair 333 turn 3", "draft:/repair 333 turn 4",
			"ready:$review 333", "ready:start:pr-334", "ready:$review 334"}
	}
	if got := strings.Split(strings.TrimSpace(string(data)), "\n"); !reflect.DeepEqual(got, want) {
		t.Fatalf("managed agent lifecycle = %v, want %v\n%s", got, want, out.String())
	}
	if !strings.Contains(out.String(), "PR #334 is in the merge train") {
		t.Fatalf("missing merge train wait after reviewer exited:\n%s", out.String())
	}
	if count, err := os.ReadFile(state + ".ci-count"); err != nil || string(count) != "5" {
		t.Fatalf("CI polls = %q, err = %v", count, err)
	}
	if entries, err := os.ReadDir(filepath.Join(cache, "tmux-ai")); err != nil || len(entries) != 0 {
		t.Fatalf("successful batch left managed clones: %v, %v\n%s", entries, err, out.String())
	}
	if branch := checkoutGit(t, repo, "branch", "--show-current"); branch != "main" {
		t.Fatalf("caller branch after batch = %q, want main", branch)
	}
}

func TestPRStartupGateTrustPrompts(t *testing.T) {
	const claudeTrust = "Quick safety check\n Do you trust this folder?\n ❯ Yes, I trust this folder\n   No, exit\n Enter to confirm"
	const claudeExitSelected = "Quick safety check\n Do you trust this folder?\n   Yes, I trust this folder\n ❯ No, exit\n Enter to confirm"
	const codexPrompt = "OpenAI Codex\n\n› Ask Codex to do anything\n"
	const codexTrust = "Do you trust the contents of this directory?\n› 1. Yes, continue\n  2. No, quit\n\nTrust this folder?\n  Trust and continue"
	const piTrust = "Trust project folder?\n /work/repo\n → Trust\n   Trust parent folder (/work)\n   Trust (this session only)\n   Do not trust\n ↑↓ navigate  enter select  escape/ctrl+c cancel"
	start := time.Unix(1000, 0)

	for _, tc := range []struct{ name, screen string }{{"claude", claudeTrust}, {"claude exit selected", claudeExitSelected}, {"codex", codexTrust}, {"pi", piTrust}} {
		var gate prStartupGate
		if ready, err := gate.observe(tc.screen, start); ready || !errors.Is(err, errPRAgentNeedsConfirmation) {
			t.Fatalf("%s trust prompt: ready=%t err=%v", tc.name, ready, err)
		}
	}

	// Codex draws its input prompt first and the trust prompt a second later.
	var gate prStartupGate
	if ready, err := gate.observe(codexPrompt, start); ready || err != nil {
		t.Fatalf("fresh prompt: ready=%t err=%v", ready, err)
	}
	if ready, err := gate.observe(codexPrompt, start.Add(time.Second)); ready || err != nil {
		t.Fatalf("prompt after 1s: ready=%t err=%v", ready, err)
	}
	if ready, err := gate.observe(codexTrust, start.Add(1100*time.Millisecond)); ready || !errors.Is(err, errPRAgentNeedsConfirmation) {
		t.Fatalf("trust after prompt: ready=%t err=%v", ready, err)
	}

	// A trusted directory is ready once the prompt has been stable.
	gate = prStartupGate{}
	_, _ = gate.observe(codexPrompt, start)
	if ready, err := gate.observe(codexPrompt, start.Add(prStartupStable)); !ready || err != nil {
		t.Fatalf("stable prompt: ready=%t err=%v", ready, err)
	}
	// A busy screen resets the window.
	gate = prStartupGate{}
	_, _ = gate.observe(codexPrompt, start)
	_, _ = gate.observe("Loading…", start.Add(time.Second))
	if ready, _ := gate.observe(codexPrompt, start.Add(prStartupStable)); ready {
		t.Fatal("window was not reset by a non-prompt screen")
	}
}

// shortenPRStartupStable keeps fake-pane tests fast; the stable window itself
// is checked by TestPRStartupGateTrustPrompts.
func shortenPRStartupStable(t *testing.T) {
	t.Helper()
	old := prStartupStable
	prStartupStable = 0
	t.Cleanup(func() { prStartupStable = old })
}

// A short --agent-start-timeout must not be consumed by the stability window:
// a trusted agent with an immediate prompt still starts.
func TestWaitForStartupShortTimeoutCoversStabilityWindow(t *testing.T) {
	old := prStartupStable
	prStartupStable = 300 * time.Millisecond
	t.Cleanup(func() { prStartupStable = old })
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude"
	ex.CaptureHook = func(string, int) (string, error) { return "> ", nil }
	opts := testPRLoopOptions()
	opts.AgentStartTimeout = 50 * time.Millisecond
	agents := managedPRAgents{executor: ex, options: opts, out: &bytes.Buffer{}}
	if err := agents.waitForStartup(context.Background(), "%1"); err != nil {
		t.Fatalf("waitForStartup with short timeout: %v", err)
	}
}

func TestPRStartupGateUpdateMenu(t *testing.T) {
	const codexUpdate = "  Update available · 0.174.0 → 0.175.0\n› 1. Update now (runs `sh -c '...install.sh...'`)\n  2. Skip\n  3. Skip until next version\n  enter continue · esc skip"
	start := time.Unix(1000, 0)
	var gate prStartupGate
	ready, err := gate.observe(codexUpdate, start)
	if ready || !errors.Is(err, errPRAgentUpdateMenu) || errors.Is(err, errPRAgentNeedsConfirmation) {
		t.Fatalf("update menu: ready=%t err=%v", ready, err)
	}
	if !strings.Contains(err.Error(), "Update available") {
		t.Fatalf("error lacks the first screen line: %v", err)
	}
	// A prompt that only mentions an update is not stopped.
	gate = prStartupGate{}
	if _, err := gate.observe("OpenAI Codex\n\n› Ask Codex to do anything\n", start); err != nil {
		t.Fatalf("plain prompt: %v", err)
	}
	if managedPRStartupUpdateMenu("› Please update now the README\n") != "" {
		t.Fatal("a mention of update was taken for the menu")
	}
}

// Issue #106: a reviewer joins the PR's tmux session as a new window instead
// of opening a session of its own; without a PR session it still opens one.
func TestReviewerLaunchUsesThePRSession(t *testing.T) {
	for _, tc := range []struct {
		name, session, want, unwanted string
	}{
		{name: "PR session", session: "$7", want: "new-window -d -P -F #{pane_id} -t $7:", unwanted: "new-session"},
		{name: "no PR session", want: "new-session -d", unwanted: "new-window"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TMUXAI_TEST_LOG", filepath.Join(dir, "log"))
			const shim = `#!/bin/sh
echo "$*" >> "$TMUXAI_TEST_LOG"
case "$1" in
  new-session) printf '$1 %%1\n' ;;
  new-window) printf '%%2\n' ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(shim), 0o700); err != nil {
				t.Fatal(err)
			}
			options := testPRLoopOptions()
			options.AgentStartTimeout = 50 * time.Millisecond
			reviewer := &managedPRAgents{executor: tmux.NewExecutor(), options: options, out: io.Discard, checkout: dir, session: tc.session}
			// The fake pane never reports a running agent, so startup fails
			// after the launch; the launch itself is what this test checks.
			reviewer.options.ReviewAgentMode = "interactive"
			_, _ = reviewer.launchReviewer(context.Background(), 333, reviewAgent{Program: "test-reviewer", Mode: "pi"})
			log, err := os.ReadFile(filepath.Join(dir, "log"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(log), tc.want) || strings.Contains(string(log), tc.unwanted) {
				t.Fatalf("launch commands = %s, want %q and no %q", log, tc.want, tc.unwanted)
			}
			if !strings.Contains(string(log), "loop-run-agent") || !strings.Contains(string(log), "test-reviewer") || !strings.Contains(string(log), "--session-id") {
				t.Fatalf("reviewer did not use its own Pi mode: %s", log)
			}
			if reviewer.panes[prSupplementalReview] == "" {
				t.Fatalf("reviewer pane not recorded: %v", reviewer.panes)
			}
		})
	}
}

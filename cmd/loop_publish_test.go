package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestRunnerPushOptIn(t *testing.T) {
	for _, cmd := range []*cobra.Command{newIssueLoopCommand(), newPRLoopCommand()} {
		flag := cmd.Flags().Lookup("runner-push")
		if flag == nil || flag.DefValue != "false" {
			t.Errorf("%s needs explicit runner-push authorization", cmd.Name())
		}
	}
}

func publishFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
}

func submitCommit(t *testing.T, dir, sha, title, body string) {
	t.Helper()
	data, err := json.Marshal(publishRequest{sha, title, body})
	if err != nil {
		t.Fatal(err)
	}
	publishFile(t, filepath.Join(dir, "publish.json"), string(data))
}

// Resolve GitHub URLs normally. Substitute a local bare transport only for
// actual network operations, recording every push including rejected ones.
func publishFixture(t *testing.T, repo, branch string) (work, bare, sha string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	work = initPRCheckoutRepository(t, filepath.Join(root, "work"))
	bare = filepath.Join(root, "bare")
	checkoutGit(t, work, "clone", "--bare", ".", bare)
	checkoutGit(t, work, "remote", "add", "origin", repo)
	checkoutGit(t, work, "switch", "-c", branch)
	checkoutGit(t, work, "-c", "user.name=agent", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "tested")
	sha = checkoutGit(t, work, "rev-parse", "HEAD")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("BARE", bare)
	t.Setenv("DEST", repo)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	publishFile(t, filepath.Join(root, "git"), `#!/bin/sh
case " $* " in
 *" push "*) echo "$*" >> "$BARE/pushes";;
 *" ls-remote "*)
  # Every other read fails, both before and after the push.
  if [ -n "$LS_REMOTE_ERROR" ] && mkdir "$BARE/unreachable" 2>/dev/null; then
   printf '%b' "$LS_REMOTE_ERROR" >&2; exit 128
  fi
  rmdir "$BARE/unreachable" 2>/dev/null;;
 *) exec "$REAL_GIT" "$@";;
esac
exec "$REAL_GIT" -c "url.$BARE.insteadOf=$DEST" "$@"
`)
	return
}

func TestRunnerPushIssue(t *testing.T) {
	for _, resume := range []bool{false, true} {
		name := "fresh"
		if resume {
			name = "interrupted after push"
		}
		t.Run(name, func(t *testing.T) {
			work, bare, sha := publishFixture(t, "https://github.com/owner/repo", issueLoopBranch(12))
			gh := `#!/bin/sh
if [ "$1 $2" = "pr create" ]; then
 printf '%s\n' "$@" >> "$BARE/create"
 exit 1 # creation succeeded but response was lost
fi
[ "$1 $2" = "api graphql" ] || exit 90
if [ ! -f "$BARE/create" ]; then
 echo '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN"}}}}'
 exit 0
fi
if mkdir "$BARE/outage" 2>/dev/null; then echo 'api: connection reset by peer' >&2; exit 1; fi
if mkdir "$BARE/delay" 2>/dev/null; then
 echo '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN"}}}}'
 exit 0
fi
` + strings.Replace(draftWaitGH[strings.Index(draftWaitGH, "printf"):], `"isDraft":true`, `"isDraft":true,"headRefOid":"`+sha+`"`, 1)
			loop, ex, out := newDraftWaitFixture(t, gh)
			loop.options.RunnerPush = true
			loop.options.PhaseTimeout = 4 * time.Second
			a := &managedPRAgents{executor: ex, checkout: work, options: loop.options}
			dir := t.TempDir()
			if resume {
				if err := a.publishCommit(t.Context(), loop.repo, issueLoopBranch(12), sha, false); err != nil {
					t.Fatal(err)
				}
			}
			title, body := "Handle $local work", "Closes #12\n\nFailure: no push\nExpected: runner push\nTests: passed\nScope: GitHub only\n"+strings.Repeat("evidence ", 550)
			submitCommit(t, dir, sha, title, body)
			for range 2 {
				pr, err := loop.waitForDraftPR(t.Context(), 12, a, "%1", filepath.Join(dir, "blocked.txt"))
				if err != nil || pr.Number != 40 || pr.HeadRefOid != sha {
					t.Fatalf("%v %+v %s", err, pr, out)
				}
			}
			got, err := os.ReadFile(filepath.Join(bare, "create"))
			want := "pr\ncreate\n--repo\ngithub.com/owner/repo\n--draft\n--base\nmain\n--head\ntmux-ai/issue-12\n--title\n" + title + "\n--body\n" + body + "\n"
			if err != nil || string(got) != want || !strings.Contains(out.String(), "retrying in") {
				t.Fatalf("create mismatch or missing retry %v %s", err, out)
			}
			assertPublished(t, bare, issueLoopBranch(12), sha)
		})
	}
}

func TestRunnerPushRemoteReadRetries(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		retries      int
	}{
		{"https", "fatal: unable to access 'https://github.com/owner/repo/': Could not resolve host: github.com\\n", 2},
		{"ssh", "ssh: connect to host github.com port 22: Connection refused\\r\\nfatal: Could not read from remote repository.\\n", 2},
		{"denied", "git@github.com: Permission denied (publickey).\\r\\nfatal: Could not read from remote repository.\\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, bare, sha := publishFixture(t, "https://github.com/owner/repo", issueLoopBranch(12))
			t.Setenv("LS_REMOTE_ERROR", tc.stderr)
			l, ex, _ := newDraftWaitFixture(t, "#!/bin/sh\nexit 90\n")
			l.options.RunnerPush = true
			var out bytes.Buffer
			a := &managedPRAgents{executor: ex, checkout: work, options: l.options, out: &out}
			err := a.publishCommit(t.Context(), l.repo, issueLoopBranch(12), sha, false)
			if got := strings.Count(out.String(), "retrying in"); got != tc.retries || (err == nil) != (tc.retries > 0) {
				t.Fatalf("retries = %d, err = %v\n%s", got, err, &out)
			}
			if tc.retries > 0 {
				assertPublished(t, bare, issueLoopBranch(12), sha)
			} else if _, err := os.Stat(filepath.Join(bare, "pushes")); !os.IsNotExist(err) {
				t.Fatal("unexpected push")
			}
		})
	}
}

func assertPublished(t *testing.T, bare, branch, sha string) {
	t.Helper()
	pushes, err := os.ReadFile(filepath.Join(bare, "pushes"))
	if err != nil || bytes.Count(pushes, []byte("\n")) != 1 || strings.Contains(string(pushes), "--force") || checkoutGit(t, bare, "rev-parse", "refs/heads/"+branch) != sha {
		t.Fatalf("wrong publication %s %v", pushes, err)
	}
}

func TestRunnerPushRefusals(t *testing.T) {
	for _, mode := range []string{"unauthorized", "blocker", "missing copy", "local only", "changed HEAD", "wrong remote", "wrong branch", "diverged"} {
		t.Run(mode, func(t *testing.T) {
			work, bare, sha := publishFixture(t, "https://github.com/owner/repo", issueLoopBranch(12))
			l, ex, _ := newDraftWaitFixture(t, `#!/bin/sh
echo '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN"}}}}'
`)
			l.options.RunnerPush = true
			l.options.PhaseTimeout = time.Second
			dir := t.TempDir()
			a := &managedPRAgents{checkout: work, options: l.options, executor: ex}
			ctx := t.Context()
			var err error
			switch mode {
			case "blocker":
				publishFile(t, filepath.Join(dir, "blocked.txt"), "permission denied for push")
				_, err = l.waitForDraftPR(ctx, 12, a, "%1", filepath.Join(dir, "blocked.txt"))
				if err == nil || !strings.Contains(err.Error(), "permission denied") {
					t.Fatal(err)
				}
			case "local only", "missing copy":
				if mode == "missing copy" {
					submitCommit(t, dir, sha, "", "Closes #12")
				}
				submitted, err := l.publishIssue(ctx, a, 12, dir)
				if submitted != "" || err != nil {
					t.Fatal(submitted, err)
				}
				if mode == "missing copy" {
					if _, err := os.Stat(filepath.Join(dir, "publish-needed.txt")); err != nil {
						t.Fatal(err)
					}
				}
			default:
				submitted := sha
				switch mode {
				case "unauthorized":
					a.options.RunnerPush = false
				case "changed HEAD":
					submitted = checkoutGit(t, work, "rev-parse", "main")
				case "wrong remote":
					checkoutGit(t, work, "remote", "set-url", "--push", "origin", "https://github.com/owner/elsewhere")
				case "wrong branch":
					checkoutGit(t, work, "switch", "-c", "other")
				case "diverged":
					checkoutGit(t, bare, "branch", issueLoopBranch(12), "main")
					other := checkoutGit(t, bare, "-c", "user.name=other", "-c", "user.email=test@example.org", "commit-tree", "main^{tree}", "-p", "main", "-m", "other")
					checkoutGit(t, bare, "update-ref", "refs/heads/"+issueLoopBranch(12), other)
				}
				err = a.publishCommit(ctx, l.repo, issueLoopBranch(12), submitted, false)
				if err == nil {
					t.Fatal("expected refusal")
				}
			}
			if mode == "diverged" {
				if checkoutGit(t, bare, "log", "-1", "--format=%s", issueLoopBranch(12)) != "other" {
					t.Fatal("remote overwritten")
				}
			} else if _, err := os.Stat(filepath.Join(bare, "pushes")); !os.IsNotExist(err) {
				t.Fatal("unexpected push")
			}
			if checkoutGit(t, work, "rev-parse", "HEAD") != sha {
				t.Fatal("lost work")
			}
		})
	}
}

func TestRunnerPushRepairBothLoops(t *testing.T) {
	for _, kind := range []string{"pr-loop", "issue-loop"} {
		t.Run(kind, func(t *testing.T) {
			gate, task, ex := candidateFixture(t)
			work, bare, sha := publishFixture(t, "https://github.com/example/project", "topic")
			checkoutGit(t, bare, "branch", "topic", "main")
			t.Setenv("TEST_HEAD", checkoutGit(t, bare, "rev-parse", "topic"))
			root := os.TempDir()
			data, err := os.ReadFile(filepath.Join(root, "gh"))
			if err != nil {
				t.Fatal(err)
			}
			script := strings.Replace(string(data), `"headRefOid":`, `"headRefName":"topic","headRepository":{"url":"https://github.com/example/project"},"headRefOid":`, 1)
			script = strings.Replace(script, "printf", `TEST_HEAD=$(git -C "$BARE" rev-parse topic)
printf`, 1)
			publishFile(t, filepath.Join(root, "gh"), script)
			target, err := prSessionIdentity(candidateURL, 17)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("SESSION_NAME", target.legacyName)
			publishFile(t, filepath.Join(root, "tmux"), `#!/bin/sh
case "$1 $5" in
 'display-message #{socket_path}'*) printf 'socket\n%%33\n401\n';;
 'display-message '*) echo '0|0||claude';;
 'list-sessions '*) printf '$1\t%s\thash\n' "$SESSION_NAME";;
 'list-panes '*) echo '$1 %33';;
 'set-option '*) ;;
 *) exit 95;;
esac
`)
			o := testPRLoopOptions()
			o.DraftPane, o.ReadyPane = "", ""
			o.DraftAgent, o.ReadyAgent = "claude", "codex"
			o.RunnerPush, o.GenericPrompts, o.Observe, o.StablePolls = true, true, true, 1
			o.PhaseTimeout = 3 * time.Second
			o.PollInterval = time.Millisecond
			a := &managedPRAgents{checkout: work, session: "$1", options: o}
			save, _, err := gate.prepareDraftTaskReceipt(t.Context(), ex, task, a, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := save(); err != nil {
				t.Fatal(err)
			}
			submitCommit(t, task.dir, sha, "never edit", "never edit")
			staleReady(t, task)
			var out bytes.Buffer
			var issues *issueLoop
			n := 17
			if kind == "issue-loop" {
				issues = &issueLoop{options: o, out: &out}
				n = 16
			}
			f := &candidateLoopForge{}
			ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
			if err := runPRBatch(ctx, o, []int{n}, issues, &out); !errors.Is(err, errDraftHandoff) {
				t.Fatalf("%v: %s", err, &out)
			}
			assertPublished(t, bare, "topic", sha)
			for _, action := range []string{"begin", "submit"} {
				if err := gate.draftCandidate(ctx, task.dir, action, "passed", "", io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			reviewed := false
			_, err = gate.accept(ctx, task, func(_ context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
				reviewed = c.Head == sha
				return draftReadyReview{draftReadyCandidate: c, Approved: &reviewed, Reason: "verified"}, nil
			}, io.Discard)
			if err != nil || !reviewed {
				t.Fatalf("new HEAD review %v: %v", reviewed, err)
			}
		})
	}
}

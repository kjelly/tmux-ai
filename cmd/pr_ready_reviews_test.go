package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const supplementalTestHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestPRLoopSupplementalReviewCommands(t *testing.T) {
	const modelArg = `pr.review-models=["ollama/deepseek-v4.1-flash:cloud","ollama/glm-5.3-flash:cloud"]`
	const first = `mise exec -- go run ./cmd/hufu run --team hufu-pr --new --input '` + modelArg + `' "Review $TMUX_AI_PR_REPO#$TMUX_AI_PR_NUMBER"`
	const second = `printf 'second review posted\n' >> "$REVIEW_TEST_LOG"`
	const ready = `{"number":333,"state":"OPEN","isDraft":false,"labels":[],"headRefOid":"` + supplementalTestHead + `","url":"https://github.com/owner/repo/pull/333"}`
	for _, tc := range []struct {
		name, command, wantError string
		dryRun                   bool
	}{
		{name: "success", command: second},
		{name: "failed", command: second + "; exit 7", wantError: "review command 2: exit status 7"},
		{name: "stale head", command: second + `; sed s/aaaaaaaa/bbbbbbbb/g "$REVIEW_TEST_STATE" > "$REVIEW_TEST_STATE.tmp" && mv "$REVIEW_TEST_STATE.tmp" "$REVIEW_TEST_STATE"`, wantError: "changed during supplemental review"},
		{name: "returned to draft", command: second + `; sed s/false/true/ "$REVIEW_TEST_STATE" > "$REVIEW_TEST_STATE.tmp" && mv "$REVIEW_TEST_STATE.tmp" "$REVIEW_TEST_STATE"`, wantError: "is now draft; expected Ready"},
		{name: "dry run", command: second, dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			repo := initPRCheckoutRepository(t, filepath.Join(dir, "repo"))
			checkoutGit(t, repo, "switch", "pr-333")
			useManagedPRWorkingDirectory(t, repo)
			write := func(name, data string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), mode); err != nil {
					t.Fatal(err)
				}
			}
			write("gh", `#!/bin/sh
case "$*" in
  *number,state,isDraft,labels*) exec cat "$REVIEW_TEST_STATE" ;;
  *number,url,headRefName) printf '%s' '{"number":333,"url":"https://github.com/owner/repo/pull/333","headRefName":"pr-333"}' ;;
  *) exit 2 ;;
esac
`, 0o700)
			write("tmux", `#!/bin/sh
case "$1:$5" in
  'display-message:#{pane_id}')
    if [ "$4" = project:1 ]; then printf '%%11\n'; else printf '%%12\n'; fi ;;
  'display-message:#{pane_current_path}') pwd ;;
  display-message:*) printf '0|0||codex' ;;
  load-buffer:*) cat "$4" >> "$REVIEW_TEST_LOG" ;;
  paste-buffer:*|delete-buffer:*) ;;
  send-keys:*) printf '%s' '{"number":333,"state":"MERGED"}' > "$REVIEW_TEST_STATE" ;;
  *) exit 2 ;;
esac
`, 0o700)
			write("mise", `#!/bin/sh
printf 'cwd=%s\nurl=%s\nhead=%s\n' "$PWD" "$TMUX_AI_PR_URL" "$TMUX_AI_PR_HEAD" >> "$REVIEW_TEST_LOG"
printf '%s\n' "$@" >> "$REVIEW_TEST_LOG"
`, 0o700)
			write("state.json", ready, 0o600)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("REVIEW_TEST_STATE", filepath.Join(dir, "state.json"))
			log := filepath.Join(dir, "reviews.log")
			t.Setenv("REVIEW_TEST_LOG", log)

			command := newPRLoopCommand()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			command.SetContext(ctx)
			args := []string{"333", "--draft-pane", "project:1", "--ready-pane", "project:2",
				"--stable-polls", "1", "--poll-interval", "10ms", "--submit-delay", "0",
				"--review-command", first, "--review-command", tc.command,
				"--draft-command", "/prepare {pr}", "--ready-command", "$review {pr}"}
			if tc.dryRun {
				args = append(args, "--dry-run", "--review-agent", "test-coding-agent --flag")
			}
			command.SetArgs(args)
			var out bytes.Buffer
			command.SetOut(&out)
			command.SetErr(&out)
			err := command.Execute()
			if tc.wantError == "" && err != nil || tc.wantError != "" &&
				(!errors.Is(err, errPRReadyReviews) || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("Execute() = %v, want %q\n%s", err, tc.wantError, &out)
			}
			data, err := os.ReadFile(log)
			if tc.dryRun {
				if !errors.Is(err, os.ErrNotExist) || !strings.Contains(out.String(), first) ||
					!strings.Contains(out.String(), "Would launch review agent 1: test-coding-agent --flag") {
					t.Fatalf("invalid dry run: log=%q, err=%v\n%s", data, err, &out)
				}
				return
			}
			want := fmt.Sprintf("cwd=%s\nurl=https://github.com/owner/repo/pull/333\nhead=%s\n", repo, supplementalTestHead) +
				"exec\n--\ngo\nrun\n./cmd/hufu\nrun\n--team\nhufu-pr\n--new\n--input\n" +
				modelArg + "\nReview owner/repo#333\nsecond review posted\n"
			if tc.wantError == "" {
				want += "$review 333"
			}
			if err != nil || string(data) != want {
				t.Fatalf("review/Ready dispatch order = %q, err=%v\nwant %q", data, err, want)
			}
		})
	}
}

// A label added during a review command pauses the PR before a review agent
// is launched.
func TestPRReadyReviewsPauseBeforeReviewAgent(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	for name, script := range map[string]string{
		"gh": `#!/bin/sh
case "$*" in
  *number,state,isDraft,labels*) printf '%s' '{"number":333,"state":"OPEN","isDraft":false,"labels":[],"headRefOid":"` + supplementalTestHead + `","url":"https://github.com/owner/repo/pull/333"}' ;;
  *"--json labels"*) printf 'gh labels\n' >> "` + log + `"; printf '%s' '{"labels":[{"name":"needs-human"}]}' ;;
  *) exit 2 ;;
esac
`,
		"tmux": "#!/bin/sh\nprintf 'tmux %s\\n' \"$1\" >> \"" + log + "\"\nexit 2\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	o := testPRLoopOptions()
	o.NeedsHumanLabel = "needs-human"
	o.ReviewCommands = []string{"printf 'review command\\n' >> '" + log + "'"}
	o.ReviewAgents = []string{"test-coding-agent"}
	r := prReadyReviews{options: o, executor: tmux.NewExecutor(), out: io.Discard}
	err := r.run(context.Background())
	var pause *personPause
	if !errors.As(err, &pause) {
		t.Fatalf("run() = %v, want a person's pause", err)
	}
	if data, _ := os.ReadFile(log); string(data) != "review command\ngh labels\n" {
		t.Fatalf("calls = %q, want the review command and a label check, without a tmux launch", data)
	}
}

func TestLivePRLoopSupplementalReviewAgent(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to test with real tmux")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required for the fake agent TUI")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "reviewer.py")
	const reviewer = `import pathlib, re, sys
flag, log = sys.argv[1:]
assert flag == "--example-permissions-flag"
task = input("> ")
path = pathlib.Path(re.search(r'"([^"]+)"', task)[1])
prompt = path.read_text()
assert "https://github.com/owner/repo/pull/333" in prompt
assert "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" in prompt
assert "Post your findings" in prompt
assert "as a GitHub comment" in prompt and "Do not approve or request changes" in prompt
(path.parent / "received").mkdir()
pathlib.Path(log).write_text("posted")
(path.parent / "published").mkdir()
input("> ")
`
	if err := os.WriteFile(script, []byte(reviewer), 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "review.log")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ex := tmux.NewExecutor()
	session := fmt.Sprintf("tmux-ai-review-333-%d", os.Getpid())
	t.Cleanup(func() { _, _ = ex.Exec("kill-session", "-t", session) })
	r := prReadyReviews{
		options:  prLoopOptions{Number: 333, AgentStartTimeout: 5 * time.Second, PollInterval: 20 * time.Millisecond},
		executor: ex, out: io.Discard,
		target: prWorkflowView{URL: "https://github.com/owner/repo/pull/333", Head: supplementalTestHead},
	}
	program := "python3 " + shellQuote(script) + " --example-permissions-flag " + shellQuote(log)
	if err := r.runAgent(ctx, program); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(log); err != nil || string(data) != "posted" {
		t.Fatalf("publication = %q, err=%v", data, err)
	}
	if _, err := ex.Exec("has-session", "-t", session); err == nil {
		t.Fatal("reviewer session was left running after publication")
	}
}

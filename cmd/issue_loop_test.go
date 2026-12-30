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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestIssueLoopSelectPR(t *testing.T) {
	const linked = `{"number":40,"url":"https://github.com/owner/repo/pull/40","state":"OPEN","baseRepository":{"id":"repo"},"closingIssuesReferences":{"totalCount":1,"nodes":[{"number":12,"repository":{"id":"repo"}}]}}`
	const merged = `{"number":40,"state":"MERGED","baseRepository":{"id":"repo"}}`
	const old = `{"number":39,"url":"https://github.com/owner/repo/pull/39","state":"MERGED","mergedAt":"2026-12-28T07:18:00Z","baseRepository":{"id":"repo"},"headRepository":{"id":"repo"}}`
	const reopened = `{"reopenedAt":"2026-12-28T13:51:00Z"}`
	openIssue := func(event, links, branch string) string {
		return `{"issue":{"number":12,"state":"OPEN","timelineItems":{"nodes":[` + event + `]},
			"closedByPullRequestsReferences":{"nodes":[` + links + `]}},
			"pullRequests":{"nodes":[` + branch + `]}}`
	}
	mergedWithLink := strings.Replace(linked, `"state":"OPEN"`, `"state":"MERGED"`, 1)
	closedByCommit := func(total int, prs string) string {
		return `{"issue":{"number":12,"state":"CLOSED","timelineItems":{"nodes":[{"closer":{"__typename":"Commit",
			"associatedPullRequests":{"totalCount":` + strconv.Itoa(total) + `,"nodes":[` + prs + `]}}}]}}}`
	}
	loop := issueLoop{repo: issueLoopRepository{ID: "repo", URL: "https://github.com/owner/repo"}, numbers: []int{12, 15}}
	for _, tt := range []struct {
		name, data, wantError string
		number                int
	}{
		{"new", `{"issue":{"number":12,"state":"OPEN"}}`, "", 0},
		{"reopened both sources", openIssue(reopened, old, old), "", 0},
		{"reopened link only", openIssue(reopened, old, ""), "", 0},
		{"reopened branch only", openIssue(reopened, "", old), "", 0},
		{"reopened reuse", openIssue(reopened, linked, old), "", 40},
		{"reopened ambiguous", openIssue(reopened, linked+","+strings.ReplaceAll(linked, "40", "41"), old),
			"multiple candidate PRs for issue #12: https://github.com/owner/repo/pull/40, https://github.com/owner/repo/pull/41", 0},
		{"no reopen event", openIssue("", old, ""), "is MERGED while issue #12 is open", 0},
		{"no merge time", openIssue(reopened, mergedWithLink, ""), "is MERGED while issue #12 is open", 0},
		{"same instant", openIssue(strings.Replace(reopened, "13:51", "07:18", 1), old, ""), "is MERGED while issue #12 is open", 0},
		{"merged after reopen", openIssue(strings.Replace(reopened, "13:51", "06:00", 1), old, ""), "is MERGED while issue #12 is open", 0},
		{"reuse", `{"issue":{"number":12,"state":"OPEN","closedByPullRequestsReferences":{"totalCount":1,"nodes":[` + linked + `]}}}`, "", 40},
		{"deduplicate branch result", `{"issue":{"number":12,"state":"OPEN","closedByPullRequestsReferences":{"totalCount":1,"nodes":[` + linked + `]}},
			"pullRequests":{"totalCount":1,"nodes":[` + strings.Replace(linked, `"baseRepository"`, `"headRepository":{"id":"repo"},"baseRepository"`, 1) + `]}}`, "", 40},
		{"parent ignores closed PR", `{"issue":{"number":12,"state":"OPEN","subIssues":{"totalCount":1}},"pullRequests":{"totalCount":1,"nodes":[` +
			strings.Replace(strings.Replace(linked, `"state":"OPEN"`, `"state":"CLOSED"`, 1), `"baseRepository"`, `"headRepository":{"id":"repo"},"baseRepository"`, 1) + `]}}`, "", 0},
		{"closed PR without children", `{"issue":{"number":12,"state":"OPEN"},"pullRequests":{"totalCount":1,"nodes":[` +
			strings.Replace(strings.Replace(linked, `"state":"OPEN"`, `"state":"CLOSED"`, 1), `"baseRepository"`, `"headRepository":{"id":"repo"},"baseRepository"`, 1) + `]}}`, "is CLOSED while issue #12 is open", 0},
		{"multiple PRs", `{"issue":{"number":12,"state":"OPEN","closedByPullRequestsReferences":{"totalCount":2,"nodes":[` + linked + `,` +
			strings.ReplaceAll(linked, "40", "41") + `]}}}`, "multiple candidate PRs", 0},
		{"PR shared with another queued issue", `{"issue":{"number":12,"state":"OPEN","closedByPullRequestsReferences":{"totalCount":1,"nodes":[` +
			strings.Replace(linked, `"totalCount":1,"nodes":[`, `"totalCount":2,"nodes":[{"number":15,"repository":{"id":"repo"}},`, 1) + `]}}}`, "", 40},
		{"branch PR without a closing keyword", `{"issue":{"number":12,"state":"OPEN"},"pullRequests":{"totalCount":1,"nodes":[{"number":40,
			"url":"https://github.com/owner/repo/pull/40","state":"OPEN","headRepository":{"id":"repo"},"baseRepository":{"id":"repo"}}]}}`, "", 40},
		{"closed PR", `{"issue":{"number":12,"state":"OPEN"},"pullRequests":{"totalCount":1,"nodes":[{"number":40,
			"url":"https://github.com/owner/repo/pull/40","state":"CLOSED","headRepository":{"id":"repo"},"baseRepository":{"id":"repo"}}]}}`, "is CLOSED while issue #12 is open", 0},
		{"merged issue", `{"issue":{"number":12,"state":"CLOSED","timelineItems":{"nodes":[{"closer":` + merged + `}]}}}`, "", 40},
		{"closing commit with linked PR", closedByCommit(1, mergedWithLink), "", 40},
		{"closing commit with unrelated PR", closedByCommit(1, merged), "closed without a verified merged PR", 0},
		{"closing commit with foreign PR", closedByCommit(1, strings.Replace(mergedWithLink, `"baseRepository":{"id":"repo"}`, `"baseRepository":{"id":"foreign"}`, 1)), "closed without a verified merged PR", 0},
		{"closing commit with ambiguous PRs", closedByCommit(2, mergedWithLink+","+strings.Replace(mergedWithLink, `"number":40`, `"number":41`, 1)), "multiple merged PRs", 0},
		{"closing commit with truncated PRs", closedByCommit(11, mergedWithLink), "too many PRs associated", 0},
		{"manually closed issue", `{"issue":{"number":12,"state":"CLOSED","timelineItems":{"nodes":[{"closer":null}]}}}`, "closed without a verified merged PR", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var status issueLoopStatus
			if err := json.Unmarshal([]byte(tt.data), &status); err != nil {
				t.Fatal(err)
			}
			pr, err := loop.selectPR(status)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("error = %v, want %q", err, tt.wantError)
				}
			} else if err != nil || pr.Number != tt.number {
				t.Fatalf("PR = %d, err = %v, want PR %d", pr.Number, err, tt.number)
			}
		})
	}
}

func TestIssueLoopDryRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const gh = `#!/bin/sh
case "$1 $2" in
  'repo view') printf '%s' '{"id":"repo","url":"https://github.com/owner/repo","defaultBranchRef":{"name":"main"}}' ;;
  'api graphql')
    case "${10}" in
      issue=12) printf '%s' '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN"}}}}' ;;
      issue=15|issue=19)
        n=${10#issue=}
        pr=$((n + 25))
        printf '{"data":{"node":{"issue":{"number":%s,"url":"https://github.com/owner/repo/issues/%s","state":"OPEN","closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":%s,"url":"https://github.com/owner/repo/pull/%s","state":"OPEN","baseRepository":{"id":"repo"}}]}}}}}' "$n" "$n" "$pr" "$pr" ;;
      *) exit 2 ;;
    esac ;;
  'api --hostname')
    case "$5" in
      */dependencies/blocked_by\?*) printf '%s' '[]' ;;
      *) exit 2 ;;
    esac ;;
  'pr view')
    case "$3" in
      40) printf '%s' '{"number":40,"state":"OPEN","isDraft":true}' ;;
      44) printf '%s' '{"number":44,"state":"OPEN","isDraft":false}' ;;
      *) exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "issues.txt")
	if err := os.WriteFile(path, []byte("# ordered\n15\n12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		args       []string
		want       []string
		unexpected string
		wantError  string
	}{
		{
			name: "file order", args: []string{"--file", path},
			want: []string{"[1/2] Issue #15", "[2/2] Issue #12"},
		},
		{
			name: "default dispatch",
			args: []string{"12", "15"},
			want: []string{"Would implement issue #12 with claude in the current working directory",
				"[2/2] Issue #15", "existing PR https://github.com/owner/repo/pull/40",
				"built-in draft prompt", "Would check out the PR in the current working directory"},
		},
		{name: "plan new issues only", args: []string{"12", "15", "--sa-plan", "always", "--scope-agent", "pi", "--scope-agent-mode", "pi"},
			want: []string{"Would plan issue #12 with pi -p (always)", "Would implement issue #12"}, unexpected: "Would plan issue #15"},
		{name: "explicit planner", args: []string{"12", "--sa-plan", "always", "--sa-agent", "codex", "--sa-agent-mode", "codex"},
			want: []string{"Would plan issue #12 with codex exec"}},
		{name: "invalid planning mode", args: []string{"12", "--sa-plan", "sometimes"}, wantError: "--sa-plan must be"},
		{name: "invalid planner mode", args: []string{"12", "--sa-agent-mode", "broken"}, wantError: "--sa-mode"},
		{
			name: "role modes and inherited issue agent",
			args: []string{"12", "15", "19", "--draft-agent", "direnv exec . pi", "--draft-agent-mode", "pi", "--ready-agent", "ollama launch opencode --model demo", "--ready-agent-mode", "opencode", "--review-agent", "pi", "--review-agent-mode", "pi"},
			want: []string{"Would implement issue #12 with direnv exec . pi -p in", "draft -> direnv exec . pi -p:", "Would launch review agent 1: pi -p", "ready -> ollama launch opencode --model demo -- run:"},
		},
		{
			name: "issue mode explicitly overrides draft",
			args: []string{"12", "--draft-agent", "pi", "--draft-agent-mode", "pi", "--issue-agent-mode", "interactive"},
			want: []string{"Would implement issue #12 with pi in"},
		},
		{
			name:      "invalid mode before dispatch",
			args:      []string{"12", "--ready-agent-mode", "invalid"},
			wantError: "--ready-mode: unknown agent mode",
		},
		{
			name: "observe first issue and plan reviewers for the next",
			args: []string{"15", "19", "--observe", "--review-command", "review script",
				"--review-command", "second script", "--review-agent", "review agent"},
			want: []string{"PR github.com/owner/repo#40: observing draft; initial command skipped.",
				"[2/2] Issue #19", "Would run review command 1: review script",
				"Would run review command 2: second script", "Would launch review agent 1: review agent",
				"PR github.com/owner/repo#44: ready -> codex: built-in ready prompt"},
			unexpected: "built-in draft prompt",
		},
		{
			name:       "observe requires an existing PR",
			args:       []string{"12", "15", "--observe"},
			wantError:  "--observe requires an existing open PR for the first issue",
			unexpected: "[2/2]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := newIssueLoopCommand()
			command.SetArgs(append([]string{"--repo", "owner/repo", "--draft-agent", "claude",
				"--ready-agent", "codex", "--dry-run", "--stable-polls", "1"}, tc.args...))
			var out bytes.Buffer
			command.SetOut(&out)
			command.SetErr(&out)
			err := command.Execute()
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("dry run: %v\n%s", err, &out)
			}
			remaining := out.String()
			for _, want := range tc.want {
				var found bool
				_, remaining, found = strings.Cut(remaining, want)
				if !found {
					t.Fatalf("missing %q in plan:\n%s", want, &out)
				}
			}
			if tc.unexpected != "" && strings.Contains(out.String(), tc.unexpected) {
				t.Fatalf("unexpected %q in plan:\n%s", tc.unexpected, &out)
			}
		})
	}
}

func TestIssueLoopDryRunGatesExistingPRAndPlannedBlockers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const gh = `#!/bin/sh
case "$1 $2" in
  'repo view') printf '%s' '{"id":"repo","url":"https://github.com/owner/repo","defaultBranchRef":{"name":"main"}}' ;;
  'api graphql')
    case "${10}" in
      issue=250)
        printf '%s' '{"data":{"node":{"issue":{"number":250,"url":"https://github.com/owner/repo/issues/250","state":"OPEN","closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":251,"url":"https://github.com/owner/repo/pull/251","state":"OPEN","baseRepository":{"id":"repo"}}]}}}}}' ;;
      issue=251|issue=252|issue=265)
        n=${10#issue=}
        printf '{"data":{"node":{"issue":{"number":%s,"url":"https://github.com/owner/repo/issues/%s","state":"OPEN"}}}}' "$n" "$n" ;;
      *) exit 2 ;;
    esac ;;
  'api --hostname')
    case "$5" in
      */250/dependencies/blocked_by\?*) printf '%s' '[{"state":"open","html_url":"https://github.com/owner/repo/issues/253"}]' ;;
      */251/dependencies/blocked_by\?*) printf '%s' '[{"state":"open","html_url":"https://github.com/owner/repo/issues/252"}]' ;;
      */dependencies/blocked_by\?*) printf '%s' '[]' ;;
      *) exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}

	command := newIssueLoopCommand()
	command.SetArgs([]string{"--repo", "owner/repo", "--draft-agent", "claude", "--ready-agent", "codex",
		"--dry-run", "--stable-polls", "1", "252", "251", "250", "265"})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&out)
	err := command.Execute()
	var batch deferredIssueBatch
	if !errors.As(err, &batch) || len(batch) != 1 || batch[0] != 250 {
		t.Fatalf("dry run batch error = %v\n%s", err, &out)
	}
	for _, want := range []string{
		// #251's only blocker was planned earlier in the same dry run.
		"Would implement issue #252",
		"Would implement issue #251",
		// #250's open blocker wins over its open PR, and #265 still runs.
		"Issue #250 deferred: open blocking issues: https://github.com/owner/repo/issues/253",
		"Would implement issue #265",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in plan:\n%s", want, &out)
		}
	}
	for _, unwanted := range []string{"PR github.com/owner/repo#251", "Issue #251 deferred", "Would implement issue #250"} {
		if strings.Contains(out.String(), unwanted) {
			t.Fatalf("unexpected %q in plan:\n%s", unwanted, &out)
		}
	}
}

func TestIssueLoopResumesPRWithClosedChild(t *testing.T) {
	for _, tc := range []struct {
		tracking string
		blocked  bool
	}{
		{"expand", false},
		{"defer", false},
		{"expand", true},
		{"defer", true},
	} {
		t.Run(tc.tracking+"/blocked="+strconv.FormatBool(tc.blocked), func(t *testing.T) {
			blockers := "[]"
			if tc.blocked {
				blockers = `[{"state":"open","html_url":"https://github.com/owner/repo/issues/304"}]`
			}
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			gh := `#!/bin/sh
case "$1 $2" in
  'repo view') printf '%s' '{"id":"repo","url":"https://github.com/owner/repo","defaultBranchRef":{"name":"main"}}' ;;
  'api graphql')
    case "${10}" in
      issue=300)
        printf '%s' '{"data":{"node":{"issue":{"number":300,"url":"https://github.com/owner/repo/issues/300","state":"OPEN","subIssues":{"totalCount":1},"closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":302,"url":"https://github.com/owner/repo/pull/302","state":"OPEN","baseRepository":{"id":"repo"}}]}}}}}' ;;
      *) exit 2 ;;
    esac ;;
  'api --hostname')
    case "$5" in
      */300/dependencies/blocked_by\?*) printf '%s' '` + blockers + `' ;;
      *) exit 2 ;;
    esac ;;
  'pr view')
    case "$3" in
      302) printf '%s' '{"number":302,"state":"OPEN","isDraft":true}' ;;
      *) exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
				t.Fatal(err)
			}
			command := newIssueLoopCommand()
			command.SetArgs([]string{"300", "--repo", "owner/repo", "--draft-agent", "claude",
				"--ready-agent", "codex", "--dry-run", "--tracking", tc.tracking})
			var out bytes.Buffer
			command.SetOut(&out)
			command.SetErr(&out)
			err := command.Execute()
			if tc.blocked {
				// The open blocker wins over the open PR in both tracking modes.
				var batch deferredIssueBatch
				if !errors.As(err, &batch) || len(batch) != 1 || batch[0] != 300 {
					t.Fatalf("blocked batch result = %v\n%s", err, &out)
				}
				for _, want := range []string{"Issue #300 deferred: open blocking issues: https://github.com/owner/repo/issues/304"} {
					if !strings.Contains(out.String(), want) {
						t.Fatalf("missing %q in:\n%s", want, &out)
					}
				}
				if strings.Contains(out.String(), "/pull/302") {
					t.Fatalf("blocked issue must not reach its PR:\n%s", &out)
				}
				return
			}
			// A closed child no longer defers an unlabeled issue whose PR is open.
			if err != nil {
				t.Fatalf("resume PR: %v\n%s", err, &out)
			}
			for _, want := range []string{
				"existing PR https://github.com/owner/repo/pull/302",
				"built-in draft prompt",
			} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("missing %q in:\n%s", want, &out)
				}
			}
			if strings.Contains(out.String(), "Issue #300 deferred") {
				t.Fatalf("closed child deferred an open PR:\n%s", &out)
			}
		})
	}
}

func TestIssueLoopTrackingDryRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const gh = `#!/bin/sh
case "$1 $2" in
  'repo view') printf '%s' '{"id":"repo","url":"https://github.com/owner/repo","defaultBranchRef":{"name":"main"}}' ;;
  'api graphql')
    n=${10#issue=}
    case "$n" in
      124) fields='"state":"CLOSED","timelineItems":{"nodes":[{"closer":{"number":148,"state":"MERGED","baseRepository":{"id":"repo"}}}]}' ;;
      136) fields='"state":"OPEN","subIssues":{"totalCount":4}' ;;
      137) fields='"state":"OPEN","labels":{"nodes":[{"name":"Tracking"}]}' ;;
      138) fields='"state":"CLOSED","labels":{"nodes":[{"name":"tracking"}]}' ;;
      130) fields='"state":"OPEN"' ;;
      131) fields='"state":"OPEN"' ;;
      *) exit 2 ;;
    esac
    printf '{"data":{"node":{"issue":{"number":%s,"url":"https://github.com/owner/repo/issues/%s",%s}}}}' "$n" "$n" "$fields" ;;
  'api --hostname')
    case "$5" in
      */136/sub_issues\?*) printf '%s\n' '[{"state":"closed","html_url":"https://github.com/owner/repo/issues/139"}]' '[{"state":"open","html_url":"https://github.com/owner/repo/issues/140"}]' ;;
      */136/dependencies/blocked_by\?*) printf '%s' '[{"state":"open","html_url":"https://github.com/other/repo/issues/140"}]' ;;
      */137/dependencies/blocked_by\?*) printf '%s' '[]' ;;
      */130/dependencies/blocked_by\?*) printf '%s' '[]' ;;
      */131/dependencies/blocked_by\?*) printf '%s' '[{"state":"open","html_url":"https://github.com/owner/repo/issues/141"}]' ;;
      *) exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	command := newIssueLoopCommand()
	command.SetArgs([]string{"124", "136", "137", "138", "130", "131", "--repo", "owner/repo", "--draft-agent", "claude", "--ready-agent", "codex", "--tracking", "defer", "--dry-run"})
	var out bytes.Buffer
	command.SetOut(&out)
	err := command.Execute()
	var batch deferredIssueBatch
	if !errors.As(err, &batch) || batch.Error() != "issues deferred: #136, #137, #131; run them again once their remaining work is finished" {
		t.Fatalf("unexpected batch result: %v\n%s", err, &out)
	}
	for _, want := range []string{
		"Issue #124 was resolved by merged PR #148",
		"Tracking issue #136 deferred: open sub-issues: https://github.com/owner/repo/issues/140; open blocking issues: https://github.com/other/repo/issues/140",
		"Tracking issue #137 deferred: review the tracking issue's acceptance criteria",
		"Tracking issue #138 is closed; skipping",
		"Would implement issue #130",
		"Issue #131 deferred: open blocking issues: https://github.com/owner/repo/issues/141",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, &out)
		}
	}
	if strings.Contains(out.String(), "Would implement issue #136") || strings.Contains(out.String(), "Would implement issue #131") || strings.Contains(out.String(), "/issues/139") {
		t.Fatalf("unexpected tracking issue action:\n%s", &out)
	}
}

func TestIssueLoopCurrentCheckoutRejectsUnsafeWorktree(t *testing.T) {
	dir := initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "repo"))
	useManagedPRWorkingDirectory(t, dir)
	checkoutGit(t, dir, "remote", "add", "origin", "git@github.com:owner/repo.git")
	loop := issueLoop{repo: issueLoopRepository{host: "github.com", path: "owner/repo"}}
	agent := &managedPRAgents{}
	if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loop.prepareCheckout(context.Background(), agent, 12); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("dirty checkout error = %v", err)
	}
	checkoutGit(t, dir, "remote", "set-url", "--push", "origin", "https://github.com/owner/other.git")
	if err := loop.prepareCheckout(context.Background(), agent, 12); err == nil || !strings.Contains(err.Error(), "must both point to github.com/owner/repo") {
		t.Fatalf("wrong origin error = %v", err)
	}
	if branch := checkoutGit(t, dir, "branch", "--show-current"); branch != "main" {
		t.Fatalf("checkout changed to %q", branch)
	}
}

func TestIssueLoopPrepareExistingBranch(t *testing.T) {
	for _, mode := range []string{"local ahead", "remote ahead", "diverged"} {
		t.Run(mode, func(t *testing.T) {
			dir := initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "repo"))
			branch := issueLoopBranch(12)
			base := checkoutGit(t, dir, "rev-parse", "HEAD")
			commit := func(message string) string {
				checkoutGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid",
					"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", message)
				return checkoutGit(t, dir, "rev-parse", "HEAD")
			}
			checkoutGit(t, dir, "switch", "-c", branch)
			local := base
			if mode != "remote ahead" {
				local = commit("local work")
			}
			checkoutGit(t, dir, "switch", "main")
			remote := base
			if mode != "local ahead" {
				remote = commit("remote work")
			}
			checkoutGit(t, dir, "update-ref", "refs/remotes/origin/"+branch, remote)
			checkoutGit(t, dir, "update-ref", "refs/remotes/origin/main", base)
			loop := issueLoop{repo: issueLoopRepository{Default: struct{ Name string }{"main"}}}
			err := loop.prepareBranch(context.Background(), &managedPRAgents{checkout: dir}, 12)
			wantBranch, wantHead := branch, local
			switch mode {
			case "diverged":
				if err == nil || !strings.Contains(err.Error(), "has diverged") {
					t.Fatalf("diverged branch error = %v", err)
				}
				wantBranch, wantHead = "main", remote
			case "remote ahead":
				wantHead = remote
			}
			if mode != "diverged" && err != nil {
				t.Fatal(err)
			}
			if got := checkoutGit(t, dir, "branch", "--show-current"); got != wantBranch {
				t.Errorf("branch = %q, want %q", got, wantBranch)
			}
			if got := checkoutGit(t, dir, "rev-parse", "HEAD"); got != wantHead {
				t.Errorf("HEAD = %q, want %q", got, wantHead)
			}
		})
	}
}

// A redispatch of a branch that holds no work of its own follows the default
// branch, so a prerequisite merged after the first attempt is present. Work
// already committed stays where it is.
func TestIssueLoopPrepareBranchFollowsMergedPrerequisite(t *testing.T) {
	for _, tc := range []struct {
		name         string
		commit, push bool
	}{
		{name: "no work"},
		{name: "pushed without work", push: true},
		{name: "unique work", commit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			origin := filepath.Join(root, "origin.git")
			checkoutGit(t, root, "init", "--bare", "-q", "-b", "main", origin)
			dir := initPRCheckoutRepository(t, filepath.Join(root, "repo"))
			git := func(args ...string) string {
				return checkoutGit(t, dir, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
			}
			git("remote", "add", "origin", origin)
			git("push", "-q", "origin", "main")
			git("fetch", "-q", "origin")
			loop := issueLoop{repo: issueLoopRepository{Default: struct{ Name string }{"main"}}}
			agent := &managedPRAgents{checkout: dir}
			if err := loop.prepareBranch(context.Background(), agent, 12); err != nil {
				t.Fatal(err)
			}
			if tc.commit {
				git("commit", "--allow-empty", "-qm", "issue work")
			}
			if tc.push {
				git("push", "-q", "origin", "HEAD:refs/heads/"+issueLoopBranch(12))
				git("fetch", "-q", "origin")
			}
			work := git("rev-parse", "HEAD")
			// A prerequisite merges into the default branch while the Issue waits.
			git("switch", "-q", "main")
			if err := os.WriteFile(filepath.Join(dir, "prerequisite.txt"), []byte("merged\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			git("add", "prerequisite.txt")
			git("commit", "-qm", "prerequisite work")
			merged := git("rev-parse", "HEAD")
			git("push", "-q", "origin", "main")
			git("fetch", "-q", "origin")
			if err := loop.prepareBranch(context.Background(), agent, 12); err != nil {
				t.Fatal(err)
			}
			if got := git("branch", "--show-current"); got != issueLoopBranch(12) {
				t.Errorf("branch = %q, want %q", got, issueLoopBranch(12))
			}
			want := merged
			if tc.commit {
				want = work
			}
			if got := git("rev-parse", "HEAD"); got != want {
				t.Errorf("HEAD = %s, want %s", got, want)
			}
			_, err := os.Stat(filepath.Join(dir, "prerequisite.txt"))
			if tc.commit && err == nil {
				t.Error("redispatch moved a branch that holds committed work")
			}
			if !tc.commit && err != nil {
				t.Errorf("redispatch lacks the merged prerequisite: %v", err)
			}
		})
	}
}

func TestIssueLoopPrepareRemoteBranchInSingleBranchClone(t *testing.T) {
	root := t.TempDir()
	upstream := initPRCheckoutRepository(t, filepath.Join(root, "upstream"))
	branch := issueLoopBranch(12)
	checkoutGit(t, upstream, "switch", "-qc", branch)
	checkoutGit(t, upstream, "-c", "user.name=Test", "-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "issue work")
	remote := checkoutGit(t, upstream, "rev-parse", "HEAD")
	checkoutGit(t, upstream, "switch", "-q", "main")
	dir := filepath.Join(root, "clone")
	checkoutGit(t, root, "clone", "-q", "--single-branch", "--branch", "main", upstream, dir)
	// Mirror prepareCheckout's explicit refresh, which bypasses origin.fetch.
	checkoutGit(t, dir, "fetch", "--prune", "--no-tags", "--no-prune-tags", "--refmap=", "origin",
		"+refs/heads/tmux-ai/issue-*:refs/remotes/origin/tmux-ai/issue-*")
	if fetch := checkoutGit(t, dir, "config", "--get-all", "remote.origin.fetch"); strings.Contains(fetch, branch) || strings.Contains(fetch, "*") {
		t.Fatalf("origin.fetch unexpectedly maps the issue branch: %q", fetch)
	}
	loop := issueLoop{repo: issueLoopRepository{Default: struct{ Name string }{"main"}}}
	if err := loop.prepareBranch(context.Background(), &managedPRAgents{checkout: dir}, 12); err != nil {
		t.Fatal(err)
	}
	if got := checkoutGit(t, dir, "branch", "--show-current"); got != branch {
		t.Errorf("branch = %q, want %q", got, branch)
	}
	if got := checkoutGit(t, dir, "rev-parse", "HEAD"); got != remote {
		t.Errorf("HEAD = %q, want %q", got, remote)
	}
	if got := checkoutGit(t, dir, "config", "branch."+branch+".remote"); got != "origin" {
		t.Errorf("upstream remote = %q, want origin", got)
	}
	if got := checkoutGit(t, dir, "config", "branch."+branch+".merge"); got != "refs/heads/"+branch {
		t.Errorf("upstream merge = %q, want refs/heads/%s", got, branch)
	}
}

func TestLiveIssueLoop(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to run live issue loop tests")
	}
	for _, mode := range []string{"success", "success-reopened", "stop-handoff", "stop-merged", "success-plan", "success-invalid-plan", "linked-during-plan", "agent-blocker", "success-existing-session", "success-current", "success-deferred", "unlink-during-draft", "merged-without-closing"} {
		t.Run(mode, func(t *testing.T) { testLiveIssueLoop(t, mode) })
	}
}

func testLiveIssueLoop(t *testing.T, mode string) {
	t.Helper()
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("ISSUE_TEST_TMUX", realTmux)
	socketDir, err := os.MkdirTemp("", "issue-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(socketDir); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("ISSUE_TEST_SOCKET", filepath.Join(socketDir, "tmux"))
	t.Setenv("ISSUE_TEST_DIR", dir)
	t.Setenv("ISSUE_TEST_MODE", mode)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	source := initPRCheckoutRepository(t, filepath.Join(dir, "source"))
	if mode == "success" || mode == "agent-blocker" {
		addProjectGuidance(t, source, mode == "agent-blocker")
	}
	if strings.HasPrefix(mode, "stop-") {
		checkoutGit(t, source, "branch", "tmux-ai/issue-15")
		checkoutGit(t, source, "update-ref", "refs/pull/41/head", "HEAD")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "git-config"))
	checkoutGit(t, source, "config", "--global", "url."+source+".insteadOf", "https://github.com/owner/repo")
	write := func(name, contents string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("tmux", `#!/bin/sh
exec "$ISSUE_TEST_TMUX" -S "$ISSUE_TEST_SOCKET" -f /dev/null "$@"
`)
	if mode == "success-current" {
		repo := filepath.Join(dir, "current")
		checkoutGit(t, dir, "clone", "-q", source, repo)
		checkoutGit(t, repo, "update-ref", "refs/remotes/origin/unrelated", "HEAD")
		useManagedPRWorkingDirectory(t, repo)
		t.Setenv("ISSUE_TEST_GIT", realGit)
		write("git", `#!/bin/sh
if [ "$1 $2" = 'remote get-url' ]; then
    printf '%s\n' 'https://github.com/owner/repo.git'
else
    exec "$ISSUE_TEST_GIT" "$@"
fi
`)
	}
	prTarget, err := prSessionIdentity("https://github.com/owner/repo/pull/40", 40)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ISSUE_TEST_PR_SESSION", prTarget.name)
	t.Setenv("ISSUE_TEST_REPO_HASH", prTarget.hash)
	t.Cleanup(func() {
		_, _ = tmux.NewExecutor().Exec("kill-server")
	})
	write("gh", `#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys
root = pathlib.Path(os.environ["ISSUE_TEST_DIR"])
mode = os.environ["ISSUE_TEST_MODE"]
repo = "https://github.com/owner/repo"
args = sys.argv[1:]
action = args[:2]
def read_state():
    path = root / "pr-state"
    return path.read_text() if path.exists() else ""
def pr(number, issue, state="OPEN"):
    return dict(number=number, url=f"{repo}/pull/{number}", state=state, isDraft=state == "OPEN",
                baseRefName="main", headRefName=f"tmux-ai/issue-{issue}",
                baseRepository=dict(id="repo"), headRepository=dict(id="repo"),
                closingIssuesReferences=dict(totalCount=1, nodes=[dict(number=issue, repository=dict(id="repo"))]))
if action == ["repo", "view"]:
    print(json.dumps(dict(id="repo", url=repo, defaultBranchRef=dict(name="main"))))
elif action == ["repo", "clone"]:
    assert args[2] == repo
    subprocess.run(["git", "clone", "-q", root / "source", args[3]], check=True)
elif action == ["api", "graphql"]:
    n = int(next(arg.split("=")[1] for arg in args if arg.startswith("issue=")))
    assert n in (12, 15, 136)
    issue = dict(number=n, url=f"{repo}/issues/{n}", state="OPEN")
    if mode == "linked-during-plan" and (root / "sa-report").exists():
        issue["closedByPullRequestsReferences"] = dict(totalCount=1, nodes=[pr(40, 12)])
    if mode in ("success-plan", "success-invalid-plan", "linked-during-plan"):
        issue["title"] = "Repair state machine"
    if n == 136:
        assert mode == "success-deferred" and (root / "first-closure-verified").exists()
        issue["subIssues"] = dict(totalCount=1)
    elif n == 15:
        (root / "second-issue-queried").touch()
        if mode == "agent-blocker":
            assert (root / "labeled").exists()
            assert not pathlib.Path((root / "draft-task").read_text()).exists()
            issue.update(state="CLOSED", timelineItems=dict(nodes=[dict(closer=pr(41, 15, "MERGED"))]))
            print(json.dumps(dict(data=dict(node=dict(issue=issue)))))
            sys.exit(0)
        assert (root / "merge-confirmed").exists(), "queried next issue before first PR merged"
        # An issue left open after its merge only earns a warning.
        assert mode == "merged-without-closing" or (root / "first-closure-verified").exists(), "queried next issue before first Issue closure"
        if (root / "second-merge-confirmed").exists():
            issue.update(state="CLOSED", timelineItems=dict(nodes=[dict(closer=pr(41, 15, "MERGED"))]))
        else:
            issue["closedByPullRequestsReferences"] = dict(totalCount=1, nodes=[pr(41, 15)])
    elif read_state() == "merged":
        if mode != "merged-without-closing":
            if not (root / "merge-saw-open-issue").exists():
                (root / "merge-saw-open-issue").touch()
            elif not (root / "merge-saw-missing-closer").exists():
                (root / "merge-saw-missing-closer").touch()
                issue.update(state="CLOSED", timelineItems=dict(nodes=[]))
            else:
                closer = dict(__typename="Commit", associatedPullRequests=dict(totalCount=1, nodes=[pr(40, 12, "MERGED")]))
                issue.update(state="CLOSED", timelineItems=dict(nodes=[dict(closer=closer)]))
                (root / "first-closure-verified").touch()
    elif read_state() in ("draft", "ready", "queued"):
        if read_state() != "ready" or mode != "unlink-during-draft":
            issue["closedByPullRequestsReferences"] = dict(totalCount=1, nodes=[pr(40, 12)])
        (root / "draft-observed").touch()
    node = dict(issue=issue)
    if mode == "success-reopened":
        query = next(arg for arg in args if arg.startswith("query="))
        assert "REOPENED_EVENT" in query and "reopenedAt: createdAt" in query and "mergedAt" in query
        if issue["state"] == "OPEN":
            issue["timelineItems"] = dict(nodes=[dict(reopenedAt="2026-12-28T13:51:00Z")])
        old = dict(pr(38 if n == 12 else 39, n, "MERGED"), mergedAt="2026-12-28T07:18:00Z")
        links = issue.setdefault("closedByPullRequestsReferences", dict(totalCount=0, nodes=[]))
        links["nodes"].append(old)
        links["totalCount"] += 1
        node["pullRequests"] = links
    print(json.dumps(dict(data=dict(node=node))))
elif action == ["api", "--hostname"]:
    if args[3] == "--paginate" and args[4] in [f"repos/owner/repo/issues/{n}/dependencies/blocked_by?per_page=100" for n in (12, 15)]:
        print("[]")
        sys.exit(0)
    if mode == "agent-blocker":
        assert args[3] == "graphql"
        head = subprocess.check_output(["git", "-C", root / "source", "rev-parse", "tmux-ai/issue-12"], text=True).strip()
        print(json.dumps(dict(data=dict(resource=dict(number=40, state="OPEN", isDraft=True, isInMergeQueue=False, labels=dict(nodes=[]), headRefOid=head,
            baseRef=dict(target=dict(oid="b"*40)), draftTransitions=dict(nodes=[]), timelineItems=dict(nodes=[]))))))
        sys.exit(0)
    assert mode == "success-deferred" and args[3] == "--paginate"
    if args[4] == "repos/owner/repo/issues/136/sub_issues?per_page=100":
        print(json.dumps([dict(state="open", html_url=f"{repo}/issues/140")]))
    else:
        assert args[4] == "repos/owner/repo/issues/136/dependencies/blocked_by?per_page=100"
        print("[]")
elif action == ["pr", "view"] and mode == "linked-during-plan":
    assert args[2] == "40"
    print(json.dumps(dict(labels=[dict(name="needs-human")])))
elif action == ["pr", "view"] and args[2] == repo + "/pull/41":
    head = subprocess.check_output(["git", "-C", root / "source", "rev-parse", "refs/heads/tmux-ai/issue-15"], text=True).strip()
    print(json.dumps(dict(headRefOid=head, headRefName="tmux-ai/issue-15", headRepository=dict(name="repo"), headRepositoryOwner=dict(login="owner"))))
elif action == ["pr", "view"] and args[2] == repo + "/pull/40":
    head = subprocess.check_output(["git", "-C", root / "source", "rev-parse", "refs/heads/tmux-ai/issue-12"], text=True).strip()
    if args[-1] == "headRefOid":
        print(json.dumps(dict(headRefOid=head)))
    else:
        assert args[-1] == "headRefOid,headRefName,headRepository,headRepositoryOwner"
        print(json.dumps(dict(headRefOid=head, headRefName="tmux-ai/issue-12", headRepository=dict(name="repo"), headRepositoryOwner=dict(login="owner"))))
elif action == ["pr", "view"]:
    number = int(args[2])
    if number == 41:
        assert (root / "merge-confirmed").exists()
        if mode.startswith("stop-") and not (root / "second-ready").exists():
            print(json.dumps(dict(number=41, url=repo+"/pull/41", headRefName="tmux-ai/issue-15", state="OPEN", isDraft=False, labels=[])))
        else:
            print(json.dumps(dict(number=41, state="MERGED")))
            (root / "second-merge-confirmed").touch()
    else:
        assert number == 40 and (root / "issue-agent-finished").exists(), "PR phase began before issue agent finished"
        fields = args[-1]
        if fields == "number,url,headRefName":
            print(json.dumps(pr(40, 12)))
        else:
            state = read_state()
            print(json.dumps(dict(number=40, state="MERGED" if state == "merged" else "OPEN",
                                  isDraft=state == "draft", labels=[dict(name="merge-queue")] if state == "queued" else [])))
            if state == "queued":
                next_state = root / "next-state"
                next_state.write_text("merged")
                next_state.replace(root / "pr-state")
            if state == "merged":
                (root / "merge-confirmed").touch()
elif action == ["pr", "comment"]:
    assert args[2] == "40" and "cannot push" in args[4]
    (root / "commented").touch()
elif action == ["pr", "edit"]:
    assert (root / "commented").exists() and args[2:5] == ["40", "--add-label", "needs-human"]
    (root / "labeled").touch()
elif action == ["pr", "checkout"]:
    assert args[2] == repo + "/pull/40"
    subprocess.run(["git", "switch", "tmux-ai/issue-12"], check=True)
else:
    raise AssertionError(args)
`)
	agent := write("agent", `#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys, time
root = pathlib.Path(sys.argv[1])
role = sys.argv[2]
import inspect
`+validationExample+`
mode = os.environ["ISSUE_TEST_MODE"]
current = (root / "current").resolve()
if mode == "success-current":
    assert pathlib.Path.cwd() == current, pathlib.Path.cwd()
else:
    assert (root / "cache").resolve() in pathlib.Path.cwd().parents, pathlib.Path.cwd()
prompt = input("> ")
branch = subprocess.check_output(["git", "branch", "--show-current"], text=True).strip()
if mode.startswith("stop-") and branch.startswith("tmux-ai/pr-41-"):
    assert role == "ready" and prompt == "/ready 41", prompt
    (root / "second-ready").touch(exist_ok=False)
    input("> ")
    sys.exit(0)
if role in ("sa", "issue") or mode == "success-current":
    assert branch == "tmux-ai/issue-12", branch
else:
    assert branch.startswith("tmux-ai/pr-40-"), branch
def set_state(state):
    tmp = root / "agent-state"
    tmp.write_text(state)
    tmp.replace(root / "pr-state")
def record_session(label):
    session = subprocess.check_output(["tmux", "display-message", "-p", "-t",
                                       os.environ["TMUX_PANE"], "#{session_id}"], text=True)
    (root / (label + "-session")).write_text(session)
if role == "sa":
    task = pathlib.Path(json.loads(prompt.split("task at ", 1)[1].split(" and follow", 1)[0])).read_text()
    assert "read-only software architect" in task and "issues/12" in task, task
    receipt = pathlib.Path(json.loads(task.split("create the empty directory ", 1)[1].split(" to confirm receipt", 1)[0]))
    receipt.mkdir()
    report = pathlib.Path(json.loads(task.split("write only the report to ", 1)[1].split(" as JSON", 1)[0]))
    (root / "sa-report").write_text(str(report))
    tmp = report.with_suffix(".tmp")
    tmp.write_text(json.dumps(dict(issue=15 if mode == "success-invalid-plan" else 12, behavior="resume", owner="dispatcher",
        invariants="once", plan="record before sending", validation="simulate crash", non_goals="new UI")))
    tmp.replace(report)
elif role == "issue":
    if mode == "success-reopened":
        with (root / "issue-dispatches").open("a") as log:
            print(branch, file=log)
    record_session("issue-before")
    task = pathlib.Path(json.loads(prompt.split("task at ", 1)[1].split(" and follow", 1)[0])).read_text()
    assert "https://github.com/owner/repo/issues/12" in task and "Closes #12" in task
    assert "what the PR does not do and its known limitations" in task, task
    assert "Skill or workflow for your assigned stage" in task and "stop where this task says to stop" in task
    assert "Leave it in Draft" in task and "Do not close the issue, mark the PR ready, merge it" in task
    if mode in ("success", "agent-blocker"):
        assert pathlib.Path("AGENTS.md").exists()
        assert pathlib.Path("stages.md").exists() == (mode == "agent-blocker")
    if mode in ("success-plan", "success-invalid-plan"):
        assert not pathlib.Path((root / "sa-report").read_text()).parent.exists()
        assert "tmux-ai-review-" not in subprocess.check_output(["tmux", "list-sessions", "-F", "#{session_name}"], text=True)
        assert ("Optional SA plan" in task) == (mode == "success-plan"), task
        assert ("record before sending" in task) == (mode == "success-plan"), task
    receipt = pathlib.Path(json.loads(task.split("create the empty directory ", 1)[1].split(" to confirm receipt", 1)[0]))
    receipt.mkdir()
    pathlib.Path("tracked.txt").write_text("issue 12 fix\n")
    subprocess.run(["git", "add", "tracked.txt"], check=True)
    subprocess.run(["git", "-c", "user.name=Test", "-c", "user.email=test@example.invalid",
                    "-c", "commit.gpgsign=false", "commit", "-qm", "fix issue 12"], check=True)
    subprocess.run(["git", "push", "-u", "origin", branch, "HEAD:refs/pull/40/head"], check=True)
    pr_session = os.environ["ISSUE_TEST_PR_SESSION"]
    if mode == "success-existing-session":
        existing = subprocess.check_output(["tmux", "new-session", "-d", "-s", pr_session,
                                            "-P", "-F", "#{session_id}", "sleep", "30"], text=True)
        subprocess.run(["tmux", "set-environment", "-t", existing.strip(), "TMUX_AI_REPO_HASH",
                        os.environ["ISSUE_TEST_REPO_HASH"]], check=True)
        (root / "existing-pr-session").write_text(existing)
    print("working (esc to interrupt)")
    set_state("draft")
    deadline = time.monotonic() + 8
    while not (root / "draft-observed").exists():
        assert time.monotonic() < deadline
        time.sleep(0.02)
    while True:
        session = subprocess.check_output(["tmux", "display-message", "-p", "-t",
                                           os.environ["TMUX_PANE"], "#{session_name}"], text=True)
        if session.strip() == pr_session:
            break
        assert time.monotonic() < deadline
        time.sleep(0.02)
    assert subprocess.check_output(["tmux", "list-sessions", "-F", "#{session_name}"], text=True).strip() == pr_session
    if mode == "agent-blocker":
        assert "before returning from the Issue task" in task
        assert "validation.json" in task and "Never include credentials, raw commands or output" in task
        head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
        (root / "issue-task").write_text(str(receipt.parent))
        assert inspect.getsource(record) in task
        check = ["git", "diff", "--check"]
        result = subprocess.run(check)
        record(receipt.parent / "prompt.txt", head, "b"*40, True, " ".join(check), "cmd SECRET", "linux", 17, result.returncode)
    record_session(role)
    subprocess.run(["clear"], check=True)
    (root / "issue-agent-finished").touch(exist_ok=False)
elif role == "draft" and mode == "agent-blocker":
    task = pathlib.Path(json.loads(prompt.split("task at ", 1)[1].split(" and follow", 1)[0])).parent
    # Recorded Draft tasks are published only after Enter is confirmed.
    deadline = time.monotonic() + 5
    while not (task / "prompt.txt").exists():
        assert time.monotonic() < deadline
        time.sleep(0.01)
    body = (task / "prompt.txt").read_text()
    assert "Skill or workflow for your assigned stage" in body and "Keep the PR in Draft" in body
    # Preserve the real handoff for replay after the blocker retires it.
    active = next((root / "state").rglob("active-draft.json"))
    (root / "snapshot").write_bytes(active.read_bytes())
    (root / "draft-task").write_text(str(task))
    (task / "received").mkdir()
    head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    (task / "blocker.json").write_text(json.dumps(dict(pr=40, head_sha=head, reason="cannot push")))
elif role == "draft":
    assert prompt == "/draft 40", prompt
    record_session(role)
    set_state("ready")
elif role == "ready":
    assert prompt == "/ready 40", prompt
    record_session(role)
    (root / "ready-prompt-received").touch()
    set_state("merged" if mode.startswith("stop-") or mode == "success-reopened" else "queued")
else:
    raise AssertionError(role)
input("> ")
`)
	args := []string{"12", "15", "--repo", "owner/repo", "--issue-agent", shellQuote(agent) + " " + shellQuote(dir) + " issue",
		"--draft-agent", shellQuote(agent) + " " + shellQuote(dir) + " draft",
		"--ready-agent", shellQuote(agent) + " " + shellQuote(dir) + " ready", "--stable-polls", "1", "--poll-interval", "70ms", "--submit-delay", "40ms", "--phase-timeout", "10s"}
	if mode == "linked-during-plan" {
		args = append(args[:1], args[2:]...)
	}
	if mode == "success-plan" || mode == "success-invalid-plan" || mode == "linked-during-plan" {
		args = append(args, "--sa-agent", shellQuote(agent)+" "+shellQuote(dir)+" sa")
	}
	if mode != "agent-blocker" {
		args = append(args, "--draft-command", "/draft {pr}", "--ready-command", "/ready {pr}")
	}
	if mode != "success-current" {
		args = append(args, "--isolated-checkout")
	}
	if mode == "success-deferred" {
		args = append([]string{"12", "136"}, args[1:]...)
		args = append(args, "--tracking", "defer")
	}
	timeout := 20 * time.Second
	if mode == "merged-without-closing" {
		// The open issue is rechecked for issueMergeVerificationTimeout first.
		timeout += issueMergeVerificationTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := newIssueLoopCommand()
	command.SetContext(ctx)
	command.SetArgs(args)
	if strings.HasPrefix(mode, "stop-") {
		trigger := "Verified Draft PR"
		remaining := "12 15"
		rerun := args
		if mode == "stop-merged" {
			trigger = "merged; stopped"
			remaining = "15"
			rerun = args[1:]
		}
		interrupted := &interruptOutput{trigger: trigger}
		command.SetOut(interrupted)
		if err := command.Execute(); err != nil || !strings.Contains(interrupted.String(), "Rerun: tmux-ai issue-loop "+remaining+" --") || strings.Contains(interrupted.String(), "--observe") {
			t.Fatalf("stop: %v\n%s", err, interrupted.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "issue-agent-finished")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"second-issue-queried", "second-ready", "second-merge-confirmed"} {
			if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("unexpected %s", name)
			}
		}
		if mode == "stop-handoff" && strings.Contains(interrupted.String(), "/draft 40") {
			t.Fatal(interrupted.String())
		}
		next := newIssueLoopCommand()
		next.SetArgs(rerun)
		var resumed bytes.Buffer
		next.SetOut(&resumed)
		if err := next.ExecuteContext(ctx); err != nil || strings.Count(resumed.String(), "/ready 41") != 1 || strings.Contains(resumed.String(), "Waiting for a Draft PR for issue") {
			t.Fatalf("resume: %v\n%s", err, &resumed)
		}
		return
	}
	var out bytes.Buffer
	command.SetOut(&out)
	err = command.Execute()
	if mode == "linked-during-plan" {
		if err != nil || !strings.Contains(out.String(), "PR #40 carries label") || strings.Contains(out.String(), "issue agent ") {
			t.Fatalf("expected to resume the new PR without implementing: %v\n%s", err, &out)
		}
		return
	}
	if mode == "success-deferred" {
		var batch deferredIssueBatch
		if !errors.As(err, &batch) || len(batch) != 1 || batch[0] != 136 ||
			!strings.Contains(out.String(), "Tracking issue #136 deferred: open sub-issues: "+"https://github.com/owner/repo/issues/140") {
			t.Fatalf("expected tracking issue deferral: %v\n%s", err, &out)
		}
		err = nil
	}
	if mode == "agent-blocker" {
		if err != nil || !strings.Contains(out.String(), "Issue #12 -> PR #40 left to a person") ||
			!strings.Contains(out.String(), "Issue #15 was resolved by merged PR #41") {
			t.Fatalf("expected a labeled blocker followed by Issue #15: %v\n%s", err, &out)
		}
		gate, err := newDraftReadyGate("https://github.com/owner/repo/pull/40", 40)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := os.ReadFile(filepath.Join(dir, "snapshot"))
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicReplaceFile(filepath.Join(gate.dir, "active-draft.json"), snapshot); err != nil {
			t.Fatal(err)
		}
		checkValidationHandoff(t, filepath.Join(dir, "issue-task"), "40", "issue_dispatch", 17, 0)
		return
	}
	if !strings.HasPrefix(mode, "success") && mode != "merged-without-closing" {
		want := "could not verify OPEN PR #40 for issue #12"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q, got %v\n%s", want, err, &out)
		}
		if _, err := os.Stat(filepath.Join(dir, "second-issue-queried")); !os.IsNotExist(err) {
			t.Fatalf("next issue was queried after the link failed: %v", err)
		}
		if mode == "unlink-during-draft" {
			if _, err := os.Stat(filepath.Join(dir, "ready-prompt-received")); !os.IsNotExist(err) {
				t.Fatalf("the Ready prompt was delivered after the link failed: %v", err)
			}
		}
		return
	}
	if err != nil {
		ex := tmux.NewExecutor()
		panes, _ := ex.Exec("list-panes", "-a", "-F", "#{pane_id}")
		for _, pane := range strings.Fields(panes) {
			screen, _ := ex.Exec("capture-pane", "-p", "-t", pane)
			t.Logf("%s:\n%s", pane, screen)
		}
		t.Fatalf("issue loop: %v\n%s", err, &out)
	}
	wantSessionFile := "issue-before-session"
	if mode == "success-existing-session" {
		wantSessionFile = "existing-pr-session"
	}
	wantSession, err := os.ReadFile(filepath.Join(dir, wantSessionFile))
	if err != nil || !strings.HasPrefix(string(wantSession), "$") {
		t.Fatalf("%s = %q, %v", wantSessionFile, wantSession, err)
	}
	for _, role := range []string{"issue", "draft", "ready"} {
		session, err := os.ReadFile(filepath.Join(dir, role+"-session"))
		if err != nil || !bytes.Equal(session, wantSession) {
			t.Fatalf("%s tmux session = %q, want %q, err = %v", role, session, wantSession, err)
		}
	}
	if mode == "merged-without-closing" && !strings.Contains(out.String(), "Warning: PR #40 merged but issue #12 is OPEN") {
		t.Fatalf("an issue left open after its merge was not reported:\n%s", &out)
	}
	if mode == "success-reopened" {
		if !strings.Contains(out.String(), "Verified Draft PR https://github.com/owner/repo/pull/40 for issue #12") ||
			strings.Contains(out.String(), "Warning: issue #12") || strings.Contains(out.String(), "Warning: PR #40") {
			t.Fatalf("expected verified handoff and closure by PR #40:\n%s", &out)
		}
	} else if !strings.Contains(out.String(), "PR #40 is in the merge train") {
		t.Fatalf("missing merge train phase:\n%s", &out)
	}
	if !strings.Contains(out.String(), "Issue #15 -> existing PR https://github.com/owner/repo/pull/41") {
		t.Fatalf("missing next issue:\n%s", &out)
	}
	if head := checkoutGit(t, source, "log", "-1", "--format=%s", "tmux-ai/issue-12"); head != "fix issue 12" {
		t.Fatalf("issue branch commit = %q", head)
	}
	if mode == "success-current" {
		current := filepath.Join(dir, "current")
		if got := checkoutGit(t, current, "rev-parse", "refs/remotes/origin/unrelated"); got != checkoutGit(t, source, "rev-parse", "main") {
			t.Fatalf("unrelated origin ref changed to %q", got)
		}
	}
	if mode == "merged-without-closing" {
		// Issue #12 stays open here, so a restart would not skip it.
		return
	}
	if mode == "success-deferred" {
		return
	}
	command = newIssueLoopCommand()
	command.SetContext(ctx)
	command.SetArgs(args)
	out.Reset()
	command.SetOut(&out)
	if err := command.Execute(); err != nil || !strings.Contains(out.String(), "Issue #12 was resolved by merged PR #40; skipping") {
		t.Fatalf("issue loop restart: %v\n%s", err, &out)
	}
	if mode == "success-reopened" {
		dispatches, err := os.ReadFile(filepath.Join(dir, "issue-dispatches"))
		if err != nil || string(dispatches) != "tmux-ai/issue-12\n" || !strings.Contains(out.String(), "Issue #15 was resolved by merged PR #41; skipping") {
			t.Fatalf("issue dispatches = %q, err = %v, restart:\n%s", dispatches, err, &out)
		}
	}
}

// An issue whose PR carries the needs-human label is left to a person; the
// loop goes on with the next issue.
func TestIssueLoopSkipsPRLeftToAPerson(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const gh = `#!/bin/sh
case "$1 $2" in
  'repo view') printf '%s' '{"id":"repo","url":"https://github.com/owner/repo","defaultBranchRef":{"name":"main"}}' ;;
  'api graphql')
    case "${10}" in
      issue=12) printf '%s' '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN"}}}}' ;;
      issue=15) printf '%s' '{"data":{"node":{"issue":{"number":15,"url":"https://github.com/owner/repo/issues/15","state":"OPEN",
        "closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":40,"url":"https://github.com/owner/repo/pull/40","state":"OPEN",
        "baseRepository":{"id":"repo"},"closingIssuesReferences":{"totalCount":1,"nodes":[{"number":15,"repository":{"id":"repo"}}]}}]}}}}}' ;;
      *) exit 2 ;;
    esac ;;
  'api --hostname') printf '%s' '[]' ;;
  'pr view') printf '%s' '{"number":40,"state":"OPEN","isDraft":true,"labels":[{"name":"needs-human"}]}' ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		label   []string
		skipped bool
	}{
		{name: "the default label pauses the PR", skipped: true},
		{name: "an empty label disables the pause", label: []string{"--needs-human-label", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := newIssueLoopCommand()
			command.SetArgs(append([]string{"15", "12", "--repo", "owner/repo", "--draft-agent", "claude", "--ready-agent", "codex",
				"--dry-run", "--stable-polls", "1"}, tc.label...))
			var out bytes.Buffer
			command.SetOut(&out)
			if err := command.Execute(); err != nil {
				t.Fatalf("dry run: %v\n%s", err, &out)
			}
			first, second, ok := strings.Cut(out.String(), "[2/2] Issue #12")
			if !ok || !strings.Contains(second, "Would implement issue #12") {
				t.Fatalf("the loop did not go on with the next issue:\n%s", &out)
			}
			paused := strings.Contains(first, `PR #40 carries label "needs-human"`)
			planned := strings.Contains(first, "built-in draft prompt")
			if paused != tc.skipped || planned == tc.skipped {
				t.Fatalf("paused = %v, planned = %v, want skipped %v:\n%s", paused, planned, tc.skipped, &out)
			}
		})
	}
}

func newDraftWaitFixture(t *testing.T, gh string) (*issueLoop, *tmux.FakeExecutor, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DRAFT_WAIT_COUNT", filepath.Join(dir, "count"))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude"
	var out bytes.Buffer
	loop := &issueLoop{
		repo:         issueLoopRepository{ID: "repo", URL: "https://github.com/owner/repo", host: "github.com", path: "owner/repo"},
		out:          &out,
		queryTimeout: 200 * time.Millisecond,
		options:      prLoopOptions{PollInterval: time.Millisecond},
	}
	loop.repo.Default.Name = "main"
	return loop, ex, &out
}

// The first query hangs past its own deadline; the next one sees the Draft PR.
const draftWaitGH = `#!/bin/sh
n=$(cat "$DRAFT_WAIT_COUNT" 2>/dev/null || echo 0)
echo $((n + 1)) > "$DRAFT_WAIT_COUNT"
if [ "$n" -lt "$DRAFT_WAIT_HANG" ]; then exec sleep 5; fi
printf '%s' '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN",
  "closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":40,"url":"https://github.com/owner/repo/pull/40","state":"OPEN","isDraft":true,
  "baseRefName":"main","headRefName":"tmux-ai/issue-12","baseRepository":{"id":"repo"},"headRepository":{"id":"repo"},
  "closingIssuesReferences":{"totalCount":1,"nodes":[{"number":12,"repository":{"id":"repo"}}]}}]}}}}}'
`

func TestIssueLoopWaitForDraftPRRecoversAfterNetworkLoss(t *testing.T) {
	t.Setenv("DRAFT_WAIT_HANG", "1")
	gh := strings.Replace(draftWaitGH, "printf", `if [ "$n" = 4 ]; then
  echo '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN"}}}}'
  exit 0
fi
if [ "$n" -lt 6 ]; then
  echo 'Post "https://api.github.com/graphql": dial tcp 192.0.2.1:443: connect: no route to host' >&2
  exit 1
fi
printf`, 1)
	loop, ex, out := newDraftWaitFixture(t, gh)
	loop.options.PhaseTimeout = 3 * time.Second
	pr, err := loop.waitForDraftPR(context.Background(), 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocker"))
	if err != nil || pr.Number != 40 {
		t.Fatalf("pr = %+v, err = %v\n%s", pr, err, out)
	}
	for _, delay := range []string{"1ms", "2ms", "4ms", "8ms"} {
		if !strings.Contains(out.String(), "retrying in "+delay) {
			t.Fatalf("missing delay %s:\n%s", delay, out)
		}
	}
	if strings.Count(out.String(), "retrying in 1ms.") != 2 {
		t.Fatalf("successful query did not reset the delay:\n%s", out)
	}
	if len(ex.SendKeysCalls)+len(ex.SendLinesCalls)+len(ex.NewWindowCalls) != 0 {
		t.Fatal("retry must not dispatch another task")
	}
}

func TestIssueLoopWaitForDraftPRRetriesQueryTimeout(t *testing.T) {
	t.Setenv("DRAFT_WAIT_HANG", "1")
	loop, ex, out := newDraftWaitFixture(t, draftWaitGH)
	pr, err := loop.waitForDraftPR(context.Background(), 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocker"))
	if err != nil || pr.Number != 40 {
		t.Fatalf("pr = %+v, err = %v\n%s", pr, err, out)
	}
	if !strings.Contains(out.String(), "query GitHub issue #12 timed out after 200ms: context deadline exceeded; retrying") {
		t.Fatalf("retry was not reported:\n%s", out)
	}
}

func TestIssueLoopWaitForDraftPRRecoversAfterRepeatedQueryTimeouts(t *testing.T) {
	t.Setenv("DRAFT_WAIT_HANG", "3")
	loop, ex, out := newDraftWaitFixture(t, draftWaitGH)
	loop.options.PhaseTimeout = 3 * time.Second
	pr, err := loop.waitForDraftPR(context.Background(), 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocker"))
	if err != nil || pr.Number != 40 || strings.Count(out.String(), "retrying") != 3 {
		t.Fatalf("pr = %+v, err = %v\n%s", pr, err, out)
	}
}

func TestIssueLoopWaitForDraftPRRejectsPermanentErrors(t *testing.T) {
	for _, msg := range []string{"gh: Bad credentials (HTTP 401)", "gh: Resource not accessible by integration (HTTP 403)", "gh: Not Found (HTTP 404)", "unknown failure"} {
		t.Run(msg, func(t *testing.T) {
			t.Setenv("GH_TEST_ERROR", msg)
			loop, ex, out := newDraftWaitFixture(t, `#!/bin/sh
echo "$GH_TEST_ERROR" >&2
exit 1
`)
			loop.options.PhaseTimeout = time.Second
			_, err := loop.waitForDraftPR(context.Background(), 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocker"))
			if err == nil || !strings.Contains(err.Error(), msg) || strings.Contains(out.String(), "retrying") {
				t.Fatalf("err = %v\n%s", err, out)
			}
		})
	}
}

func TestIssueLoopWaitForDraftPRDeadlineDuringBackoff(t *testing.T) {
	loop, ex, out := newDraftWaitFixture(t, `#!/bin/sh
echo 'dial tcp: lookup api.github.com: i/o timeout' >&2
exit 1
`)
	loop.options.PollInterval = time.Minute
	loop.options.PhaseTimeout = 200 * time.Millisecond
	_, err := loop.waitForDraftPR(context.Background(), 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocker"))
	if !errors.Is(err, context.DeadlineExceeded) || strings.Count(out.String(), "retrying") != 1 {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

func TestIssueLoopWaitForDraftPRStopsOnPhaseDeadline(t *testing.T) {
	t.Setenv("DRAFT_WAIT_HANG", "99")
	loop, ex, _ := newDraftWaitFixture(t, draftWaitGH)
	loop.queryTimeout = 10 * time.Second
	loop.options.PhaseTimeout = 100 * time.Millisecond
	_, err := loop.waitForDraftPR(context.Background(), 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocker"))
	if err == nil || !strings.Contains(err.Error(), "phase deadline or cancellation") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

// While a pane waits for a person, the wait loop alerts once and still hands
// off as soon as GitHub shows the Draft PR.
func TestIssueLoopWaitForDraftPRAlertsForHumanInputAndStillHandsOff(t *testing.T) {
	t.Setenv("DRAFT_WAIT_HANG", "0")
	gh := `#!/bin/sh
n=$(cat "$DRAFT_WAIT_COUNT" 2>/dev/null || echo 0)
echo $((n + 1)) > "$DRAFT_WAIT_COUNT"
if [ "$n" -lt 3 ]; then
  printf '%s' '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN","closedByPullRequestsReferences":{"totalCount":0,"nodes":[]}}}}}'
  exit 0
fi
` + strings.TrimPrefix(draftWaitGH, "#!/bin/sh\nn=$(cat \"$DRAFT_WAIT_COUNT\" 2>/dev/null || echo 0)\necho $((n + 1)) > \"$DRAFT_WAIT_COUNT\"\nif [ \"$n\" -lt \"$DRAFT_WAIT_HANG\" ]; then exec sleep 5; fi\n")
	loop, ex, out := newDraftWaitFixture(t, gh)
	ex.Captures["%1"] = "Running tests\n│ Would you like to run the following command? │"
	pr, err := loop.waitForDraftPR(context.Background(), 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocker"))
	if err != nil || pr.Number != 40 {
		t.Fatalf("pr = %+v, err = %v\n%s", pr, err, out)
	}
	if got := out.String(); strings.Count(got, "Issue #12 pane %1 needs human input") != 1 || strings.Count(got, "\a") != 1 {
		t.Fatalf("want exactly one alert:\n%q", got)
	}
}

// A restart recomputes the Issue branch state from git. Each case is the
// workspace an interruption leaves behind: before/after commit, after push.
func TestIssueLoopResumeStateAfterInterruption(t *testing.T) {
	git := func(dir string, args ...string) string {
		t.Helper()
		return checkoutGit(t, dir, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	}
	for _, tc := range []struct {
		name                  string
		commit, push          bool
		wantAhead, wantUnpush int
		wantNote              []string
	}{
		{name: "before commit", wantNote: nil},
		{name: "after commit before push", commit: true, wantAhead: 1, wantUnpush: 1,
			wantNote: []string{"1 commit(s) ahead", "Nothing is pushed yet", "push without force and open the Draft PR"}},
		{name: "after push before PR", commit: true, push: true, wantAhead: 1,
			wantNote: []string{"origin has the same commit", "next step is to open the Draft PR"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			origin := filepath.Join(root, "origin.git")
			checkoutGit(t, root, "init", "--bare", "-q", "-b", "main", origin)
			dir := initPRCheckoutRepository(t, filepath.Join(root, "repo"))
			git(dir, "remote", "add", "origin", origin)
			git(dir, "push", "-q", "origin", "main")
			git(dir, "fetch", "-q", "origin")
			branch := issueLoopBranch(12)
			loop := issueLoop{repo: issueLoopRepository{Default: struct{ Name string }{"main"}}}
			agent := &managedPRAgents{checkout: dir}
			if err := loop.prepareBranch(context.Background(), agent, 12); err != nil {
				t.Fatal(err)
			}
			base := git(dir, "rev-parse", "HEAD")
			if tc.commit {
				git(dir, "commit", "--allow-empty", "-qm", "issue work")
			}
			if tc.push {
				git(dir, "push", "-q", "origin", branch)
				git(dir, "fetch", "-q", "origin")
			}
			head := git(dir, "rev-parse", "HEAD")
			// Restart twice: the state is derived, so both runs agree and nothing is rewritten.
			for run := 0; run < 2; run++ {
				if err := loop.prepareBranch(context.Background(), agent, 12); err != nil {
					t.Fatal(err)
				}
				got, err := loop.resumeState(context.Background(), agent, 12)
				if err != nil {
					t.Fatal(err)
				}
				if got.Head != head || got.Base != base || got.Ahead != tc.wantAhead || got.Unpushed != tc.wantUnpush {
					t.Fatalf("resume = %+v, want head %s base %s ahead %d unpushed %d", got, head, base, tc.wantAhead, tc.wantUnpush)
				}
				note := got.describe()
				if tc.wantNote == nil && note != "" {
					t.Fatalf("fresh branch note = %q", note)
				}
				for _, want := range tc.wantNote {
					if !strings.Contains(note, want) {
						t.Errorf("note %q lacks %q", note, want)
					}
				}
			}
			if tc.commit && git(dir, "rev-parse", "HEAD") != head {
				t.Errorf("restart moved HEAD")
			}
		})
	}
}

func TestIssueLoopResumeStateRejectsWrongBranch(t *testing.T) {
	dir := initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "repo"))
	checkoutGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	loop := issueLoop{repo: issueLoopRepository{Default: struct{ Name string }{"main"}}}
	_, err := loop.resumeState(context.Background(), &managedPRAgents{checkout: dir}, 12)
	if err == nil || !strings.Contains(err.Error(), "wrong branch") {
		t.Fatalf("wrong branch error = %v", err)
	}
}

func TestIssueLoopDirtyCheckoutReportsUnsavedChanges(t *testing.T) {
	dir := initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "repo"))
	useManagedPRWorkingDirectory(t, dir)
	checkoutGit(t, dir, "remote", "add", "origin", "git@github.com:owner/repo.git")
	if err := os.WriteFile(filepath.Join(dir, "unsaved.txt"), []byte("work"), 0o600); err != nil {
		t.Fatal(err)
	}
	loop := issueLoop{repo: issueLoopRepository{host: "github.com", path: "owner/repo"}}
	err := loop.prepareCheckout(context.Background(), &managedPRAgents{}, 12)
	if err == nil || !strings.Contains(err.Error(), "not saved to a commit") || !strings.Contains(err.Error(), "unsaved.txt") {
		t.Fatalf("dirty checkout error = %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "unsaved.txt")); err != nil || string(data) != "work" {
		t.Fatalf("unsaved file was changed: %q, %v", data, err)
	}
}

// A full isolated retry creates a new clone. Work an interrupted run left in an
// earlier retained clone must be reported with its location, not missed.
func TestIssueLoopIsolatedRetryReportsRetainedClone(t *testing.T) {
	ex := useIsolatedPRTestTmux(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is required")
	}
	root := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "git-config"))
	source := initPRCheckoutRepository(t, filepath.Join(root, "source"))
	origin := filepath.Join(root, "origin.git")
	checkoutGit(t, root, "clone", "-q", "--bare", source, origin)
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	// gh clones the local origin; git shows the GitHub URL a real clone has.
	for name, script := range map[string]string{
		"gh":  "#!/bin/sh\nexec " + shellQuote(realGit) + " clone -q " + shellQuote(origin) + " \"$4\"\n",
		"git": "#!/bin/sh\nif [ \"$1 $2\" = 'remote get-url' ]; then echo https://github.com/owner/repo.git; else exec " + shellQuote(realGit) + " \"$@\"; fi\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	loop := issueLoop{repo: issueLoopRepository{host: "github.com", path: "owner/repo", URL: "https://github.com/owner/repo", Default: struct{ Name string }{"main"}}}
	prepare := func() (*managedPRAgents, error) {
		agent := &managedPRAgents{executor: ex, out: io.Discard, options: prLoopOptions{IsolatedCheckout: true}}
		return agent, loop.prepareCheckout(context.Background(), agent, 12)
	}
	first, err := prepare()
	if err != nil {
		t.Fatal(err)
	}
	checkoutGit(t, first.checkout, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "issue work")
	head := checkoutGit(t, first.checkout, "rev-parse", "HEAD")
	// The run is interrupted before push; a retry must not dispatch as fresh work.
	retry, err := prepare()
	if err == nil || !strings.Contains(err.Error(), first.checkout) || !strings.Contains(err.Error(), "1 commit(s) that origin does not have") {
		t.Fatalf("retry error = %v, want the retained clone %s and its commit", err, first.checkout)
	}
	if _, statErr := os.Stat(retry.checkout); !os.IsNotExist(statErr) {
		t.Errorf("fresh clone %s was not removed: %v", retry.checkout, statErr)
	}
	if got := checkoutGit(t, first.checkout, "rev-parse", "HEAD"); got != head {
		t.Errorf("retained HEAD moved to %s, want %s", got, head)
	}
	// Uncommitted changes in the retained clone are reported as well.
	checkoutGit(t, first.checkout, "push", "-q", "origin", issueLoopBranch(12))
	unsaved := filepath.Join(first.checkout, "unsaved.txt")
	if err := os.WriteFile(unsaved, []byte("work"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepare(); err == nil || !strings.Contains(err.Error(), "uncommitted changes") || !strings.Contains(err.Error(), first.checkout) {
		t.Fatalf("dirty retained clone error = %v", err)
	}
	// With everything on origin the retry proceeds and sees the pushed commit.
	if err := os.Remove(unsaved); err != nil {
		t.Fatal(err)
	}
	next, err := prepare()
	if err != nil {
		t.Fatal(err)
	}
	if got := checkoutGit(t, next.checkout, "rev-parse", "HEAD"); got != head {
		t.Errorf("retry HEAD = %s, want pushed %s", got, head)
	}
}

func TestIssueExitReconcilesDraft(t *testing.T) {
	for _, tc := range []struct {
		name    string
		visible int
		job     string
	}{
		{"immediate", 0, ""}, {"delayed", 2, ""}, {"unknown", 99, ""}, {"background", 99, "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DRAFT_WAIT_HANG", "0")
			gh := strings.Replace(draftWaitGH, "printf", fmt.Sprintf(`if [ "$n" -lt %d ]; then
echo '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN","closedByPullRequestsReferences":{"totalCount":0,"nodes":[]}}}}}'
exit 0
fi
printf`, tc.visible), 1)
			loop, ex, out := newDraftWaitFixture(t, gh)
			loop.options.jobID = tc.job
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|1||"
			pr, err := loop.waitForDraftPR(t.Context(), 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocked.txt"))
			if tc.visible < 3 {
				if err != nil || pr.Number != 40 {
					t.Fatalf("PR %d, %v", pr.Number, err)
				}
			} else {
				want := "issue-loop"
				if tc.job != "" {
					want = "jobs resume abc --confirmed --retry"
				}
				if err == nil || !strings.Contains(err.Error()+out.String(), want) || !strings.Contains(err.Error()+out.String(), "tmux-ai/issue-12") {
					t.Fatalf("missing recovery: %v %s", err, out)
				}
			}
			count, _ := os.ReadFile(os.Getenv("DRAFT_WAIT_COUNT"))
			if strings.TrimSpace(string(count)) != fmt.Sprint(min(tc.visible+1, 3)) || len(ex.SendKeysCalls)+len(ex.SendLinesCalls)+len(ex.NewWindowCalls) != 0 {
				t.Fatalf("queries %s or redispatched", count)
			}
		})
	}
}

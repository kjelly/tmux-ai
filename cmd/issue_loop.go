package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const issueImplementation prPhase = "issue"

// GitHub can report a PR merge before the Issue's closing event is visible.
const issueMergeVerificationTimeout = 10 * time.Second

type issueLoopRepository struct {
	ID      string
	URL     string
	Default struct{ Name string } `json:"defaultBranchRef"`
	host    string
	path    string
}

func (r issueLoopRepository) selector() string { return r.host + "/" + r.path }

func queryIssueLoopRepository(ctx context.Context, selector string) (issueLoopRepository, error) {
	var repo issueLoopRepository
	args := []string{"repo", "view"}
	if selector != "" {
		args = append(args, selector)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := runPRCheckoutCommand(ctx, "", "gh", append(args, "--json", "id,url,defaultBranchRef")...)
	if err != nil {
		return repo, err
	}
	if err := json.Unmarshal(data, &repo); err != nil {
		return repo, fmt.Errorf("decode GitHub repository: %w", err)
	}
	parsed, err := url.Parse(repo.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || repo.ID == "" || repo.Default.Name == "" {
		return repo, fmt.Errorf("GitHub did not return a repository URL and default branch")
	}
	repo.host, repo.path = parsed.Host, strings.Trim(parsed.Path, "/")
	if len(strings.Split(repo.path, "/")) != 2 {
		return repo, fmt.Errorf("invalid GitHub repository URL %q", repo.URL)
	}
	repo.URL = strings.TrimSuffix(repo.URL, "/")
	return repo, nil
}

type issueLoopPR struct {
	Number      int
	URL         string
	State       string
	IsDraft     bool
	BaseRefName string
	HeadRefName string
	BaseRepo    struct{ ID string } `json:"baseRepository"`
	HeadRepo    struct{ ID string } `json:"headRepository"`
	Closes      struct {
		TotalCount int
		Nodes      []struct {
			Number     int
			Repository struct{ ID string }
		}
	} `json:"closingIssuesReferences"`
}

type issueLoopConnection struct {
	TotalCount int
	Nodes      []issueLoopPR
}

type issueLoopCloser struct {
	issueLoopPR
	Type       string              `json:"__typename"`
	Associated issueLoopConnection `json:"associatedPullRequests"`
}

type issueLoopStatus struct {
	Issue struct {
		Number int
		URL    string
		State  string
		Linked issueLoopConnection `json:"closedByPullRequestsReferences"`
		Events struct {
			Nodes []struct{ Closer issueLoopCloser }
		} `json:"timelineItems"`
	}
	BranchPRs issueLoopConnection `json:"pullRequests"`
}

const issueLoopQuery = `
query($repo: ID!, $issue: Int!, $branch: String!) {
  node(id: $repo) {
    ... on Repository {
      issue(number: $issue) {
        number url state
        closedByPullRequestsReferences(first: 10) { totalCount nodes { ...IssueLoopPR } }
        timelineItems(last: 1, itemTypes: [CLOSED_EVENT]) {
          nodes {
            ... on ClosedEvent {
              closer {
                __typename
                ...IssueLoopPR
                ... on Commit {
                  associatedPullRequests(first: 10) { totalCount nodes { ...IssueLoopPR } }
                }
              }
            }
          }
        }
      }
      pullRequests(headRefName: $branch, first: 10) { totalCount nodes { ...IssueLoopPR } }
    }
  }
}

fragment IssueLoopPR on PullRequest {
  number url state isDraft baseRefName headRefName
  baseRepository { id }
  headRepository { id }
  closingIssuesReferences(first: 10) {
    totalCount
    nodes { number repository { id } }
  }
}
`

type issueLoop struct {
	repo    issueLoopRepository
	numbers []int
	agent   string
	options prLoopOptions
	out     io.Writer
}

func issueLoopBranch(number int) string { return fmt.Sprintf("tmux-ai/issue-%d", number) }

func (l *issueLoop) query(ctx context.Context, number int) (issueLoopStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := runPRCheckoutCommand(ctx, "", "gh", "api", "graphql", "--hostname", l.repo.host,
		"-f", "query="+issueLoopQuery, "-f", "repo="+l.repo.ID, "-F", "issue="+strconv.Itoa(number),
		"-f", "branch="+issueLoopBranch(number))
	if err != nil {
		return issueLoopStatus{}, err
	}
	var response struct {
		Data   struct{ Node issueLoopStatus }
		Errors []struct{ Message string }
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return issueLoopStatus{}, fmt.Errorf("decode GitHub issue response: %w", err)
	}
	if len(response.Errors) > 0 {
		return issueLoopStatus{}, fmt.Errorf("query GitHub issue: %s", response.Errors[0].Message)
	}
	status := response.Data.Node
	if status.Issue.Number != number || status.Issue.URL != fmt.Sprintf("%s/issues/%d", l.repo.URL, number) {
		return status, fmt.Errorf("GitHub did not return the expected issue #%d", number)
	}
	return status, nil
}

func (l *issueLoop) selectPR(status issueLoopStatus) (issueLoopPR, error) {
	issue := status.Issue
	if issue.State == "CLOSED" {
		if len(issue.Events.Nodes) != 1 {
			return issueLoopPR{}, fmt.Errorf("%w in %s", errIssueClosureUnverified, l.repo.path)
		}
		return l.selectClosingPR(issue.Events.Nodes[0].Closer, issue.Number)
	}
	if issue.State != "OPEN" {
		return issueLoopPR{}, fmt.Errorf("unexpected issue state %q", issue.State)
	}
	if issue.Linked.TotalCount > len(issue.Linked.Nodes) || status.BranchPRs.TotalCount > len(status.BranchPRs.Nodes) {
		return issueLoopPR{}, fmt.Errorf("too many PR candidates for issue #%d", issue.Number)
	}

	candidates := slices.Clone(issue.Linked.Nodes)
	for _, pr := range status.BranchPRs.Nodes {
		if pr.HeadRepo.ID == l.repo.ID && !slices.ContainsFunc(candidates, func(candidate issueLoopPR) bool {
			return candidate.Number == pr.Number && candidate.BaseRepo.ID == pr.BaseRepo.ID
		}) {
			candidates = append(candidates, pr)
		}
	}
	switch len(candidates) {
	case 0:
		return issueLoopPR{}, nil
	case 1:
		return candidates[0], l.verifyPR(candidates[0], issue.Number)
	default:
		urls := make([]string, 0, len(candidates))
		for _, pr := range candidates {
			urls = append(urls, pr.URL)
		}
		return issueLoopPR{}, fmt.Errorf("multiple candidate PRs for issue #%d: %s", issue.Number, strings.Join(urls, ", "))
	}
}

var errIssueClosureUnverified = errors.New("issue is closed without a verified merged PR")

func (l *issueLoop) selectClosingPR(closer issueLoopCloser, issue int) (issueLoopPR, error) {
	isMergedHere := func(pr issueLoopPR) bool {
		return pr.State == "MERGED" && pr.BaseRepo.ID == l.repo.ID && pr.Number > 0
	}
	if isMergedHere(closer.issueLoopPR) {
		return closer.issueLoopPR, nil
	}
	if closer.Type == "Commit" {
		// Association with a commit alone does not establish which PR closed
		// the Issue. Require the same repository and an explicit closing link.
		if closer.Associated.TotalCount > len(closer.Associated.Nodes) {
			return issueLoopPR{}, fmt.Errorf("too many PRs associated with the closing commit for issue #%d", issue)
		}
		var candidate issueLoopPR
		for _, pr := range closer.Associated.Nodes {
			if !isMergedHere(pr) || !pr.closesIssue(l.repo.ID, issue) {
				continue
			}
			if candidate.Number != 0 && candidate.Number != pr.Number {
				return issueLoopPR{}, fmt.Errorf("multiple merged PRs associated with the closing commit for issue #%d", issue)
			}
			candidate = pr
		}
		if candidate.Number != 0 {
			return candidate, nil
		}
	}
	return issueLoopPR{}, fmt.Errorf("%w in %s", errIssueClosureUnverified, l.repo.path)
}

func (p issueLoopPR) closesIssue(repoID string, issue int) bool {
	for _, ref := range p.Closes.Nodes {
		if ref.Repository.ID == repoID && ref.Number == issue {
			return true
		}
	}
	return false
}

func (l *issueLoop) verifyPR(pr issueLoopPR, issue int) error {
	if pr.BaseRepo.ID != l.repo.ID || pr.Number <= 0 || pr.URL != fmt.Sprintf("%s/pull/%d", l.repo.URL, pr.Number) {
		return fmt.Errorf("candidate PR %q is outside %s", pr.URL, l.repo.path)
	}
	if pr.State != "OPEN" {
		return fmt.Errorf("candidate PR %s is %s while issue #%d is open", pr.URL, pr.State, issue)
	}
	if pr.Closes.TotalCount > len(pr.Closes.Nodes) {
		return fmt.Errorf("too many issue links on %s", pr.URL)
	}
	linked := false
	for _, ref := range pr.Closes.Nodes {
		if ref.Repository.ID != l.repo.ID {
			continue
		}
		if ref.Number == issue {
			linked = true
		} else if slices.Contains(l.numbers, ref.Number) {
			return fmt.Errorf("PR %s links both queued issues #%d and #%d", pr.URL, issue, ref.Number)
		}
	}
	if !linked {
		return fmt.Errorf("candidate PR %s lacks a verified closing link to issue #%d", pr.URL, issue)
	}
	return nil
}

var errIssuePRHandoff = errors.New("issue-to-PR link could not be verified before dispatch")

func (l *issueLoop) verifyHandoff(ctx context.Context, issue, number int) error {
	status, err := l.query(ctx, issue)
	if err != nil {
		return err
	}
	pr, err := l.selectPR(status)
	if err != nil {
		return err
	}
	if pr.Number != number || pr.State != "OPEN" {
		return fmt.Errorf("could not verify OPEN PR #%d for issue #%d", number, issue)
	}
	return nil
}

func (l *issueLoop) waitForIssueClosure(ctx context.Context, issue, number int) error {
	waitCtx, cancel := context.WithTimeout(ctx, issueMergeVerificationTimeout)
	defer cancel()
	var pending error
	for {
		status, err := l.query(waitCtx, issue)
		if waitCtx.Err() != nil {
			break
		}
		if err != nil {
			return err
		}
		switch status.Issue.State {
		case "OPEN":
			pending = fmt.Errorf("PR #%d merged but issue #%d is OPEN", number, issue)
		case "CLOSED":
			pr, err := l.selectPR(status)
			if err == nil {
				if pr.Number != number {
					return fmt.Errorf("issue #%d was closed by PR #%d; expected merged PR #%d", issue, pr.Number, number)
				}
				return nil
			}
			if !errors.Is(err, errIssueClosureUnverified) {
				return err
			}
			pending = fmt.Errorf("PR #%d merged but issue #%d closure could not be verified: %w", number, issue, err)
		default:
			return fmt.Errorf("unexpected issue state %q", status.Issue.State)
		}
		if err := waitPRPoll(waitCtx, min(l.options.PollInterval, time.Second)); err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if pending == nil {
		return fmt.Errorf("timed out verifying issue #%d closure after PR #%d merged", issue, number)
	}
	return fmt.Errorf("%w after waiting %s; verify the issue before continuing", pending, issueMergeVerificationTimeout)
}

// resolve runs for just the current batch item. Zero means that no PR work is
// needed, either because the issue was resolved or this is a creation preview.
func (l *issueLoop) resolve(ctx context.Context, number int) (int, error) {
	status, err := l.query(ctx, number)
	if err != nil {
		return 0, err
	}
	pr, err := l.selectPR(status)
	if err != nil {
		return 0, err
	}
	if pr.State == "MERGED" {
		fmt.Fprintf(l.out, "Issue #%d was resolved by merged PR #%d; skipping.\n", number, pr.Number)
		return 0, nil
	}
	if pr.Number != 0 {
		fmt.Fprintf(l.out, "Issue #%d -> existing PR %s\n", number, pr.URL)
		return pr.Number, nil
	}
	if l.options.DryRun {
		fmt.Fprintf(l.out, "Would implement issue #%d with %s, create a Draft PR from %s and run the PR loop.\n",
			number, l.agent, issueLoopBranch(number))
		return 0, nil
	}
	pr, err = l.implement(ctx, number, status.Issue.URL)
	if err != nil {
		if pr.URL != "" {
			return 0, fmt.Errorf("PR %s: %w", pr.URL, err)
		}
		return 0, err
	}
	fmt.Fprintf(l.out, "Issue #%d -> PR %s\n", number, pr.URL)
	return pr.Number, nil
}

func (l *issueLoop) implement(ctx context.Context, number int, issueURL string) (issueLoopPR, error) {
	ex := tmux.NewExecutor()
	agent := &managedPRAgents{executor: ex, options: l.options, out: l.out}
	agent.options.DraftAgent = l.agent
	agent.options.GenericPrompts = true
	agent.options.IsolatedCheckout = true
	if err := agent.cloneRepository(ctx, l.repo.URL, "Issue"); err != nil {
		return issueLoopPR{}, err
	}
	if err := l.prepareBranch(ctx, agent.checkout, number); err != nil {
		return issueLoopPR{}, err
	}

	// Recheck after preparing the checkout in case another run opened the PR.
	status, err := l.query(ctx, number)
	if err != nil {
		return issueLoopPR{}, err
	}
	pr, err := l.selectPR(status)
	if err != nil || pr.Number != 0 {
		agent.cleanupCheckout(ctx)
		return pr, err
	}

	pane, err := agent.startAgent(ctx, number, issueImplementation)
	if err != nil {
		return issueLoopPR{}, err
	}
	agent.activePane = pane
	dir, err := newAgentTaskDir("tmux-ai-issue-task-")
	if err != nil {
		return issueLoopPR{}, err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(l.out, "Could not remove issue task directory %q: %v\n", dir, err)
		}
	}()
	blocker := filepath.Join(dir, "blocked.txt")
	prompt := fmt.Sprintf(`Implement GitHub issue %s in this checkout. Read the issue and repository instructions. Make and validate only the changes needed for issue #%d. Use the current branch %q, which may contain work from an interrupted run. Commit and push to origin without force, then open one Draft PR in %s targeting %q with "Closes #%d" in its body. If that PR already exists, reuse it. Leave it in Draft for the runner. Do not close the issue, mark the PR ready, merge it, or start other issues. Report the PR URL when you finish. If you cannot complete the task, atomically write the concrete reason as plain text under 4096 bytes to %q and return to the input prompt.`,
		issueURL, number, issueLoopBranch(number), l.repo.selector(), l.repo.Default.Name, number, blocker)
	if err := sendAgentTask(ctx, ex, pane, dir, "issue", prompt, l.options, l.out); err != nil {
		return issueLoopPR{}, err
	}
	pr, err = l.waitForDraftPR(ctx, number, ex, pane, blocker)
	if err != nil {
		return pr, err
	}
	fmt.Fprintf(l.out, "Verified Draft PR %s for issue #%d; waiting for the issue agent to finish.\n", pr.URL, number)
	if err := agent.finishPR(ctx); err != nil {
		return pr, fmt.Errorf("finish issue agent before handing off: %w", err)
	}
	agent.cleanupCheckout(ctx)
	return pr, nil
}

func (l *issueLoop) prepareBranch(ctx context.Context, dir string, number int) error {
	branch := issueLoopBranch(number)
	remoteBranch := "refs/remotes/origin/" + branch
	refs, err := runOwnedCheckoutCommand(ctx, dir, "git", "for-each-ref", "--format=%(refname)", remoteBranch)
	if err != nil {
		return err
	}
	args := []string{"switch", "--no-track", "-c", branch, "refs/remotes/origin/" + l.repo.Default.Name}
	if slices.Contains(strings.Fields(string(refs)), remoteBranch) {
		args = []string{"switch", "--track", "-c", branch, remoteBranch}
	}
	_, err = runOwnedCheckoutCommand(ctx, dir, "git", args...)
	return err
}

func (l *issueLoop) waitForDraftPR(ctx context.Context, number int, ex tmux.Executor, pane, blocker string) (issueLoopPR, error) {
	if l.options.PhaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, l.options.PhaseTimeout)
		defer cancel()
	}
	fmt.Fprintf(l.out, "Waiting for a Draft PR for issue #%d.\n", number)
	watch := prPaneWatch{executor: ex, number: number, out: l.out, quiet: !l.options.WatchPane}
	for {
		status, err := l.query(ctx, number)
		if err != nil {
			return issueLoopPR{}, err
		}
		pr, err := l.selectPR(status)
		if err != nil {
			return issueLoopPR{}, err
		}
		if pr.Number != 0 {
			if pr.State != "OPEN" || !pr.IsDraft || pr.HeadRepo.ID != l.repo.ID ||
				pr.HeadRefName != issueLoopBranch(number) || pr.BaseRefName != l.repo.Default.Name {
				return pr, fmt.Errorf("expected a Draft PR from %s into %s, got %s", issueLoopBranch(number), l.repo.Default.Name, pr.URL)
			}
			return pr, nil
		}
		data, err := readGenericPRReport(blocker)
		if err != nil {
			return pr, fmt.Errorf("read issue agent's blocker in pane %s: %w", pane, err)
		}
		if reason := strings.TrimSpace(string(data)); reason != "" {
			return pr, fmt.Errorf("issue agent in pane %s reported a blocker: %q", pane, reason)
		}
		if err := watch.poll(ctx, issueImplementation, pane, time.Now()); err != nil {
			return pr, err
		}
		if err := waitPRPoll(ctx, l.options.PollInterval); err != nil {
			return pr, fmt.Errorf("waiting for a Draft PR: %w", err)
		}
	}
}

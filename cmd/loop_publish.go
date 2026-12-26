package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A task-scoped request is the only publication signal. Neither local commits
// nor a blocker (including a denied push) constitute a request.
type publishRequest struct {
	SHA, Title, Body string
}

func readPublishRequest(dir string) (*publishRequest, error) {
	data, err := readTaskReport(filepath.Join(dir, "publish.json"), 512<<10)
	if err != nil || data == nil {
		return nil, err
	}
	var req publishRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, fmt.Errorf("read publish.json: %w", err)
	}
	if !genericPRSHA.MatchString(req.SHA) {
		return nil, fmt.Errorf("publish.json requires a full commit SHA")
	}
	return &req, nil
}

func (a *managedPRAgents) publishCommit(ctx context.Context, repo issueLoopRepository, branch, sha string, repair bool) error {
	if !a.options.RunnerPush || a.checkout == "" || branch == "" || !genericPRSHA.MatchString(sha) {
		return fmt.Errorf("missing runner push authorization, checkout, branch or commit")
	}
	remote, local := "origin", branch
	if repair && a.ownedCheckout {
		remote = fmt.Sprintf("tmux-ai-pr-%d-%d", a.checkedOutPR, a.checkoutSequence)
		local = fmt.Sprintf("tmux-ai/pr-%d-%d", a.checkedOutPR, a.checkoutSequence)
	}
	ref := "refs/heads/" + branch
	git := func(args ...string) (string, error) {
		data, err := a.runCheckoutCommand(ctx, "git", args...)
		return strings.TrimSuffix(string(data), "\n"), err
	}
	verify := func() error {
		head, err := a.cleanPRBranchHead(ctx, local)
		if err != nil {
			return err
		}
		if head != sha {
			return fmt.Errorf("checkout %q HEAD %s differs from submitted commit %s", a.checkout, head, sha)
		}
		for _, args := range [][]string{{"remote", "get-url", "--all", remote}, {"remote", "get-url", "--push", "--all", remote}} {
			dest, err := git(args...)
			if err != nil {
				return err
			}
			if !repo.matchesRemote(dest) {
				return fmt.Errorf("%s fetch and push destinations must both match %s", remote, repo.selector())
			}
		}
		return nil
	}
	if err := verify(); err != nil {
		return err
	}
	readHead := func() (string, error) {
		line, err := retryGitHubRead(ctx, a.out, "Remote branch "+branch, a.options.PollInterval, func() (string, error) {
			return git("ls-remote", "--refs", remote, ref)
		})
		if err != nil || line == "" {
			return "", err
		}
		oid, name, _ := strings.Cut(line, "\t")
		if !genericPRSHA.MatchString(oid) || name != ref {
			return "", fmt.Errorf("unexpected remote ref for %s", ref)
		}
		return oid, nil
	}
	current, err := readHead()
	if err != nil || current == sha {
		return err
	}
	if repair && current == "" {
		return fmt.Errorf("PR source %s disappeared", ref)
	}
	if err := verify(); err != nil {
		return err
	}
	// Pin the source object even if HEAD moves during push. Suppress implicit
	// tag and submodule publication and never force a divergent update.
	_, pushErr := git("-c", "remote."+remote+".mirror=false", "push", "--no-follow-tags", "--recurse-submodules=no", remote, sha+":"+ref)
	current, err = readHead()
	if err != nil {
		return fmt.Errorf("verify push of %s: %w", sha, err)
	}
	if current != sha {
		if pushErr != nil {
			return fmt.Errorf("push rejected, work retained in %q: %w", a.checkout, pushErr)
		}
		return fmt.Errorf("remote %s is at %s, expected %s", ref, current, sha)
	}
	return nil
}

// A nonempty SHA means the caller must now observe GitHub, even if create
// failed. Only a fresh run can decide to try another create.
func (l *issueLoop) publishIssue(ctx context.Context, a *managedPRAgents, number int, dir string) (string, error) {
	req, err := readPublishRequest(dir)
	if err != nil || req == nil {
		return "", err
	}
	marker := regexp.MustCompile(fmt.Sprintf(`(?i)\bCloses #%d\b`, number))
	title := strings.TrimSpace(req.Title)
	feedback := filepath.Join(dir, "publish-needed.txt")
	if title == "" || title == "<actual title>" || strings.ContainsAny(title, "\r\n") || !marker.MatchString(req.Body) || strings.TrimSpace(marker.ReplaceAllString(req.Body, "")) == "" {
		msg := fmt.Sprintf("Supply a real single-line title and complete body with Closes #%d, failure, expectation, acceptance, scope and limitations. Replace publish.json atomically.", number)
		_, err := os.Stat(feedback)
		if os.IsNotExist(err) {
			return "", os.WriteFile(feedback, []byte(msg), 0600)
		}
		return "", err
	}
	branch := issueLoopBranch(number)
	if err := a.publishCommit(ctx, l.repo, branch, req.SHA, false); err != nil {
		return "", err
	}
	_, existing, err := l.recheckLinkedPR(ctx, number)
	if err != nil {
		return "", err
	}
	if existing.Number != 0 {
		return req.SHA, nil
	}
	_, err = runPRCheckoutCommand(ctx, a.checkout, "gh", "pr", "create", "--repo", l.repo.selector(), "--draft", "--base", l.repo.Default.Name, "--head", branch, "--title", req.Title, "--body", req.Body)
	return req.SHA, err
}

func (t *genericPRTask) publishRepair(ctx context.Context, a *managedPRAgents, issues *issueLoop, item int) error {
	req, err := readPublishRequest(t.dir)
	if err != nil || req == nil {
		return err
	}
	rev, err := retryGitHubRead(ctx, a.out, fmt.Sprintf("PR #%d", t.number), a.options.PollInterval, func() (genericPRRevision, error) {
		return readGenericPRRevision(ctx, t.url, t.number)
	})
	if err != nil {
		return err
	}
	if issues != nil {
		if err := issues.verifyHandoff(ctx, item, t.number); err != nil {
			return err
		}
	}
	if err := checkPersonPause(ctx, a.options, t.number, a.out); err != nil {
		return err
	}
	if rev.phase != prDraft {
		return fmt.Errorf("PR #%d no longer in Draft", t.number)
	}
	if err := t.verifyDraftReportAssignment(rev.draftEvent, rev.draftHistoryKnown); err != nil {
		return err
	}
	source, err := url.Parse(rev.sourceURL)
	if err != nil || source.Scheme != "https" || source.Host == "" || !strings.HasPrefix(t.url, "https://"+source.Host+"/") || rev.branch == "" {
		return fmt.Errorf("cannot verify PR #%d source", t.number)
	}
	repo := issueLoopRepository{host: source.Host, path: strings.Trim(source.Path, "/")}
	if err := a.publishCommit(ctx, repo, rev.branch, req.SHA, true); err != nil {
		return err
	}
	return os.Remove(filepath.Join(t.dir, "publish.json"))
}

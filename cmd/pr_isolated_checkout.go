package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

func prBaseURL(target prCheckoutTarget) (string, error) {
	baseURL, ok := strings.CutSuffix(target.URL, "/pull/"+strconv.Itoa(target.Number))
	if !ok {
		return "", fmt.Errorf("cannot determine base repository from %q", target.URL)
	}
	return baseURL, nil
}

// Fetch the base repository's PR ref, including for PRs from forks.
func (a *managedPRAgents) fetchPRHead(ctx context.Context, baseURL string, number int) (string, error) {
	ref := fmt.Sprintf("refs/pull/%d/head", number)
	credential := "credential." + baseURL + ".helper=!gh auth git-credential"
	if _, err := a.runCheckoutCommand(ctx, "git", "-c", credential, "fetch",
		"--no-tags", "--no-prune", "--no-recurse-submodules", "--refmap=", baseURL, ref); err != nil {
		return "", fmt.Errorf("fetch PR head: %w", err)
	}
	data, err := a.runCheckoutCommand(ctx, "git", "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	return strings.TrimSpace(string(data)), err
}

type isolatedPRRevision struct {
	Head       string `json:"headRefOid"`
	Branch     string `json:"headRefName"`
	Repository struct {
		Name string `json:"name"`
	} `json:"headRepository"`
	Owner struct {
		Login string `json:"login"`
	} `json:"headRepositoryOwner"`
}

func queryIsolatedPRRevision(ctx context.Context, target prCheckoutTarget) (isolatedPRRevision, error) {
	var revision isolatedPRRevision
	data, err := runPRCheckoutCommand(ctx, "", "gh", "pr", "view", target.URL, "--json", "headRefOid,headRefName,headRepository,headRepositoryOwner")
	if err != nil {
		return revision, err
	}
	if err := json.Unmarshal(data, &revision); err != nil {
		return revision, fmt.Errorf("read PR head revision: %w", err)
	}
	if revision.Head == "" || revision.Branch == "" {
		return revision, fmt.Errorf("PR #%d has no usable head revision", target.Number)
	}
	return revision, nil
}

func (r isolatedPRRevision) sourceURL(target prCheckoutTarget) (string, error) {
	owner, repo := r.Owner.Login, r.Repository.Name
	if !validPRRepositorySegment(owner) || !validPRRepositorySegment(repo) {
		return "", fmt.Errorf("PR #%d has no usable head repository", target.Number)
	}
	source, err := url.Parse(target.URL)
	if err != nil {
		return "", err
	}
	source.Path, source.RawPath, source.RawQuery, source.Fragment = "/"+owner+"/"+repo, "", "", ""
	return source.String(), nil
}

func validPRRepositorySegment(segment string) bool {
	return segment != "" && segment != "." && segment != ".." && !strings.ContainsAny(segment, "/\\?#:%\r\n\t ")
}

func (a *managedPRAgents) prepareIsolatedCheckout(ctx context.Context, number int) (prCheckoutTarget, string, error) {
	target, err := queryPRCheckoutTarget(ctx, a.options.Repo, number)
	if err != nil {
		return target, "", err
	}
	baseURL, err := prBaseURL(target)
	if err != nil {
		return target, "", err
	}
	if a.checkout == "" {
		if err := a.cloneRepository(ctx, baseURL, "PR"); err != nil {
			return target, "", err
		}
	}
	if err := a.checkIsolatedCheckout(ctx); err != nil {
		return target, "", err
	}

	// The API and Git fetch can see different revisions during a force-push.
	// Retry only while preparing the checkout, before starting or prompting an agent.
	for attempt := 0; attempt < 3; attempt++ {
		revision, err := queryIsolatedPRRevision(ctx, target)
		if err != nil {
			return target, "", err
		}
		fetched, err := a.fetchPRHead(ctx, baseURL, number)
		if err != nil {
			return target, "", err
		}
		if fetched != revision.Head {
			continue
		}
		current, err := queryIsolatedPRRevision(ctx, target)
		if err != nil {
			return target, "", err
		}
		if current == revision {
			source, err := revision.sourceURL(target)
			if err != nil {
				return target, "", err
			}
			target.HeadRefName = revision.Branch
			a.isolatedRevision = revision
			return target, revision.Head, a.switchIsolatedCheckout(ctx, target, revision.Head, source)
		}
	}
	return target, "", fmt.Errorf("PR #%d head changed during checkout synchronization after 3 attempts", number)
}

func (a *managedPRAgents) verifyCheckoutOwnership(ctx context.Context) error {
	if !a.ownedCheckout {
		return fmt.Errorf("checkout %q was not created by this runner", a.checkout)
	}
	root, err := a.runCheckoutCommand(ctx, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	gitDir, err := a.runCheckoutCommand(ctx, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	dir, err := filepath.EvalSymlinks(a.checkout)
	if err != nil {
		return err
	}
	if strings.TrimSuffix(string(root), "\n") != dir ||
		strings.TrimSuffix(string(gitDir), "\n") != filepath.Join(dir, ".git") {
		return fmt.Errorf("Git did not resolve %q to its dedicated checkout", a.checkout)
	}
	return nil
}

func (a *managedPRAgents) checkIsolatedCheckout(ctx context.Context) error {
	if err := a.verifyCheckoutOwnership(ctx); err != nil {
		return err
	}
	if _, err := a.runCheckoutCommand(ctx, "git", "symbolic-ref", "--quiet", "HEAD"); err != nil {
		return fmt.Errorf("cannot preserve the current branch in %q: %w", a.checkout, err)
	}
	status, err := a.runCheckoutCommand(ctx, "git", "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	if len(status) != 0 {
		return fmt.Errorf("managed checkout %q has uncommitted changes", a.checkout)
	}
	return nil
}

func (a *managedPRAgents) switchIsolatedCheckout(ctx context.Context, target prCheckoutTarget, head, source string) error {
	if err := a.checkIsolatedCheckout(ctx); err != nil {
		return err
	}
	a.checkoutSequence++
	remote := fmt.Sprintf("tmux-ai-pr-%d-%d", target.Number, a.checkoutSequence)
	branch := fmt.Sprintf("tmux-ai/pr-%d-%d", target.Number, a.checkoutSequence)
	sourceRef := "refs/heads/" + target.HeadRefName
	if _, err := a.runCheckoutCommand(ctx, "git", "check-ref-format", sourceRef); err != nil {
		return err
	}
	published := fmt.Sprintf("refs/tmux-ai/pr/%d/%s", target.Number, head)
	if _, err := a.runCheckoutCommand(ctx, "git", "update-ref", published, head); err != nil {
		return err
	}
	// Keep earlier branches reachable. A per-dispatch remote makes a plain
	// git push land on the PR's source branch, even when that branch is in a fork.
	for _, setting := range [][2]string{
		{"remote." + remote + ".url", source},
		{"remote." + remote + ".fetch", "+" + sourceRef + ":refs/remotes/" + remote + "/head"},
		{"remote." + remote + ".push", "HEAD:" + sourceRef},
		{"branch." + branch + ".remote", remote},
		{"branch." + branch + ".merge", sourceRef},
		{"branch." + branch + ".pushRemote", remote},
		{"credential." + source + ".helper", "!gh auth git-credential"},
	} {
		if _, err := a.runCheckoutCommand(ctx, "git", "config", "--local", setting[0], setting[1]); err != nil {
			return err
		}
	}
	if _, err := a.runCheckoutCommand(ctx, "git", "update-ref", "refs/remotes/"+remote+"/head", head); err != nil {
		return err
	}
	if _, err := a.runCheckoutCommand(ctx, "git", "switch", "--no-track", "--no-overwrite-ignore", "-c", branch, head); err != nil {
		return err
	}
	a.checkedOutPR = target.Number
	fmt.Fprintf(a.out, "Prepared PR #%d at %s on %q in %q.\n", target.Number, head, branch, a.checkout)
	return nil
}

func (a *managedPRAgents) verifyIsolatedCheckout(ctx context.Context, target prCheckoutTarget, head string) error {
	if err := a.verifyCheckoutOwnership(ctx); err != nil {
		return err
	}
	current, err := queryIsolatedPRRevision(ctx, target)
	if err != nil {
		return err
	}
	if current != a.isolatedRevision {
		return fmt.Errorf("PR head changed during agent startup: expected %s/%s:%s at %s, found %s/%s:%s at %s",
			a.isolatedRevision.Owner.Login, a.isolatedRevision.Repository.Name, a.isolatedRevision.Branch, head,
			current.Owner.Login, current.Repository.Name, current.Branch, current.Head)
	}
	branch := fmt.Sprintf("tmux-ai/pr-%d-%d", target.Number, a.checkoutSequence)
	local, err := a.cleanPRBranchHead(ctx, branch)
	if err != nil {
		return err
	}
	if local != head {
		return fmt.Errorf("checkout %q moved during agent startup: expected %s, found %s", a.checkout, head, local)
	}
	return nil
}

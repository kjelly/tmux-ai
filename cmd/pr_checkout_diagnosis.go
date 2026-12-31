package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var (
	errDirtyPRCheckout = errors.New("worktree has uncommitted changes")
	errNotPRAncestor   = errors.New("local branch is not an ancestor of PR head")
)

func (a *managedPRAgents) prWorktreeStatus(ctx context.Context) ([]byte, error) {
	// Even status can rewrite the index to refresh cached stat information.
	return a.runCheckoutCommand(ctx, "git", "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
}

func (a *managedPRAgents) dirtyPRCheckout(ctx context.Context, target prCheckoutTarget) error {
	// Keep the early refusal. Do not fetch into a dirty checkout just to diagnose it.
	local, _ := a.runCheckoutCommand(ctx, "git", "rev-parse", "--verify", "--quiet", "refs/heads/"+target.HeadRefName)
	head, _ := queryPRCheckoutHead(ctx, target.URL)
	return a.prCheckoutDiagnosis(ctx, target, strings.TrimSpace(string(local)), head, errDirtyPRCheckout)
}

func (a *managedPRAgents) prCheckoutDiagnosis(ctx context.Context, target prCheckoutTarget, local, head string, cause error) error {
	var patches prPatchComparison
	var err error
	switch {
	case !gitObjectID.MatchString(local) || !gitObjectID.MatchString(head):
		err = errors.New("missing revision")
	case cause == errDirtyPRCheckout || cause == errNotPRAncestor:
		patches, err = a.comparePRPatches(ctx, target, local, head)
	default:
		err = errors.New("ancestry unverified")
	}
	var comparison, preserve string
	if err != nil {
		comparison = fmt.Sprintf("Local patch counts unknown (%v).", err)
		preserve = " Preserve all local commits."
	} else {
		comparison = fmt.Sprintf("%s. Local commits: %d equivalent, %d unmatched.", patches.history, patches.equivalent, patches.unmatched)
		if patches.unmatched > 0 {
			preserve = " Preserve the unmatched local commits."
		}
	}
	state := "worktree clean"
	status, err := a.prWorktreeStatus(ctx)
	if err != nil {
		state = "worktree unknown"
		preserve += " Check and preserve any uncommitted changes."
	} else if len(status) != 0 {
		state = "worktree dirty"
		preserve += " Preserve uncommitted changes separately, including untracked files."
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("checkout %q: %w. refs/heads/%s at %.12s, PR #%d HEAD %.12s, %s. %s\n"+
		"Confirm the previous agent has stopped writing. Create a backup branch at the local tip.%s "+
		"Inspect the commits and tree diff before deciding how to align the branch. Equivalent patches do not guarantee identical trees or authorize overwriting work.\n"+
		"After alignment, recheck the latest PR HEAD, live base and Draft/Ready phase. Resume from the current item and revalidate without reusing an earlier review.",
		a.checkout, cause, target.HeadRefName, cmp.Or(local, "unknown"), target.Number, cmp.Or(head, "unknown"), state, comparison, preserve)
}

type prPatchComparison struct {
	history               string
	equivalent, unmatched int
}

// Compare only the pinned commits, never origin/<branch>. Git's cherry marking
// excludes merge resolutions, so don't advertise counts for non-linear ranges.
func (a *managedPRAgents) comparePRPatches(ctx context.Context, target prCheckoutTarget, local, head string) (prPatchComparison, error) {
	git := func(args ...string) (string, error) {
		b, err := a.runCheckoutCommand(ctx, "git", args...)
		return strings.TrimSpace(string(b)), err
	}
	if shallow, err := git("rev-parse", "--is-shallow-repository"); err != nil || shallow != "false" {
		return prPatchComparison{}, errors.New("shallow or incomplete history")
	}
	base, err := git("merge-base", local, head)
	if err != nil || base == "" {
		return prPatchComparison{}, errors.New("no verified common ancestor")
	}
	history := "histories diverged"
	switch base {
	case local:
		history = "local branch is at or behind PR head"
	case head:
		history = "local branch is ahead of PR head"
	}
	revisions := local + "..." + head
	if merge, err := git("rev-list", "--merges", "-1", revisions); err != nil || merge != "" {
		return prPatchComparison{}, errors.New("merge commits or incomplete history")
	}
	// With --left-only the two counts are unmatched and equivalent local commits.
	counts, err := git("rev-list", "--left-only", "--cherry-mark", "--count", revisions)
	fields := strings.Fields(counts)
	if err != nil || len(fields) != 2 {
		return prPatchComparison{}, errors.New("patch comparison failed")
	}
	unmatched, err1 := strconv.Atoi(fields[0])
	matched, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil || unmatched < 0 || matched < 0 {
		return prPatchComparison{}, errors.New("invalid patch counts")
	}
	if err := verifyPRHeadUnchanged(ctx, target.URL, head); err != nil {
		return prPatchComparison{}, err
	}
	if current, err := git("rev-parse", "--verify", "refs/heads/"+target.HeadRefName); err != nil || current != local {
		return prPatchComparison{}, errors.New("local branch changed or unavailable during comparison")
	}
	return prPatchComparison{history: history, equivalent: matched, unmatched: unmatched}, nil
}

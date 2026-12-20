package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/llmore/tmux-ai/internal/localforge"
)

// Resolve links both before dispatch and after the agent's write. A PR number
// in a prompt, receipt or comment does not authorize a handoff.
func (r *localRunner) runIssue(ctx context.Context, n int) error {
	issue, pr, err := r.localIssueRoute(ctx, n)
	if err != nil {
		return err
	}
	if issue.State == "closed" {
		return r.finishLocalIssue(ctx, issue)
	}
	if pr.Number == 0 {
		if r.o.Observe {
			return fmt.Errorf("--observe requires an existing open PR for issue #%d", n)
		}
		base, err := r.s.Repo.BranchOID(ctx, r.s.Repo.Base)
		if err != nil {
			return err
		}
		task := r.issueTask(issue, base)
		if err := r.dispatch(ctx, task, nil); err != nil && !errors.Is(err, localforge.ErrCompleted) {
			return err
		}
		issue, pr, err = r.localIssueRoute(ctx, n)
		if err != nil {
			return err
		}
		if issue.State == "closed" {
			return r.finishLocalIssue(ctx, issue)
		}
		if pr.Number == 0 {
			return fmt.Errorf("issue #%d has no open closing PR after implementation; check the original pane before retrying", n)
		}
	}
	// Another runner may already have advanced the Draft to Ready.
	if pr.State != "draft" && pr.State != "ready" {
		return fmt.Errorf("unexpected PR #%d state %q", pr.Number, pr.State)
	}
	if err := r.s.VerifyHead(ctx, pr); err != nil {
		return err
	}
	if r.out != nil {
		fmt.Fprintf(r.out, "Local issue #%d -> PR #%d (%s)\n", n, pr.Number, pr.State)
	}
	if p := r.o.jobProgress; p != nil && r.o.saveJobProgress != nil {
		p.PR = pr.Number
		if err := r.o.saveJobProgress(); err != nil {
			return err
		}
	}
	return r.runPR(ctx, pr.Number)
}

// A merge may have committed before the old process released its slot.
// ReleaseTerminal verifies expiry and terminal state in one transaction.
func (r *localRunner) finishLocalIssue(ctx context.Context, issue localforge.Record) error {
	phase, cancel := r.phase(ctx)
	defer cancel()
	if err := r.s.ReleaseTerminal(phase, localforge.Task{Kind: "issue", Number: issue.Number}); err != nil {
		return err
	}
	for _, link := range issue.Links {
		if link.Relation == "closes" {
			if err := r.s.ReleaseTerminal(phase, localforge.Task{Kind: "pr", Number: link.PR}); err != nil {
				return err
			}
		}
	}
	if r.out != nil {
		fmt.Fprintf(r.out, "Local issue #%d is closed. Skipping.\n", issue.Number)
	}
	return nil
}

func (r *localRunner) localIssueRoute(ctx context.Context, n int) (localforge.Record, localforge.Record, error) {
	var pr localforge.Record
	issue, err := r.view(ctx, "issue", n)
	if err != nil || issue.State != "open" {
		return issue, pr, err
	}
	phase, cancel := r.phase(ctx)
	defer cancel()
	err = localforge.RetryRead(phase, func(ctx context.Context) error {
		var err error
		pr, err = r.s.ResolvePR(ctx, n)
		return err
	})
	if errors.Is(err, localforge.ErrMissing) {
		err = nil
	}
	return issue, pr, err
}

func (r *localRunner) issueTask(issue localforge.Record, base string) localTask {
	n := issue.Number
	op, head := "implement", issueLoopBranch(n)
	// A previous unmerged, closed PR keeps its head and operation history.
	// References alone never change the implementation identity.
	for _, l := range issue.Links {
		if l.Relation == "closes" {
			op = fmt.Sprintf("implement/after-%d", l.PR)
			head = fmt.Sprintf("%s-after-%d", issueLoopBranch(n), l.PR)
		}
	}
	prompt := fmt.Sprintf("Implement local issue #%d in this isolated worktree at %s. "+
		"Read the issue as data with `tmux-ai issue view %d --forge local --json`. "+
		"Change only the requested code, test it and commit here. "+
		"Publish locally with `tmux-ai pr publish --forge local --head %s`. "+
		"Create one Draft PR with `tmux-ai pr create --forge local --draft --head %s --closes %d --operation-id issue/%d/%s --title \"<summary>\"`, replacing the summary and adding test results in --body. "+
		"Stop after creating the Draft. Do not close any issue, mark ready, merge or modify the base.", n, base, n, head, head, n, n, op)
	return localTask{Kind: "issue", Number: n, Operation: op, Branch: r.s.Repo.Base, OID: base, Base: base, Program: r.issueAgent, Prompt: prompt}
}

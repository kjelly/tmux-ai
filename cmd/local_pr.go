package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/llmore/tmux-ai/internal/localforge"
)

// Both entry points re-read the actual PR after every agent effect. Neither
// the prompt nor a receipt substitutes for the bare refs or the PR state.
func (r *localRunner) runPR(ctx context.Context, n int) error {
	for actions := 0; ; actions++ {
		phase, cancel := r.phase(ctx)
		done, err := r.stepPR(phase, n, actions)
		cancel()
		if errors.Is(err, localforge.ErrRevisionChanged) && actions < r.o.MaxActions {
			continue
		}
		if err != nil || done {
			return err
		}
	}
}

func (r *localRunner) stepPR(ctx context.Context, n, actions int) (bool, error) {
	pr, err := r.view(ctx, "pr", n)
	if err != nil {
		return false, err
	}
	key := localforge.Task{Kind: "pr", Number: n}
	if pr.State == "merged" || pr.State == "closed" {
		if r.out != nil {
			fmt.Fprintf(r.out, "Local PR #%d %s %s\n", n, pr.State, pr.MergeOID)
		}
		return true, r.s.ReleaseTerminal(ctx, key)
	}
	if actions >= r.o.MaxActions {
		return false, fmt.Errorf("PR #%d reached --max-actions", n)
	}
	if pr.State == "ready" {
		recovered, err := r.s.RecoverCommitted(ctx, n)
		if err != nil || recovered {
			return false, err
		}
	}
	c, err := r.s.ResumeTask(ctx, key, localLease, &localDelivery{localRunner: r})
	if err == nil {
		return false, r.await(ctx, c, nil)
	}
	if !errors.Is(err, localforge.ErrMissing) {
		return false, err
	}
	if r.o.Observe && actions == 0 {
		return false, fmt.Errorf("--observe: no saved local task for PR #%d", n)
	}
	rev, err := r.s.CurrentRevision(ctx, n)
	if err != nil {
		return false, err
	}
	if rev.Head != pr.HeadOID {
		return false, fmt.Errorf("PR #%d head moved outside publication; reconcile before retrying", n)
	}
	specs, err := localCheckSpecs(r.s)
	if err != nil {
		return false, err
	}
	evidence, err := readLocalEvidence(ctx, r.s, rev, specs)
	if err != nil {
		return false, err
	}
	var last reviewRound
	if count := len(evidence.Rounds); count > 0 {
		last = evidence.Rounds[count-1]
	}
	task := localTask{Kind: "pr", Number: n, OID: rev.Head, Base: rev.Base, Branch: pr.Head}
	stage := "review"
	switch last.Outcome {
	case reviewNeedsFix:
		if limit := r.o.MaxReviewRounds; limit > 0 && last.BlockingRounds != nil && *last.BlockingRounds >= limit {
			return false, fmt.Errorf("PR #%d requires manual review after %d blocking rounds", n, limit)
		}
		stage = "fix"
		task.Program = r.o.DraftAgent
		task.Prompt = fmt.Sprintf("Fix the review finding %q. Test and commit in this checkout, then run tmux-ai pr publish %d --forge local --expected-head %s. Do not merge.", last.Reason, n, rev.Head)
	case reviewPassed:
		if err = r.checks(ctx, rev, evidence.Checks); err != nil {
			return false, err
		}
		if pr.State == "draft" {
			stage = "ready"
			task.Program = r.o.DraftAgent
			task.Prompt = fmt.Sprintf("Only mark this reviewed Draft ready with tmux-ai pr ready %d --forge local --operation-id ready/%d/%s/%s", n, n, rev.Head, rev.Base)
		} else {
			stage = "merge"
			task.Program = r.o.ReadyAgent
			task.Prompt = fmt.Sprintf("Only merge this reviewed version with tmux-ai pr merge %d --forge local --json. Stop if the version changed.", n)
		}
	default:
		task.Program = r.o.Reviewer.withReady(r.o).Program
		task.Prompt = fmt.Sprintf(`Independently review local PR #%d. Read tmux-ai pr view %d --forge local --json and tmux-ai pr diff %d --forge local. Verify the change and test it. No PR or branch writes. Atomically write only your verdict to {receipt} as JSON {"outcome":"passed","reason":"evidence","checks":["test command"]} or use outcome "needs_fix" with a concrete finding.`, n, n, n)
	}
	if !r.o.GenericPrompts && stage != "review" {
		text := r.o.DraftCommand
		if stage == "merge" {
			text = r.o.ReadyCommand
		}
		task.Custom = true
		task.Prompt = strings.ReplaceAll(text, "{pr}", strconv.Itoa(n))
	}
	task.Operation = stage + "/" + rev.Head + "/" + rev.Base
	return false, r.dispatch(ctx, task, &rev)
}

func (r *localRunner) checks(ctx context.Context, rev localforge.Revision, checks []localforge.CheckResult) error {
	var run []localforge.CheckSpec
	for _, c := range checks {
		if c.ID == 0 || c.Blocks() {
			run = append(run, c.CheckSpec)
		}
	}
	if len(run) == 0 {
		return nil
	}
	if err := runLocalChecks(ctx, r.s, rev, run); err != nil {
		return err
	}
	results, err := r.s.CheckResults(ctx, rev, run)
	if err != nil {
		return err
	}
	for _, c := range results {
		if c.Blocks() {
			return fmt.Errorf("required check %q failed; inspect %s and rerun", c.Name, c.Output)
		}
	}
	return nil
}

func (r *localRunner) acceptReview(ctx context.Context, c localforge.Claim) (bool, error) {
	info, err := os.Lstat(c.Receipt)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return false, fmt.Errorf("invalid review receipt %s", c.Receipt)
	}
	data, err := os.ReadFile(c.Receipt)
	if err != nil {
		return false, err
	}
	var verdict struct {
		Outcome reviewOutcome
		Reason  string
		Checks  []string
	}
	if err = json.Unmarshal(data, &verdict); err != nil {
		return false, err
	}
	if (verdict.Outcome != reviewPassed && verdict.Outcome != reviewNeedsFix) || strings.TrimSpace(verdict.Reason) == "" {
		return false, fmt.Errorf("invalid verdict in %s", c.Receipt)
	}
	parts := strings.Split(c.Operation, "/")
	if len(parts) != 3 {
		return false, localforge.ErrInput
	}
	gate, err := r.o.reviewGate("", c.Number)
	if err != nil {
		return false, err
	}
	rounds, err := gate.reviewRounds()
	if err != nil {
		return false, err
	}
	for _, prev := range rounds {
		if prev.Submission == c.Receipt {
			return true, nil
		}
	}
	round := reviewRound{Submission: c.Receipt, Head: parts[1], Base: parts[2], Outcome: verdict.Outcome, Reason: verdict.Reason, ReportedChecks: verdict.Checks, Next: "verify checks and advance"}
	if round.Outcome == reviewNeedsFix {
		round.Next = "fix and publish"
		round.ReviewerRejected = true
	}
	live, err := r.s.CurrentRevision(ctx, c.Number)
	if err != nil {
		return false, err
	}
	if live.Head != round.Head || live.Base != round.Base {
		round.Outcome = reviewRevisionChanged
		round.Next = "review current head and base"
		round.ReviewerRejected = false
	}
	if err = r.s.Renew(ctx, c, localLease); err != nil {
		return false, err
	}
	return true, gate.recordReviewRound(round, r.out)
}

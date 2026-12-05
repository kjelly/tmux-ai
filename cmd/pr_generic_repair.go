package cmd

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"time"
)

// genericRepairDraftTimeout bounds the wait for GitHub to report the Draft
// state after a Ready agent publishes a repair handoff.
const genericRepairDraftTimeout = 5 * time.Minute

// A repair handoff uses the blocker report format. Unlike a blocker, it asks
// the runner to hand the reviewed HEAD back to the Draft agent.
func (t *genericPRTask) repairInstructions() string {
	if t.phase != prReady {
		return ""
	}
	return "\n\nIf the PR needs changes that the Draft phase can make, hand it back for repair instead of reporting a blocker: first atomically write " +
		strconv.Quote(filepath.Join(t.dir, "repair.json")) + " as " +
		`{"pr":` + strconv.Itoa(t.number) + `,"head_sha":"<40-character reviewed PR head SHA>","reason":"<concise single-line finding for the Draft agent>"}, ` +
		"then return the PR to Draft with gh pr ready --undo and the PR URL, and verify that GitHub reports it open and Draft at the reviewed HEAD. " +
		"Do not write blocker.json for this outcome. Report the handoff and return to your input prompt.\n"
}

func readGenericRepairHandoff(path string, number int) (*genericReadyBlocker, error) {
	result, err := readGenericReadyBlocker(path, number)
	if err != nil {
		return nil, fmt.Errorf("invalid or mismatched generic repair handoff")
	}
	return result, nil
}

// checkReadyRepair runs while the runner still sees the PR as Ready. It
// reports true while a current repair handoff waits for GitHub to show Draft,
// and fails once that wait exceeds its bound.
func (t *genericPRTask) checkReadyRepair(ctx context.Context, out io.Writer) (bool, error) {
	result, err := readGenericRepairHandoff(filepath.Join(t.dir, "repair.json"), t.number)
	if err != nil {
		t.warnRepair(out, fmt.Sprintf("ignoring repair handoff from pane %s: %v", t.pane, err))
		return false, nil
	}
	if result == nil || t.staleRepair != nil && *t.staleRepair == *result {
		t.pendingRepair = nil
		return false, nil
	}
	now := t.clock()
	if t.pendingRepair == nil || *t.pendingRepair != *result {
		t.pendingRepair, t.repairSince = result, now
	}
	current, head, err := queryGenericPRRevision(ctx, t.url, t.number)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		t.warnRepair(out, fmt.Sprintf("could not verify repair handoff from pane %s: %v", t.pane, err))
	case current != prReady && current != prDraft:
		// Merged, closed or queued: the repair handoff no longer applies.
		t.pendingRepair = nil
		return false, nil
	case head != result.Head:
		t.staleRepair, t.pendingRepair = result, nil
		t.warnRepair(out, fmt.Sprintf("ignoring repair handoff from pane %s for HEAD %.12s; GitHub reports HEAD %.12s", t.pane, result.Head, head))
		return false, nil
	case current == prDraft:
		// The runner confirms Draft again before handing the PR back.
		return true, nil
	default:
		t.warnRepair(out, fmt.Sprintf("Ready agent in pane %s handed HEAD %.12s back for repair; waiting for GitHub to report Draft: %s", t.pane, result.Head, result.Reason))
	}
	limit := t.repairTimeout
	if limit <= 0 {
		limit = genericRepairDraftTimeout
	}
	if now.Sub(t.repairSince) >= limit {
		return true, fmt.Errorf("PR #%d Ready agent in pane %s handed HEAD %.12s back for repair, but GitHub did not report Draft at that HEAD within %s: %s",
			t.number, t.pane, result.Head, limit, result.Reason)
	}
	return true, nil
}

// confirmRepairHandoff runs when the runner observes Draft after the Ready
// phase. It reports true only if GitHub shows Draft at the HEAD named by the
// repair handoff, and records the handoff for the Draft prompt.
func (t *genericPRTask) confirmRepairHandoff(ctx context.Context, number int, out io.Writer) (bool, error) {
	if t == nil || number != t.number || t.phase != prReady {
		return false, nil
	}
	t.repair = nil
	result, err := readGenericRepairHandoff(filepath.Join(t.dir, "repair.json"), number)
	if err != nil {
		t.warnRepair(out, fmt.Sprintf("ignoring repair handoff from pane %s: %v", t.pane, err))
		return false, nil
	}
	if result == nil {
		return false, nil
	}
	current, head, err := queryGenericPRRevision(ctx, t.url, number)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		t.warnRepair(out, fmt.Sprintf("could not verify repair handoff from pane %s: %v", t.pane, err))
		return false, nil
	}
	if current != prDraft {
		return false, nil
	}
	if head != result.Head {
		t.staleRepair = result
		t.warnRepair(out, fmt.Sprintf("ignoring repair handoff from pane %s for HEAD %.12s; the Draft PR is at HEAD %.12s", t.pane, result.Head, head))
		return false, nil
	}
	t.repair = result
	t.warnRepair(out, fmt.Sprintf("Ready agent in pane %s returned HEAD %.12s to Draft for repair: %s", t.pane, result.Head, result.Reason))
	return true, nil
}

// repairPrompt describes a confirmed repair handoff for the Draft agent.
func (t *genericPRTask) repairPrompt(number int) string {
	if t == nil || t.repair == nil || number != t.number {
		return ""
	}
	return fmt.Sprintf(" The Ready review returned this PR to Draft for repair at HEAD %s with this finding: %s. Confirm it still applies to the current PR head before relying on it.",
		t.repair.Head, t.repair.Reason)
}

func (t *genericPRTask) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *genericPRTask) warnRepair(out io.Writer, message string) {
	if message != t.repairWarning {
		t.repairWarning = message
		fmt.Fprintf(out, "PR #%d: %s\n", t.number, message)
	}
}

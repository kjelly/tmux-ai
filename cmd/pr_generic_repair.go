package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"time"
)

// genericRepairDraftTimeout bounds the wait for GitHub to report the Draft
// state after a Ready agent publishes a repair handoff.
const genericRepairDraftTimeout = 5 * time.Minute

type prRepairStatus uint8

const (
	prRepairAbsent prRepairStatus = iota
	prRepairPending
	prRepairConfirmed
)

var errPRRepairDelivery = errors.New("verify Ready repair handoff; Draft prompt was not sent")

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
		"If the sole reason is revalidation after a live base change, start the reason with \"base_changed:\". " +
		"Do not write blocker.json for this outcome. Report the handoff and return to your input prompt.\n"
}

func readGenericRepairHandoff(path string, number int) (*genericPRBlocker, error) {
	result, err := readGenericPRBlocker(path, number)
	if err != nil {
		return nil, fmt.Errorf("invalid or mismatched generic repair handoff")
	}
	return result, nil
}

// checkReadyRepair runs while the runner still sees the PR as Ready. It
// reports true while a current repair handoff waits for GitHub to show Draft,
// and fails once that wait exceeds its bound.
func (t *genericPRTask) checkReadyRepair(ctx context.Context, out io.Writer) (bool, error) {
	status, err := t.inspectRepair(ctx, false, out)
	return status != prRepairAbsent, err
}

// The phase poll and revision query can disagree. Once the phase poll sees
// Draft, keep a valid handoff pending until the revision query catches up.
func (t *genericPRTask) inspectRepair(ctx context.Context, draftObserved bool, out io.Writer) (prRepairStatus, error) {
	result, err := readGenericRepairHandoff(filepath.Join(t.dir, "repair.json"), t.number)
	if err != nil {
		t.warnRepair(out, fmt.Sprintf("ignoring repair handoff from pane %s: %v", t.pane, err))
		return prRepairAbsent, nil
	}
	if result == nil || t.staleRepair != nil && *t.staleRepair == *result {
		t.pendingRepair = nil
		return prRepairAbsent, nil
	}
	now := t.clock()
	if t.pendingRepair == nil || *t.pendingRepair != *result {
		t.pendingRepair, t.repairSince, t.repairInTime = result, now, false
	}
	// One deadline covers every GitHub query and poll sleep for a handoff.
	// Once GitHub reported Draft in time, later rechecks only verify it.
	limit := t.repairLimit()
	deadline := t.repairSince.Add(limit)
	queryCtx := ctx
	if !t.repairInTime {
		if !now.Before(deadline) {
			return prRepairPending, t.repairTimeoutError(result, limit)
		}
		var cancel context.CancelFunc
		queryCtx, cancel = context.WithTimeout(ctx, deadline.Sub(now))
		defer cancel()
	}
	current, head, err := queryGenericPRRevision(queryCtx, t.url, t.number)
	late := !t.repairInTime && !t.clock().Before(deadline)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return prRepairPending, ctx.Err()
		}
		if !late {
			t.warnRepair(out, fmt.Sprintf("could not verify repair handoff from pane %s: %v", t.pane, err))
		}
	case !draftObserved && current != prReady && current != prDraft:
		t.pendingRepair = nil
		return prRepairAbsent, nil
	case head != result.Head && (!draftObserved || current == prDraft):
		t.staleRepair, t.pendingRepair = result, nil
		t.warnRepair(out, fmt.Sprintf("ignoring repair handoff from pane %s for HEAD %.12s; GitHub reports HEAD %.12s", t.pane, result.Head, head))
		return prRepairAbsent, nil
	case current == prDraft:
		if t.recordFinding != nil {
			if err := t.recordFinding(*result); err != nil {
				return prRepairPending, err
			}
		}
		if late {
			return prRepairPending, fmt.Errorf("PR #%d Ready agent in pane %s handed HEAD %.12s back for repair, but GitHub reported Draft at that HEAD only after the %s deadline: %s",
				t.number, t.pane, result.Head, limit, result.Reason)
		}
		t.repairInTime = true
		if draftObserved {
			t.repair = result
			timingFor(ctx).confirmReturn(t)
			t.warnRepair(out, fmt.Sprintf("Ready agent in pane %s returned HEAD %.12s to Draft for repair: %s", t.pane, result.Head, result.Reason))
		}
		return prRepairConfirmed, nil
	default:
		if current == prReady && head == result.Head && t.recordFinding != nil {
			if err := t.recordFinding(*result); err != nil {
				return prRepairPending, err
			}
		}
		if !late {
			t.warnRepair(out, fmt.Sprintf("Ready agent in pane %s handed HEAD %.12s back for repair; waiting for GitHub to report Draft: %s", t.pane, result.Head, result.Reason))
		}
	}
	if late || !now.Before(deadline) {
		return prRepairPending, t.repairTimeoutError(result, limit)
	}
	return prRepairPending, nil
}

func (t *genericPRTask) repairLimit() time.Duration {
	if t.repairTimeout > 0 {
		return t.repairTimeout
	}
	return genericRepairDraftTimeout
}

func (t *genericPRTask) repairTimeoutError(result *genericPRBlocker, limit time.Duration) error {
	return fmt.Errorf("PR #%d Ready agent in pane %s handed HEAD %.12s back for repair, but GitHub did not report Draft at that HEAD within %s: %s",
		t.number, t.pane, result.Head, limit, result.Reason)
}

// repairPollDelay shortens a poll sleep so that it ends by the deadline of a
// pending repair handoff.
func (t *genericPRTask) repairPollDelay(delay time.Duration) time.Duration {
	if t == nil || t.pendingRepair == nil || t.repairInTime {
		return delay
	}
	remaining := t.repairSince.Add(t.repairLimit()).Sub(t.clock())
	return max(0, min(delay, remaining))
}

// boundPRPhaseQuery runs the runner's phase poll under the deadline of a
// pending repair handoff, so that a slow poll cannot outlast it. The task is
// read on each call because the runner replaces it at every dispatch.
func boundPRPhaseQuery(task func() *genericPRTask, query prPhaseQuery) prPhaseQuery {
	return func(ctx context.Context, repo string, number int) (prPhase, error) {
		t := task()
		if t == nil || t.pendingRepair == nil || t.repairInTime {
			return query(ctx, repo, number)
		}
		result, limit := t.pendingRepair, t.repairLimit()
		bounded, cancel := context.WithTimeout(ctx, t.repairSince.Add(limit).Sub(t.clock()))
		defer cancel()
		phase, err := query(bounded, repo, number)
		if ctx.Err() == nil && bounded.Err() != nil {
			return "", t.repairTimeoutError(result, limit)
		}
		return phase, err
	}
}

func (t *genericPRTask) confirmRepairHandoff(ctx context.Context, number int, out io.Writer) (prRepairStatus, error) {
	if t == nil || number != t.number || t.phase != prReady {
		return prRepairAbsent, nil
	}
	t.repair = nil
	return t.inspectRepair(ctx, true, out)
}

// Resolve the finding at delivery time because checkout and agent startup can
// outlast the revision that was confirmed before dispatch.
func (t *genericPRTask) repairPrompt(ctx context.Context, number int, out io.Writer) (string, error) {
	if t == nil || t.repair == nil || number != t.number {
		return "", nil
	}
	current, head, err := queryGenericPRRevision(ctx, t.url, t.number)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errPRRepairDelivery, err)
	}
	if current != prDraft {
		return "", fmt.Errorf("%w: PR #%d is no longer an open Draft", errPRRepairDelivery, number)
	}
	if head != t.repair.Head {
		t.warnRepair(out, fmt.Sprintf("ignoring repair handoff from pane %s for HEAD %.12s; the Draft PR is now at HEAD %.12s", t.pane, t.repair.Head, head))
		return "", nil
	}
	return fmt.Sprintf(" The Ready review returned this PR to Draft for repair at HEAD %s with this finding: %s. Confirm it still applies to the current PR head before relying on it.", t.repair.Head, t.repair.Reason), nil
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

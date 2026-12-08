package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

var errPRLabeledForMerge = errors.New("PR labeled for manual merge")

const readyToMergeReportFile = "ready-to-merge.json"

const removeGenericPRLabel = `mutation($pr: ID!, $label: ID!) {
  removeLabelsFromLabelable(input: {labelableId: $pr, labelIds: [$label]}) {
    labelable { ... on PullRequest { id } }
  }
}`

func (t *genericPRTask) readyToMergeInstructions() string {
	return "\n\nOnce the current PR meets the repository's merge requirements, atomically write " +
		strconv.Quote(filepath.Join(t.dir, readyToMergeReportFile)) + " as " +
		`{"pr":` + strconv.Itoa(t.number) + `,"head_sha":"<reviewed 40-character PR head SHA>","base_sha":"<reviewed 40-character live base tip SHA>"}.` +
		" Use this report only when review and required checks pass. Report the outcome and return to your input prompt.\n"
}

func (t *genericPRTask) checkReadyToMerge(ctx context.Context, phase prPhase, label string, waitForPrompt func(context.Context) error, verifyApproval func(context.Context, string, string) error, out io.Writer) error {
	if label == "" || t == nil || t.phase != prReady || phase != prReady || t.pendingRepair != nil {
		return nil
	}
	data, err := readGenericPRReport(filepath.Join(t.dir, readyToMergeReportFile))
	if err != nil {
		return fmt.Errorf("PR #%d: read manual merge report: %w", t.number, err)
	}
	if data == nil {
		return nil
	}
	var report struct {
		PR   int    `json:"pr"`
		Head string `json:"head_sha"`
		Base string `json:"base_sha"`
	}
	if json.Unmarshal(data, &report) != nil || report.PR != t.number ||
		!genericPRSHA.MatchString(report.Head) || !genericPRSHA.MatchString(report.Base) {
		return fmt.Errorf("PR #%d: invalid or mismatched manual merge report", t.number)
	}
	if waitForPrompt != nil {
		if err := waitForPrompt(ctx); err != nil {
			return err
		}
	}
	target, err := url.Parse(t.url)
	if err != nil || target.Host == "" {
		return fmt.Errorf("invalid URL for PR #%d", t.number)
	}
	pr, err := t.readManualMergeState(ctx, target.Host, label)
	if err != nil {
		return err
	}
	if !pr.isOpenForManualMerge() {
		return nil
	}
	alreadyLabeled := false
	for _, current := range pr.Labels.Nodes {
		alreadyLabeled = alreadyLabeled || strings.EqualFold(current.Name, label)
	}
	if pr.HeadRefOid != report.Head || pr.BaseRef.Target.Oid != report.Base {
		return fmt.Errorf("PR #%d: head or base changed after review; rerun review before applying label %q", t.number, label)
	}
	if pr.ID == "" || pr.Repository.Label.ID == "" {
		return fmt.Errorf("PR #%d: could not apply label %q: PR or repository label not found", t.number, label)
	}
	if verifyApproval != nil {
		if err := verifyApproval(ctx, report.Head, report.Base); err != nil {
			return err
		}
	}
	if err := t.verifyReadyOutcome(t.number, "manual merge readiness", report.Head); err != nil {
		return err
	}
	if alreadyLabeled {
		fmt.Fprintf(out, "PR #%d: label %q already present at HEAD %.12s; ready for manual merge.\n", t.number, label, report.Head)
		return errPRLabeledForMerge
	}
	_, applyErr := runPRCheckoutCommand(ctx, "", "gh", "api", "--hostname", target.Host, "graphql",
		"-f", "query="+addGenericPRLabel, "-f", "pr="+pr.ID, "-f", "label="+pr.Repository.Label.ID)
	if applyErr != nil {
		applyErr = fmt.Errorf("PR #%d: apply label %q: %w", t.number, label, applyErr)
	}
	verifyCtx := context.WithoutCancel(ctx)
	current, verifyErr := t.readManualMergeState(verifyCtx, target.Host, label)
	if verifyErr == nil {
		if !current.isOpenForManualMerge() || current.HeadRefOid != report.Head || current.BaseRef.Target.Oid != report.Base {
			verifyErr = fmt.Errorf("PR #%d: phase, head or base changed during label mutation", t.number)
		} else if verifyApproval != nil {
			verifyErr = verifyApproval(verifyCtx, report.Head, report.Base)
		}
	}
	if err := errors.Join(verifyErr, t.verifyReadyOutcome(t.number, "manual merge readiness", report.Head)); err != nil {
		// GitHub may have added the label even when the CLI lost its response.
		// Withdraw it even if the runner was canceled in the meantime.
		result := errors.Join(applyErr, err)
		if _, removeErr := runPRCheckoutCommand(verifyCtx, "", "gh", "api", "--hostname", target.Host, "graphql",
			"-f", "query="+removeGenericPRLabel, "-f", "pr="+pr.ID, "-f", "label="+pr.Repository.Label.ID); removeErr != nil {
			return errors.Join(result, fmt.Errorf("PR #%d: could not withdraw label %q: %w", t.number, label, removeErr))
		}
		return result
	}
	if applyErr != nil {
		return applyErr
	}
	fmt.Fprintf(out, "PR #%d: applied label %q at HEAD %.12s; ready for manual merge.\n", t.number, label, report.Head)
	return errPRLabeledForMerge
}

func (t *genericPRTask) readManualMergeState(ctx context.Context, host, label string) (genericPRLabelState, error) {
	data, err := runPRCheckoutCommand(ctx, "", "gh", "api", "--hostname", host, "graphql",
		"-f", "query="+genericPRLabelQuery, "-f", "url="+t.url, "-f", "label="+label, "-F", "applyLabel=true")
	if err != nil {
		return genericPRLabelState{}, fmt.Errorf("PR #%d: verify review and look up label %q: %w", t.number, label, err)
	}
	var response struct {
		Data struct{ Resource genericPRLabelState }
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return genericPRLabelState{}, fmt.Errorf("PR #%d: decode GitHub state for manual merge: %w", t.number, err)
	}
	pr := response.Data.Resource
	if pr.Number != t.number || pr.State == "" || pr.IsDraft == nil || pr.IsInMergeQueue == nil {
		return genericPRLabelState{}, fmt.Errorf("PR #%d: could not verify GitHub PR identity and phase for manual merge", t.number)
	}
	return pr, nil
}

func (pr genericPRLabelState) isOpenForManualMerge() bool {
	if pr.State != "OPEN" || *pr.IsDraft || *pr.IsInMergeQueue {
		return false
	}
	for _, label := range pr.Labels.Nodes {
		if strings.EqualFold(label.Name, "merge-queue") {
			return false
		}
	}
	return true
}

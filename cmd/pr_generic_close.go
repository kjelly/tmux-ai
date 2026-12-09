package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const genericPRLabelQuery = `query($url: URI!, $label: String!, $applyLabel: Boolean!) {
  resource(url: $url) {
    ... on PullRequest {
      id number state isDraft isInMergeQueue headRefOid
      baseRef { target { oid } }
      draftTransitions: timelineItems(last: 1, itemTypes: [CONVERT_TO_DRAFT_EVENT]) {
        nodes { ... on ConvertToDraftEvent { id } }
      }
      repository { label(name: $label) @include(if: $applyLabel) { id } }
      labels(first: 100) { nodes { name } }
    }
  }
}`

const addGenericPRLabel = `mutation($pr: ID!, $label: ID!) {
  addLabelsToLabelable(input: {labelableId: $pr, labelIds: [$label]}) {
    labelable { ... on PullRequest { id } }
  }
}`

var (
	errPRCloseRecommended = errors.New("PR closure recommended")
	replacementPRPath     = regexp.MustCompile(`^/[^/]+/[^/]+/pull/[1-9][0-9]*$`)
)

type genericCloseRecommendation struct {
	PR          int    `json:"pr"`
	Head        string `json:"head_sha"`
	Base        string `json:"base_sha"`
	Reason      string `json:"reason"`
	Replacement string `json:"replacement_pr_url,omitempty"`
}

func (t *genericPRTask) closeRecommendationInstructions() string {
	return "\n\nYou can recommend closing this PR if you verify it is superseded, duplicated, or no longer needed. " +
		"Use this option after reviewing the current PR head and live base branch tip. " +
		"Keep the PR open in its current phase. Do not close it, mark it Ready, merge it, or apply labels yourself for this outcome. " +
		"Atomically write " + strconv.Quote(filepath.Join(t.dir, "recommend-close.json")) + " as " +
		`{"pr":` + strconv.Itoa(t.number) + `,"head_sha":"<reviewed 40-character PR head SHA>","base_sha":"<reviewed 40-character live base tip SHA>","reason":"<concise single-line reason>","replacement_pr_url":"<optional replacement PR URL; omit if none>"}.` +
		" Report the recommendation and return to your input prompt. Use this report by itself for this outcome, without a blocker or CI handoff report.\n"
}

func readGenericCloseRecommendation(path string, number int) (*genericCloseRecommendation, error) {
	data, err := readGenericPRReport(path)
	if err != nil || data == nil {
		return nil, err
	}
	var result genericCloseRecommendation
	if json.Unmarshal(data, &result) != nil || result.PR != number ||
		!genericPRSHA.MatchString(result.Head) || !genericPRSHA.MatchString(result.Base) ||
		strings.TrimSpace(result.Reason) == "" || strings.IndexFunc(result.Reason, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("invalid or mismatched close recommendation")
	}
	if result.Replacement != "" {
		pr, err := url.Parse(result.Replacement)
		if err != nil || (pr.Scheme != "https" && pr.Scheme != "http") || pr.Hostname() == "" ||
			pr.User != nil || pr.RawQuery != "" || pr.Fragment != "" || !replacementPRPath.MatchString(pr.Path) ||
			strings.IndexFunc(result.Replacement, unicode.IsSpace) >= 0 {
			return nil, fmt.Errorf("invalid replacement PR URL")
		}
	}
	return &result, nil
}

type genericPRLabelState struct {
	ID               string
	Number           int
	State            string
	IsDraft          *bool
	IsInMergeQueue   *bool
	HeadRefOid       string
	BaseRef          struct{ Target struct{ Oid string } }
	DraftTransitions prDraftTransitions
	Repository       struct{ Label struct{ ID string } }
	Labels           struct{ Nodes []struct{ Name string } }
}

func (t *genericPRTask) checkCloseRecommendation(ctx context.Context, number int, phase prPhase, label string, beforeAccept func(context.Context) error, out io.Writer) error {
	if t == nil || number != t.number || phase != t.phase || (phase != prDraft && phase != prReady) {
		return nil
	}
	result, err := readGenericCloseRecommendation(filepath.Join(t.dir, "recommend-close.json"), number)
	if err != nil {
		t.warnCloseRecommendation(out, fmt.Sprintf("ignoring close recommendation: %v", err))
		return nil
	}
	if result == nil || t.staleClose != nil && *t.staleClose == *result {
		return nil
	}
	target, err := url.Parse(t.url)
	if err != nil || target.Host == "" {
		return fmt.Errorf("invalid URL for PR #%d", number)
	}
	query := func(applyLabel bool) ([]byte, error) {
		return runPRCheckoutCommand(ctx, "", "gh", "api", "--hostname", target.Host, "graphql",
			"-f", "query="+genericPRLabelQuery, "-f", "url="+t.url,
			"-f", "label="+label, "-F", "applyLabel="+strconv.FormatBool(applyLabel))
	}
	var labelLookupErr error
	verify := func() (*genericPRLabelState, error) {
		data, err := query(label != "")
		labelLookupErr = nil
		if err != nil && label != "" && ctx.Err() == nil {
			// GraphQL can fail the query because of the optional label field.
			labelLookupErr = err
			data, err = query(false)
		}
		if err != nil {
			t.warnCloseRecommendation(out, fmt.Sprintf("could not verify close recommendation: %v", err))
			return nil, nil
		}
		var response struct {
			Data struct{ Resource genericPRLabelState }
		}
		if err := json.Unmarshal(data, &response); err != nil {
			t.warnCloseRecommendation(out, fmt.Sprintf("could not decode PR state for close recommendation: %v", err))
			return nil, nil
		}
		pr := response.Data.Resource
		if pr.Number != number || pr.State == "" {
			t.warnCloseRecommendation(out, "could not verify PR identity for close recommendation")
			return nil, nil
		}
		if pr.State != "OPEN" {
			return nil, nil
		}
		if pr.IsDraft == nil || pr.IsInMergeQueue == nil ||
			!genericPRSHA.MatchString(pr.HeadRefOid) || !genericPRSHA.MatchString(pr.BaseRef.Target.Oid) {
			t.warnCloseRecommendation(out, "could not verify open PR revision or phase for close recommendation")
			return nil, nil
		}
		if *pr.IsDraft != (phase == prDraft) || *pr.IsInMergeQueue {
			return nil, nil
		}
		event, known := pr.DraftTransitions.assignment()
		if err := t.verifyDraftReportAssignment(event, known); err != nil {
			return nil, err
		}
		if phase == prReady {
			for _, current := range pr.Labels.Nodes {
				if strings.EqualFold(current.Name, "merge-queue") {
					return nil, nil
				}
			}
		}
		if pr.HeadRefOid != result.Head || pr.BaseRef.Target.Oid != result.Base {
			t.staleClose = result
			t.warnCloseRecommendation(out, "ignoring close recommendation for an older head or base")
			return nil, nil
		}
		return &pr, nil
	}
	pr, err := verify()
	if err != nil || pr == nil {
		return err
	}
	if beforeAccept != nil {
		if err := beforeAccept(ctx); err != nil {
			return err
		}
		// The issue-link check may outlive the verified Draft assignment.
		pr, err = verify()
		if err != nil || pr == nil {
			return err
		}
	}
	fmt.Fprintf(out, "PR #%d: recommend closing at HEAD %.12s and base %.12s: %s\n", number, result.Head, result.Base, result.Reason)
	if result.Replacement != "" {
		fmt.Fprintf(out, "PR #%d: replacement PR: %s\n", number, result.Replacement)
	}
	if label == "" {
		return errPRCloseRecommended
	}
	if labelLookupErr != nil {
		fmt.Fprintf(out, "PR #%d: could not look up close recommendation label %q: %v\n", number, label, labelLookupErr)
		return errPRCloseRecommended
	}
	if pr.ID == "" || pr.Repository.Label.ID == "" {
		fmt.Fprintf(out, "PR #%d: could not apply close recommendation label %q: PR or repository label not found\n", number, label)
		return errPRCloseRecommended
	}
	if _, err := runPRCheckoutCommand(ctx, "", "gh", "api", "--hostname", target.Host, "graphql",
		"-f", "query="+addGenericPRLabel, "-f", "pr="+pr.ID, "-f", "label="+pr.Repository.Label.ID); err != nil {
		fmt.Fprintf(out, "PR #%d: could not apply close recommendation label %q: %v\n", number, label, err)
	} else {
		fmt.Fprintf(out, "PR #%d: applied close recommendation label %q.\n", number, label)
	}
	return errPRCloseRecommended
}

func (t *genericPRTask) warnCloseRecommendation(out io.Writer, message string) {
	if message != t.closeWarning {
		t.closeWarning = message
		fmt.Fprintf(out, "PR #%d: %s\n", t.number, message)
	}
}

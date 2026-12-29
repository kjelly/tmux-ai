package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type prDraftCI struct {
	task        *genericPRTask
	dir         string
	prURL       string
	draftEvent  *string
	handoff     *prDraftCIHandoff
	queryErrors int
	// verifyPublish runs last, right before the result file is published, so
	// nothing slow (GitHub) can run between it and the publication.
	verifyPublish func(context.Context, *prDraftCIHandoff) error
}

// The outer loop must recheck the PR phase before polling CI again.
type draftCIRetry struct{ reason string }

func (e *draftCIRetry) Error() string { return e.reason }

type prDraftCIFollowup struct {
	prompt string
	result *prDraftCIHandoff
}

// draftCIExpired is the one answer for a handoff whose pinned version no
// longer attests the request: no verdict, and one instruction to revalidate.
// Both observations of that expiry, the CI query and the check right before
// publication, answer through it, so a task that waits for its result is
// always released before the loop replaces it.
func draftCIExpired() prDraftCIFollowup {
	return prDraftCIFollowup{prompt: "CI handoff expired because the PR head, live base or Draft version changed. Recheck the current revision and revalidate the affected checks before handing off CI again."}
}

type prDraftCIHandoff struct {
	// Set only by the runner. Check each CI page, including intermediate
	// pages, so a subsequent force-push back cannot restore the pin.
	checkPin func(genericPRRevision) error
	Request  string   `json:"request"`
	Head     string   `json:"head_sha"`
	Base     string   `json:"base_sha"`
	Checks   []string `json:"checks"`
}

var prCISHA = regexp.MustCompile(`^[a-f0-9]{40}$`)
var prCIRequest = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (c *prDraftCI) prompt() string {
	format := ` as {"request":"<new random 32-character lowercase hex ID>","checks":["<workflow> / <check>"]}. Run draft-candidate begin before verification. The runner binds the request to that version. Do not supply SHAs.`
	if c.draftEvent != nil {
		// Custom prompts do not use the generic task protocol.
		format = ` as {"request":"<new random 32-character lowercase hex ID>","head_sha":"<pushed HEAD>","base_sha":"<live base>","checks":["<workflow> / <check>"]}. Read headRefOid and baseRef.target.oid programmatically, never baseRefOid.`
	}
	return " tmux-ai CI handoff: when CI is the only remaining pre-Ready work, hand off only required checks expected to report once per head." +
		" Duplicate names stay pending. Monitor checks that can rerun on the same head yourself." +
		" If no checks qualify for handoff, wait for CI yourself and proceed without writing a handoff file." +
		" To hand off, atomically write " + strconv.Quote(filepath.Join(c.dir, "handoff.json")) +
		format +
		" Use exact GitHub names (workflow / check, check name if no workflow, or status context)." +
		" After writing it, keep this task active and use bounded polling with a sleep between probes for result-<request>.txt in the same directory." +
		" Read the result as data. If the request directory disappears or the runner stops responding, verify GitHub and monitor CI yourself." +
		" Before acting on a result, verify the PR is still Draft, its latest ConvertToDraftEvent matches the one at handoff, and the live head and base still match the result when it names a revision." +
		" If the result says the handoff expired, verify the new revision before starting a new handoff. Use a fresh request ID for each handoff." +
		" If there is a blocker other than waiting for CI, report it as usual."
}

func (a *managedPRAgents) clearDraftCI() {
	a.removeDraftCI(a.draftCI)
	a.draftCI = nil
}

func (a *managedPRAgents) removeDraftCI(ci *prDraftCI) {
	if ci != nil {
		if err := os.RemoveAll(ci.dir); err != nil {
			fmt.Fprintf(a.out, "Could not remove CI handoff directory %q: %v\n", ci.dir, err)
		}
	}
}

func (ci *prDraftCI) readHandoff(path string) (*prDraftCIHandoff, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	const maxHandoffSize = 16 * 1024
	if !info.Mode().IsRegular() || info.Size() > maxHandoffSize {
		return nil, fmt.Errorf("invalid CI handoff file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxHandoffSize+1))
	if err != nil {
		return nil, err
	}
	var handoff prDraftCIHandoff
	if len(data) > maxHandoffSize || json.Unmarshal(data, &handoff) != nil ||
		(handoff.Request != "" && !prCIRequest.MatchString(handoff.Request)) ||
		len(handoff.Checks) == 0 || len(handoff.Checks) > 64 {
		return nil, fmt.Errorf("invalid CI handoff JSON")
	}
	if ci.task != nil && ci.task.boundCandidate {
		task := ci.task
		g, err := newDraftReadyGate(task.url, task.number)
		if err != nil {
			return nil, err
		}
		r, id, err := g.activeDraft(task.dir)
		if err != nil {
			return nil, err
		}
		if id != task.receiptDigest || r.CIDir != ci.dir || r.DraftEvent != task.resumeDraftEvent {
			return nil, errDraftAssignmentChanged
		}
		v, _, err := g.pinnedVersion(id, r.DraftEvent)
		if err != nil {
			return nil, err
		}
		if v.Head == "" || handoff.Head != "" || handoff.Base != "" {
			return nil, errors.New("CI requires draft-candidate begin and a request without SHA fields")
		}
		handoff.Head, handoff.Base = v.Head, v.Base
		handoff.checkPin = func(rev genericPRRevision) error { return g.checkPin(v, rev, nil) }
		ci.prURL = v.URL
	}
	if !prCISHA.MatchString(handoff.Head) || !prCISHA.MatchString(handoff.Base) {
		return nil, errors.New("invalid CI handoff revision")
	}
	seen := make(map[string]bool, len(handoff.Checks))
	for _, name := range handoff.Checks {
		if strings.TrimSpace(name) == "" || strings.IndexFunc(name, unicode.IsControl) >= 0 || seen[name] {
			return nil, fmt.Errorf("invalid or duplicate CI check name %q in handoff", name)
		}
		seen[name] = true
	}
	return &handoff, nil
}

func (a *managedPRAgents) pollDraftCI(ctx context.Context, number int, draftEvent *string, verifyResult func(context.Context, *prDraftCIHandoff) error) (bool, error) {
	ci := a.draftCI
	handoffPath := filepath.Join(ci.dir, "handoff.json")
	handoff, err := ci.readHandoff(handoffPath)
	if err != nil || handoff == nil {
		if ci.handoff != nil && err == nil {
			timingFor(ctx).enter("draft")
		}
		ci.handoff = nil
		return false, err
	}
	if handoff.Request == "" {
		return false, fmt.Errorf("PR #%d has a CI handoff from an older runner; restart the Draft task without --observe to use file-based CI results", number)
	}
	resultPath := filepath.Join(ci.dir, "result-"+handoff.Request+".txt")
	if _, err := os.Lstat(resultPath); !errors.Is(err, os.ErrNotExist) {
		if ci.handoff != nil && err == nil {
			timingFor(ctx).enter("draft")
		}
		ci.handoff = nil
		return false, err
	}
	if !sameDraftCIRequest(ci.handoff, handoff) {
		if ci.prURL == "" {
			target, err := queryPRCheckoutTarget(ctx, a.options.Repo, number)
			if err != nil {
				if kind, reason := classifyGitHubQuery(err); kind == githubNetworkFailure && ctx.Err() == nil {
					return true, &draftCIRetry{reason}
				}
				return false, err
			}
			ci.prURL = target.URL
		}
		loopStatus(ctx, fmt.Sprintf("PR #%d, waiting for CI at HEAD %.12s with a saved Draft handoff", number, handoff.Head))
		timingFor(ctx).enter("CI wait")
		ci.handoff = handoff
		ci.queryErrors = 0
		fmt.Fprintf(a.out, "PR #%d: waiting for CI (Draft handoff, HEAD %.12s, checks=%d).\n", number, handoff.Head, len(handoff.Checks))
	}
	if draftEvent == nil {
		draftEvent = ci.draftEvent
	}
	response, err := queryDraftCI(ctx, ci.prURL, number, handoff, draftEvent)
	if err != nil {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if errors.Is(err, errDraftAssignmentChanged) || errors.As(err, new(*draftRevisionChangedError)) {
			return true, err
		}
		switch kind, reason := classifyGitHubQuery(err); kind {
		case githubPermanentFailure:
			return true, err
		case githubNetworkFailure:
			ci.queryErrors = 0
			return true, &draftCIRetry{reason}
		}
		ci.queryErrors++
		if ci.queryErrors >= 3 {
			return true, fmt.Errorf("query PR #%d CI failed three times: %w", number, err)
		}
		fmt.Fprintf(a.out, "PR #%d: CI query failed (%d/3): %v\n", number, ci.queryErrors, err)
		return true, nil
	}
	ci.queryErrors = 0
	if response.prompt == "" {
		return true, nil
	}
	if verifyResult != nil {
		if err := verifyResult(ctx, response.result); err != nil {
			if response.result == nil || !(errors.Is(err, errDraftCIRevisionChanged) || errors.As(err, new(*draftRevisionChangedError))) {
				return true, err
			}
			// The verdict no longer attests this version, so it is not
			// published. The request is still answered, with the same expiry
			// the CI query publishes when it observes the change itself.
			response = draftCIExpired()
		}
	}
	if ci.draftEvent != nil {
		revision, err := readGenericPRRevision(ctx, ci.prURL, number)
		if err != nil {
			return true, err
		}
		if err := validateCIDraftAssignment(revision, number, ci.draftEvent); err != nil {
			return true, err
		}
		if result := response.result; result != nil && (revision.head != result.Head || revision.base != result.Base) {
			response = draftCIExpired()
		}
	}
	current, err := ci.readHandoff(handoffPath)
	if err != nil || !sameDraftCIRequest(handoff, current) {
		return true, err
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	// The result is staged unreadably and only linked into place after the last
	// verification, so no reader can see it before that check and the check
	// is not separated from the link by any other work.
	var beforeLink func() error
	if ci.verifyPublish != nil {
		beforeLink = func() error { return ci.verifyPublish(ctx, response.result) }
	}
	if err := publishTaskResult(resultPath, response.prompt+"\n", beforeLink); err != nil {
		var changed *draftRevisionChangedError
		if !errors.Is(err, errDraftCIRevisionChanged) && !errors.As(err, &changed) {
			return true, fmt.Errorf("publish PR #%d CI result: %w", number, err)
		}
		// The verdict no longer attests this version, so it is not published.
		// The request is still answered with the expiry the query path
		// publishes for the same observation, and the loop replaces the task.
		if err := publishTaskResult(resultPath, draftCIExpired().prompt+"\n", nil); err != nil {
			return true, fmt.Errorf("publish PR #%d CI expiry: %w", number, err)
		}
		response = draftCIExpired()
	}
	ci.handoff = nil
	timingFor(ctx).enter("draft")
	fmt.Fprintf(a.out, "PR #%d: recorded Draft CI result. %s\n", number, response.prompt)
	return true, nil
}

func validateCIDraftAssignment(revision genericPRRevision, number int, expected *string) error {
	if revision.phase != prDraft || expected != nil && revision.draftEvent != *expected {
		return fmt.Errorf("PR #%d %w; send a new Draft task", number, errDraftAssignmentChanged)
	}
	if !revision.draftHistoryKnown {
		return fmt.Errorf("PR #%d CI handoff is missing current Draft assignment", number)
	}
	return nil
}

func sameDraftCIRequest(a, b *prDraftCIHandoff) bool {
	return a != nil && b != nil && a.Request == b.Request && a.Head == b.Head &&
		a.Base == b.Base && slices.Equal(a.Checks, b.Checks)
}

const prDraftCIQuery = `query($owner: String!, $name: String!, $number: Int!, $endCursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      number state isDraft headRefOid
      baseRef { target { oid } }
      draftTransitions: timelineItems(last: 1, itemTypes: [CONVERT_TO_DRAFT_EVENT]) {
        nodes { ... on ConvertToDraftEvent { id } }
      }
      commits(last: 1) {
        nodes { commit { oid statusCheckRollup {
          contexts(first: 100, after: $endCursor) {
            pageInfo { hasNextPage endCursor }
            nodes {
              __typename
              ... on StatusContext { context state }
              ... on CheckRun {
                name status conclusion
                checkSuite { workflowRun { workflow { name } } }
              }
            }
          }
        } } }
      }
    }
  }
}`

type draftCICheck struct {
	prCheckRollup
	Status     string
	CheckSuite struct {
		WorkflowRun struct {
			Workflow struct{ Name string }
		}
	}
}

type draftCIPage struct {
	Errors []json.RawMessage
	Data   struct {
		Repository struct {
			PullRequest struct {
				Number     int
				State      string
				IsDraft    *bool
				HeadRefOid string
				BaseRef    struct {
					Target struct{ OID string }
				}
				DraftTransitions prDraftTransitions
				Commits          struct {
					Nodes []struct {
						Commit struct {
							OID               string
							StatusCheckRollup struct {
								Contexts struct {
									PageInfo struct{ HasNextPage bool }
									Nodes    []draftCICheck
								}
							}
						}
					}
				}
			}
		}
	}
}

func queryDraftCI(ctx context.Context, prURL string, number int, handoff *prDraftCIHandoff, draftEvent *string) (prDraftCIFollowup, error) {
	parsed, err := url.Parse(prURL)
	if err != nil {
		return prDraftCIFollowup{}, err
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if parsed.Host == "" || len(parts) != 4 || parts[0] == "" || parts[1] == "" {
		return prDraftCIFollowup{}, fmt.Errorf("invalid URL %q for PR #%d", prURL, number)
	}
	data, err := runPRCheckoutCommand(ctx, "", "gh", "api", "--hostname", parsed.Host, "graphql", "--paginate",
		"-f", "query="+prDraftCIQuery, "-f", "owner="+parts[0], "-f", "name="+parts[1], "-F", "number="+strconv.Itoa(number))
	if err != nil {
		return prDraftCIFollowup{}, &prQueryError{err}
	}
	return draftCIFollowup(data, number, handoff, draftEvent)
}

func draftCIFollowup(data []byte, number int, handoff *prDraftCIHandoff, draftEvent *string) (prDraftCIFollowup, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var checks []draftCICheck
	more := true
	stale := false
	for more {
		var page draftCIPage
		if err := decoder.Decode(&page); err != nil {
			return prDraftCIFollowup{}, fmt.Errorf("decode PR #%d CI response: %w", number, err)
		}
		pr := page.Data.Repository.PullRequest
		if len(page.Errors) != 0 || pr.Number != number || pr.State == "" || pr.IsDraft == nil {
			return prDraftCIFollowup{}, fmt.Errorf("PR #%d CI response is missing PR state", number)
		}
		if handoff.checkPin != nil {
			event, known := pr.DraftTransitions.assignment()
			rev := genericPRRevision{phase: prDraft, head: pr.HeadRefOid, base: pr.BaseRef.Target.OID, draftEvent: event, draftHistoryKnown: known}
			switch {
			case pr.State == "MERGED":
				rev.phase = prMerged
			case pr.State == "CLOSED":
				rev.phase = ""
			case pr.State != "OPEN" || !known || !prCISHA.MatchString(rev.head) || !prCISHA.MatchString(rev.base):
				return prDraftCIFollowup{}, fmt.Errorf("PR #%d CI response is missing a valid Draft revision", number)
			case !*pr.IsDraft:
				rev.phase = prReady
			}
			if err := handoff.checkPin(rev); err != nil {
				var changed *draftRevisionChangedError
				if errors.As(err, &changed) {
					return draftCIExpired(), nil
				}
				return prDraftCIFollowup{}, err
			}
		}
		if pr.State != "OPEN" || !*pr.IsDraft {
			return prDraftCIFollowup{}, nil
		}
		if draftEvent != nil {
			current, known := pr.DraftTransitions.assignment()
			if !known {
				return prDraftCIFollowup{}, fmt.Errorf("PR #%d CI response is missing current Draft assignment", number)
			}
			if current != *draftEvent {
				return prDraftCIFollowup{}, fmt.Errorf("PR #%d %w; omit --observe to send a new task", number, errDraftAssignmentChanged)
			}
		}
		liveBase := pr.BaseRef.Target.OID
		if !prCISHA.MatchString(pr.HeadRefOid) || !prCISHA.MatchString(liveBase) || len(pr.Commits.Nodes) != 1 {
			return prDraftCIFollowup{}, fmt.Errorf("PR #%d CI response is missing valid head or base revisions", number)
		}
		commit := pr.Commits.Nodes[0].Commit
		stale = stale || pr.HeadRefOid != handoff.Head || liveBase != handoff.Base || commit.OID != handoff.Head
		contexts := commit.StatusCheckRollup.Contexts
		more = contexts.PageInfo.HasNextPage
		checks = append(checks, contexts.Nodes...)
	}
	if stale {
		return draftCIExpired(), nil
	}

	status := make(map[string]string, len(checks))
	for _, check := range checks {
		check.WorkflowName = check.CheckSuite.WorkflowRun.Workflow.Name
		name := check.label()
		if _, duplicate := status[name]; duplicate {
			status[name] = ""
			continue
		}
		status[name] = check.draftCIResult()
	}
	allPassed := true
	var failed []string
	for _, name := range handoff.Checks {
		switch status[name] {
		case "SUCCESS":
		case "":
			allPassed = false
		default:
			failed = append(failed, strconv.Quote(name)+" ("+status[name]+")")
		}
	}
	if len(failed) != 0 {
		return prDraftCIFollowup{
			prompt: "CI did not pass at HEAD " + handoff.Head + ": " + strings.Join(failed, ", ") +
				" at base " + handoff.Base + ". Investigate and repair the failed checks before attempting Ready. Hand off again only once new CI has started.",
			result: handoff,
		}, nil
	}
	if allPassed {
		return prDraftCIFollowup{
			prompt: "The handed-off CI checks passed at HEAD " + handoff.Head + " and base " + handoff.Base +
				". Recheck the current PR revision and all repository Ready requirements, then follow your Draft task's Ready instructions if eligible." +
				" Do not hand off the same completed checks again.",
			result: handoff,
		}, nil
	}
	return prDraftCIFollowup{}, nil
}

func (c draftCICheck) draftCIResult() string {
	switch c.Typename {
	case "CheckRun":
		if c.Status != "COMPLETED" {
			return ""
		}
		switch c.Conclusion {
		case "SUCCESS", "SKIPPED", "NEUTRAL":
			return "SUCCESS"
		case "FAILURE", "TIMED_OUT", "STARTUP_FAILURE", "CANCELLED", "ACTION_REQUIRED", "STALE":
			return c.Conclusion
		}
	case "StatusContext":
		switch c.State {
		case "SUCCESS", "ERROR", "FAILURE":
			return c.State
		}
	}
	return ""
}

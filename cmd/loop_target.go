package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

const inputError = "input_error"

type wrongLoopTarget struct {
	number               int
	kind, state, command string
}

func (e *wrongLoopTarget) Error() string {
	hint := fmt.Sprintf("tmux-ai %s-loop %d", e.command, e.number)
	if e.state != "OPEN" {
		hint = fmt.Sprintf("Check gh %s view %d first. The corresponding command is %s", e.command, e.number, hint)
	}
	return fmt.Sprintf("Wrong target type for #%d. GitHub reports %s (%s). %s", e.number, e.kind, e.state, hint)
}

func isWrongTarget(err error) bool {
	var target *wrongLoopTarget
	return errors.As(err, &target)
}

func missingPR(err error, number int) bool {
	if kind, _ := classifyGitHubQuery(err); kind != githubOtherFailure {
		return false
	}
	var q *prQueryError
	var exit *exec.ExitError
	return errors.As(err, &q) && errors.As(q.error, &exit) &&
		strings.Contains(strings.ToLower(string(exit.Stderr)), fmt.Sprintf("could not resolve to a pullrequest with the number of %d.", number))
}

const loopTargetQuery = `query($repo: ID!, $number: Int!) {
 node(id: $repo) { ... on Repository {
  issueOrPullRequest(number: $number) {
   __typename
   ... on Issue { number issueState: state }
   ... on PullRequest { number prState: state }
  }
 } }
}`

// A failed type-specific read is not evidence of the other type. Only
// diagnose explicit batch inputs, never linked PRs or dependency lookups.
func diagnoseLoopTarget(ctx context.Context, o prLoopOptions, number int, wantIssue bool, original error) error {
	if forgeFor(ctx).name() != "github" {
		return original
	}
	ctx, cancel := context.WithTimeout(ctx, issueLoopQueryTimeout)
	defer cancel()
	repoID := o.ForgeRepoID
	host, _, _ := splitTaskRepo(o.Repo)
	if o.admission != nil {
		host, _, _ = splitTaskRepo(o.admission.historyRepo)
	}
	if repoID == "" || host == "" {
		repo, err := queryIssueLoopRepository(ctx, o.Repo)
		if err != nil {
			return err
		}
		repoID, host = repo.ID, repo.host
	}
	data, err := runPRCheckoutCommand(ctx, "", "gh", "api", "graphql", "--hostname", host, "-f", "query="+loopTargetQuery, "-f", "repo="+repoID, "-F", "number="+strconv.Itoa(number))
	if err != nil {
		return err
	}
	var result struct {
		Data struct {
			Node struct {
				IssueOrPullRequest struct {
					Kind                string `json:"__typename"`
					Number              int
					IssueState, PRState string
				}
			}
		}
		Errors []json.RawMessage
	}
	if json.Unmarshal(data, &result) != nil || len(result.Errors) > 0 {
		return original
	}
	target := result.Data.Node.IssueOrPullRequest
	if target.Number != number {
		return original
	}
	if wantIssue && target.Kind == "PullRequest" && (target.PRState == "OPEN" || target.PRState == "CLOSED" || target.PRState == "MERGED") {
		return &wrongLoopTarget{number, "PR", target.PRState, "pr"}
	}
	if !wantIssue && target.Kind == "Issue" && (target.IssueState == "OPEN" || target.IssueState == "CLOSED") {
		return &wrongLoopTarget{number, "Issue", target.IssueState, "issue"}
	}
	return original
}

// Once GitHub has returned a phase, subsequent failures are polling errors.
// Leave network retries to runPRLoop so each retry reads the current phase.
func checkInitialPRTarget(o prLoopOptions, read prPhaseQuery) prPhaseQuery {
	confirmed := false
	return func(ctx context.Context, repo string, number int) (prPhase, error) {
		if confirmed {
			return read(ctx, repo, number)
		}
		if o.PhaseTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, o.PhaseTimeout)
			defer cancel()
		}
		phase, err := read(ctx, repo, number)
		if err == nil {
			confirmed = true
		}
		if err == nil || !missingPR(err, number) {
			return phase, err
		}
		probeErr := diagnoseLoopTarget(ctx, o, number, false, err)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if kind, _ := classifyGitHubQuery(probeErr); kind == githubNetworkFailure {
			return "", &prQueryError{probeErr}
		}
		return "", probeErr
	}
}

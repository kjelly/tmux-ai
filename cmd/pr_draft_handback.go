package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// prDraftCause describes why an open PR is currently a Draft. Only the latest
// Draft or Ready transition matters: an older conversion was already undone.
type prDraftCause struct {
	Converted     bool
	Actor         string
	Bot           bool
	At            string
	Head          string
	FailingChecks []string
}

const prDraftCauseQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      timelineItems(itemTypes: [CONVERT_TO_DRAFT_EVENT, READY_FOR_REVIEW_EVENT], last: 1) {
        nodes {
          __typename
          ... on ConvertToDraftEvent { createdAt actor { __typename login } }
        }
      }
    }
  }
}`

type prCheckRollup struct {
	Typename     string `json:"__typename"`
	Name         string `json:"name"`
	WorkflowName string `json:"workflowName"`
	Conclusion   string `json:"conclusion"`
	Context      string `json:"context"`
	State        string `json:"state"`
}

func (c prCheckRollup) failed() bool {
	switch c.Typename {
	case "CheckRun":
		switch c.Conclusion {
		case "FAILURE", "TIMED_OUT", "STARTUP_FAILURE":
			return true
		}
	case "StatusContext":
		return c.State == "FAILURE" || c.State == "ERROR"
	}
	return false
}

func (c prCheckRollup) label() string {
	if c.Typename == "StatusContext" {
		return c.Context
	}
	if c.WorkflowName != "" {
		return c.WorkflowName + " / " + c.Name
	}
	return c.Name
}

// parsePRDraftView reads the PR's canonical location and its current HEAD
// check results from `gh pr view --json url,headRefOid,statusCheckRollup`.
func parsePRDraftView(data []byte, number int) (host, owner, name string, cause prDraftCause, err error) {
	var view struct {
		URL    string          `json:"url"`
		Head   string          `json:"headRefOid"`
		Checks []prCheckRollup `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal(data, &view); err != nil {
		return "", "", "", cause, fmt.Errorf("invalid PR #%d check response: %w", number, err)
	}
	parsed, err := url.Parse(view.URL)
	parts := []string{}
	if err == nil {
		parts = strings.Split(strings.Trim(parsed.Path, "/"), "/")
	}
	if err != nil || parsed.Host == "" || len(parts) != 4 || parts[0] == "" || parts[1] == "" ||
		parts[2] != "pull" || parts[3] != strconv.Itoa(number) {
		return "", "", "", cause, fmt.Errorf("invalid URL %q for PR #%d", view.URL, number)
	}
	cause.Head = view.Head
	for _, check := range view.Checks {
		if check.failed() {
			cause.FailingChecks = append(cause.FailingChecks, check.label())
		}
	}
	return parsed.Host, parts[0], parts[1], cause, nil
}

// parsePRDraftTimeline applies the latest Draft or Ready transition to cause.
func parsePRDraftTimeline(data []byte, cause prDraftCause) (prDraftCause, error) {
	var response struct {
		Data struct {
			Repository *struct {
				PullRequest *struct {
					TimelineItems struct {
						Nodes []struct {
							Typename  string `json:"__typename"`
							CreatedAt string `json:"createdAt"`
							Actor     *struct {
								Typename string `json:"__typename"`
								Login    string `json:"login"`
							} `json:"actor"`
						} `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return cause, fmt.Errorf("invalid PR timeline response: %w", err)
	}
	repository := response.Data.Repository
	if repository == nil || repository.PullRequest == nil {
		return cause, fmt.Errorf("PR timeline response did not include the pull request")
	}
	nodes := repository.PullRequest.TimelineItems.Nodes
	if len(nodes) == 0 || nodes[len(nodes)-1].Typename != "ConvertToDraftEvent" {
		return cause, nil
	}
	latest := nodes[len(nodes)-1]
	cause.Converted, cause.At = true, latest.CreatedAt
	// A deleted account has no actor; treat it like a person, not automation.
	if latest.Actor != nil {
		cause.Actor, cause.Bot = latest.Actor.Login, latest.Actor.Typename == "Bot"
	}
	return cause, nil
}

func queryPRDraftCause(ctx context.Context, repo string, number int) (prDraftCause, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"pr", "view", strconv.Itoa(number)}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	args = append(args, "--json", "url,headRefOid,statusCheckRollup")
	data, err := runPRCheckoutCommand(ctx, "", "gh", args...)
	if err != nil {
		return prDraftCause{}, fmt.Errorf("read PR #%d checks: %w", number, err)
	}
	host, owner, name, cause, err := parsePRDraftView(data, number)
	if err != nil {
		return cause, err
	}
	data, err = runPRCheckoutCommand(ctx, "", "gh", "api", "--hostname", host, "graphql",
		"-f", "query="+prDraftCauseQuery, "-f", "owner="+owner, "-f", "name="+name, "-F", "number="+strconv.Itoa(number))
	if err != nil {
		return cause, fmt.Errorf("read PR #%d timeline: %w", number, err)
	}
	return parsePRDraftTimeline(data, cause)
}

// prDraftHandBack runs when a PR returns to Draft after its ready command was
// sent. A bot conversion, such as a CI-failure workflow, can interrupt a
// reviewer that is still working, so the reviewer must finish before the fixer
// starts. Repeated bot conversions usually mean flaky or broken CI, which an
// agent cannot fix by retrying, so they stop the runner after a limit.
type prDraftHandBack struct {
	number int
	limit  int
	out    io.Writer
	query  func(context.Context) (prDraftCause, error)
	// waitIdle reports whether it had to wait for the ready agent.
	waitIdle func(context.Context) (bool, error)
	// repair reports whether the ready agent handed this Draft HEAD back for
	// repair. The ready agent may still be finishing, so the runner waits.
	repair func(context.Context) (bool, error)

	lastEvent string
	count     int
}

// beforeDraft returns true when it waited, so the runner reconfirms the PR
// state before dispatching the draft command.
func (h *prDraftHandBack) beforeDraft(ctx context.Context) (bool, error) {
	if h.repair != nil {
		repair, err := h.repair(ctx)
		if err != nil {
			return false, err
		}
		if repair {
			if h.waitIdle == nil {
				return false, nil
			}
			return h.waitIdle(ctx)
		}
	}
	cause, err := h.query(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		fmt.Fprintf(h.out, "PR #%d: could not determine who converted it to Draft; handing it back without waiting: %v\n", h.number, err)
		return false, nil
	}
	if !cause.Converted || !cause.Bot {
		return false, nil
	}
	if event := cause.At + " " + cause.Actor; event != h.lastEvent {
		h.lastEvent = event
		h.count++
		fmt.Fprintf(h.out, "PR #%d: %s converted it to Draft at %s (automatic Draft %d/%d). %s\n",
			h.number, cause.Actor, cause.At, h.count, h.limit, describePRFailingChecks(cause))
		if h.count > h.limit {
			return false, fmt.Errorf("PR #%d was converted to Draft by %s %d times, over --max-auto-drafts=%d; inspect CI before restarting", h.number, cause.Actor, h.count, h.limit)
		}
	}
	if h.waitIdle == nil {
		return false, nil
	}
	return h.waitIdle(ctx)
}

func describePRFailingChecks(cause prDraftCause) string {
	head := cause.Head
	if len(head) > 12 {
		head = head[:12]
	}
	if len(cause.FailingChecks) == 0 {
		return "No failing checks are reported on HEAD " + head + "."
	}
	const shown = 5
	names := cause.FailingChecks[:min(len(cause.FailingChecks), shown)]
	text := "Failing checks on HEAD " + head + ": " + strings.Join(names, ", ")
	if extra := len(cause.FailingChecks) - shown; extra > 0 {
		text += fmt.Sprintf(", and %d more", extra)
	}
	return text + "."
}

// waitForPRPaneIdle waits for a prestarted agent to return to its input prompt.
// It reports whether the agent was still busy when called.
func waitForPRPaneIdle(ctx context.Context, ex tmux.Executor, pane string, o prLoopOptions, out io.Writer) (bool, error) {
	if _, err := nativePRPaneState(ex, pane); err != nil {
		return false, err
	}
	screen, err := ex.CaptureScreenClean(pane)
	if err != nil {
		return false, fmt.Errorf("read ready agent pane %s: %w", pane, err)
	}
	if activity, _ := inspectPRPaneScreen(screen); activity == prPanePrompt {
		return false, nil
	}
	fmt.Fprintf(out, "PR #%d: waiting for the ready agent in pane %s to stop before handing the PR back to the draft agent.\n", o.Number, pane)
	return true, waitForPRPanePrompt(ctx, ex, pane, o, out)
}

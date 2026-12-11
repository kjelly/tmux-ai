package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// defaultNeedsHumanLabel marks a PR the runner stopped for a person. The label
// is also the pause: pr-loop and issue-loop skip a PR that carries it, so the
// pause lives on GitHub and ends when a person removes the label.
const defaultNeedsHumanLabel = "needs-human"

// maxNeedsHumanFinding bounds the finding quoted in the PR comment.
const maxNeedsHumanFinding = 1000

func ghPRArgs(repo string, args ...string) []string {
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	return args
}

// prHasLabel reports whether the PR carries the label.
func prHasLabel(ctx context.Context, repo string, number int, label string) (bool, error) {
	data, err := runPRCheckoutCommand(ctx, "", "gh", ghPRArgs(repo, "pr", "view", strconv.Itoa(number), "--json", "labels")...)
	if err != nil {
		return false, fmt.Errorf("read labels of PR #%d: %w", number, err)
	}
	var view struct {
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := json.Unmarshal(data, &view); err != nil {
		return false, fmt.Errorf("decode labels of PR #%d: %w", number, err)
	}
	for _, current := range view.Labels {
		if strings.EqualFold(current.Name, label) {
			return true, nil
		}
	}
	return false, nil
}

// pausedForPerson reports whether the PR carries the needs-human label, so the
// runner leaves it to a person. A failed lookup does not pause the PR: the
// runner's own limits still stop it.
func pausedForPerson(ctx context.Context, o prLoopOptions, number int, out io.Writer) bool {
	if o.NeedsHumanLabel == "" {
		return false
	}
	paused, err := prHasLabel(ctx, o.Repo, number, o.NeedsHumanLabel)
	if err != nil {
		fmt.Fprintf(out, "PR #%d: could not check label %q, continuing: %v\n", number, o.NeedsHumanLabel, err)
		return false
	}
	if paused {
		fmt.Fprintf(out, "PR #%d carries label %q: a person decides how it continues, so the runner skips it. Remove the label to let the loop continue it.\n",
			number, o.NeedsHumanLabel)
	}
	return paused
}

// flagForPerson comments on the PR why the runner stopped and labels it, which
// pauses the PR for later runs. A PR that already carries the label was
// flagged before and gets no second comment. The comment goes first, so a
// failed label leaves the explanation and the next escalation retries both.
func flagForPerson(ctx context.Context, o prLoopOptions, number int, escalation *reviewEscalation) error {
	label := o.NeedsHumanLabel
	if label == "" || escalation == nil {
		return nil
	}
	labeled, err := prHasLabel(ctx, o.Repo, number, label)
	if err != nil {
		return fmt.Errorf("flag PR #%d for a person: %w", number, err)
	}
	if labeled {
		return nil
	}
	if _, err := runPRCheckoutCommand(ctx, "", "gh", ghPRArgs(o.Repo, "pr", "comment", strconv.Itoa(number),
		"--body", needsHumanComment(label, escalation))...); err != nil {
		return fmt.Errorf("comment on PR #%d for a person: %w", number, err)
	}
	// The label may not exist yet. Creating an existing label fails; the
	// result of adding it is what counts.
	_, createErr := runPRCheckoutCommand(ctx, "", "gh", ghPRArgs(o.Repo, "label", "create", label,
		"--description", "tmux-ai stopped: a person decides how this PR continues", "--color", "D93F0B")...)
	if _, err := runPRCheckoutCommand(ctx, "", "gh", ghPRArgs(o.Repo, "pr", "edit", strconv.Itoa(number), "--add-label", label)...); err != nil {
		return fmt.Errorf("label PR #%d %q: %w", number, label, errors.Join(err, createErr))
	}
	return nil
}

func needsHumanComment(label string, e *reviewEscalation) string {
	finding := strings.TrimSpace(e.finding)
	if len(finding) > maxNeedsHumanFinding {
		finding = finding[:maxNeedsHumanFinding] + "…"
	}
	if finding == "" {
		finding = "(not recorded)"
	}
	resume := "Remove the `" + label + "` label to let pr-loop or issue-loop continue this PR."
	if e.limit {
		resume = "Remove the `" + label + "` label and rerun with a higher `--max-review-rounds` (0 disables the limit) to let the loop continue this PR; at the same limit it stops again."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**tmux-ai stopped the review loop for PR #%d: a person decides how it continues.**\n\n", e.pr)
	fmt.Fprintf(&b, "- Cause: %s\n", e.cause)
	fmt.Fprintf(&b, "- Consecutive blocking review rounds: %d\n", e.rounds)
	fmt.Fprintf(&b, "- Last blocking finding: %s\n", finding)
	fmt.Fprintf(&b, "- Review record on the runner's machine: `%s`\n\n", e.record)
	fmt.Fprintf(&b, "Narrow the scope, change the approach or merge by hand. %s\n", resume)
	return b.String()
}

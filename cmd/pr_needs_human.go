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
	return forgeFor(ctx).hasLabel(ctx, repo, number, label)
}

func (githubForge) hasLabel(ctx context.Context, repo string, number int, label string) (bool, error) {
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

// personPause stops the runner before it hands the PR to another agent: a
// person added the needs-human label while the runner was working on it.
type personPause struct {
	pr    int
	label string
}

func (e *personPause) Error() string {
	return fmt.Sprintf("PR #%d carries label %q: a person paused it while the runner was working, so the runner stopped before handing it to another agent. Remove the label and rerun to continue.",
		e.pr, e.label)
}

// checkPersonPause runs before the runner hands the PR to another agent, so a
// label added during a run pauses the PR at the next handoff. An agent that is
// already working finishes its task. A failed lookup does not pause the PR:
// the runner's own limits still stop it.
func checkPersonPause(ctx context.Context, o prLoopOptions, number int, out io.Writer) error {
	if o.DryRun || o.NeedsHumanLabel == "" {
		return nil
	}
	paused, err := prHasLabel(ctx, o.Repo, number, o.NeedsHumanLabel)
	if err != nil {
		fmt.Fprintf(out, "PR #%d: could not check label %q, continuing: %v\n", number, o.NeedsHumanLabel, err)
		return nil
	}
	if paused {
		return &personPause{pr: number, label: o.NeedsHumanLabel}
	}
	return nil
}

// personStop is a runner stop that a person resolves: the review loop did
// not converge, or an agent reported a blocker. The runner flags it on the PR.
type personStop interface {
	error
	personComment(label string) string
}

// handlePRStop returns nil only when a reported blocker has been handed
// off to a person and another issue can run after normal pane cleanup.
func handlePRStop(ctx context.Context, o prLoopOptions, err error, hasNextIssue bool, out io.Writer) error {
	var stop personStop
	if o.DryRun || o.NeedsHumanLabel == "" || !errors.As(err, &stop) {
		return err
	}
	if flagErr := flagForPerson(ctx, o, o.Number, stop); flagErr != nil {
		return errors.Join(err, flagErr)
	}
	fmt.Fprintf(out, "PR #%d: marked with %q; the runner skips the PR until the label is removed.\n", o.Number, o.NeedsHumanLabel)
	if _, ok := stop.(*prAgentBlocker); ok && hasNextIssue && ctx.Err() == nil {
		fmt.Fprintln(out, stop)
		return nil
	}
	return err
}

// flagForPerson comments on the PR why the runner stopped and labels it, which
// pauses the PR for later runs. A PR that already carries the label was
// flagged before and gets no second comment. The comment goes first, so a
// failed label leaves the explanation and the next stop retries both.
func flagForPerson(ctx context.Context, o prLoopOptions, number int, stop personStop) error {
	label := o.NeedsHumanLabel
	if label == "" || stop == nil {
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
		"--body", stop.personComment(label))...); err != nil {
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

func quotedForPerson(text string) string {
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > maxNeedsHumanFinding {
		text = string(runes[:maxNeedsHumanFinding]) + "…"
	}
	if text == "" {
		return "(not recorded)"
	}
	return text
}

func (e *reviewEscalation) personComment(label string) string {
	resume := "Remove the `" + label + "` label to let pr-loop or issue-loop continue this PR."
	if e.limit {
		resume = "Remove the `" + label + "` label and rerun with a higher `--max-review-rounds` (0 disables the limit) to let the loop continue this PR; at the same limit it stops again."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**tmux-ai stopped the review loop for PR #%d: a person decides how it continues.**\n\n", e.pr)
	fmt.Fprintf(&b, "- Cause: %s\n", e.cause)
	fmt.Fprintf(&b, "- Consecutive blocking review rounds: %d\n", e.rounds)
	fmt.Fprintf(&b, "- Last blocking finding: %s\n", quotedForPerson(e.finding))
	fmt.Fprintf(&b, "- Review record on the runner's machine: `%s`\n\n", e.record)
	fmt.Fprintf(&b, "Narrow the scope, change the approach or merge by hand. %s\n", resume)
	return b.String()
}

func (b *prAgentBlocker) personComment(label string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "**tmux-ai stopped PR #%d: the %s agent reported a blocker, and a person decides how the PR continues.**\n\n", b.pr, b.agent)
	fmt.Fprintf(&s, "- HEAD: `%s`\n", b.head)
	fmt.Fprintf(&s, "- Blocker: %s\n\n", quotedForPerson(b.reason))
	// A new task, not --observe: a resumed Draft task rereads its retained
	// blocker at the same HEAD and stops again, and --observe sends a Ready
	// PR no task at all.
	fmt.Fprintf(&s, "Decide how to proceed, and record a scope decision or accepted limitation in the PR description so the independent review can rely on it. "+
		"Then remove the `%s` label and rerun pr-loop without `--observe`, so the runner sends the agent a new task.\n", label)
	return s.String()
}

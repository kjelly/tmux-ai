package cmd

import (
	"context"
	"fmt"
	"io"
)

// commentFollowUp posts the non-blocking finding of a passed review on the
// PR, so a person can track it after the Ready agent merges. The PR is
// already Ready and the round keeps the finding, so a failed comment only
// warns.
func (g *draftReadyGate) commentFollowUp(ctx context.Context, round reviewRound, out io.Writer) {
	if _, err := runPRCheckoutCommand(ctx, "", "gh", "pr", "comment", g.url, "--body", round.followUpComment(g.number)); err != nil {
		fmt.Fprintf(out, "PR #%d: could not comment the review follow-up on the PR; it stays in the review record: %v\n", g.number, err)
	}
}

func (r reviewRound) followUpComment(pr int) string {
	return fmt.Sprintf("**tmux-ai: the independent review passed PR #%d with a non-blocking follow-up.**\n\n"+
		"- HEAD: `%s`\n- Severity and scope: %s, %s\n- Finding: %s\n\n"+
		"The runner did not hold the PR for it. Track it here or in a follow-up issue if it matters.\n",
		pr, r.Head, r.Severity, r.Scope, quotedForPerson(r.FollowUpFinding))
}

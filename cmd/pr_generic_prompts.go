package cmd

const genericDraftPRPrompt = "Handle Draft PR #{pr} at {pr-url} using the prepared checkout. " +
	"Read repository instructions, the PR diff, reviews, unresolved threads, CI and branch rules for that exact PR. " +
	"Handle any CI result from tmux-ai first. Fix verified blockers, test and obtain any required review, then push normally to the verified PR head. " +
	"Verify the current PR head, live base and evidence before marking Ready. " +
	"If CI is the only remaining dependency, follow the CI handoff instructions supplied by tmux-ai, or monitor the required checks when no handoff was supplied. " +
	"Once the repository's Ready requirements pass, use gh pr ready with the PR URL and verify GitHub reports the PR open and Ready. " +
	"On handoff, completion, or a concrete blocker, report the outcome and return to the input prompt."

const genericReadyPRReview = "Review Ready PR #{pr} at {pr-url} using the prepared checkout. " +
	"Read repository instructions and review the latest diff, head, live base, reviews, unresolved threads, checks and branch rules for that exact PR. " +
	"Monitor pending checks as needed. "

const genericReadyPRPrompt = genericReadyPRReview +
	"When the PR qualifies, merge it or enqueue it using the repository's approved workflow and permissions. " +
	"With gh pr merge, use the PR URL and --match-head-commit with the reviewed SHA. For a direct merge, use the repository's approved method. " +
	"Respect review and CI requirements. Leave fixes to the Draft phase if the PR returns to Draft. " +
	"Read back GitHub's state to confirm merge or queue entry. After merge, enqueue, return to Draft, or a concrete blocker, report the outcome and return to the input prompt."

const genericLabelReadyPRPrompt = genericReadyPRReview +
	"Leave the PR open for manual merge. Do not merge, enqueue, enable auto-merge, or apply labels yourself. " +
	"Respect review and CI requirements. Leave fixes to the Draft phase if the PR returns to Draft."

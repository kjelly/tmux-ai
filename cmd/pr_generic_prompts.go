package cmd

const genericDraftPRPrompt = "Handle Draft PR #{pr} at {pr-url} using the prepared checkout. " +
	"Read repository instructions, the PR diff, reviews, unresolved threads, CI and branch rules for that exact PR. " +
	"Handle any CI result from tmux-ai first. If review or CI finds a verified defect that can be fixed in this PR, continue as the implementer: fix it, test, obtain any required review again, and push normally to the verified PR head. Repeat for new fixable findings. " +
	"Verify the current PR head, live base and evidence before requesting Ready. " +
	"If CI is the only remaining dependency, follow the CI handoff instructions supplied by tmux-ai, or monitor the required checks when no handoff was supplied. " +
	"Keep the PR in Draft. Once the repository's pre-Ready requirements pass, submit the Ready candidate to tmux-ai for independent acceptance. The runner changes the PR state. " +
	"Return to the input prompt only after submitting a Ready candidate, a CI handoff or close recommendation, or reporting a blocker that you cannot resolve within this task."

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

package cmd

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
)

// A runner binds one backend for the whole batch, including handoff and
// retries. Never infer the backend from an identifier or a failed query.
type loopForge interface {
	repositoryForge
	issueForge
	pullForge
	checkoutForge
	reviewForge
}

type repositoryForge interface {
	name() string
	validateSelector(string) error
	repository(context.Context, string) (issueLoopRepository, error)
	list(context.Context, string, string, string) ([]loopItem, error)
}

type loopItem struct {
	Number int
	Title  string
	Labels []string
}

type issueForge interface {
	issue(context.Context, issueLoopRepository, int, time.Duration) (issueLoopStatus, error)
	linkedPR(issueLoopRepository, issueLoopStatus) (issueLoopPR, error)
	relations(context.Context, issueLoopRepository, int, string) ([]string, error)
	closeIssue(context.Context, issueLoopRepository, int, string) error
	implementationPrompt(issueLoopRepository, string, int, string, bool) string
	closingInstruction(issueLoopRepository, int) string
}

type pullForge interface {
	phase(context.Context, string, int) (prPhase, error)
	workflow(context.Context, string, int) (prWorkflowView, error)
	revision(context.Context, string, int) (genericPRRevision, error)
	hasLabel(context.Context, string, int, string) (bool, error)
}

type checkoutForge interface {
	target(context.Context, string, int) (prCheckoutTarget, error)
	checkout(context.Context, string, prCheckoutTarget, io.Writer) error
	head(context.Context, string) (string, error)
	prepareIssue(context.Context, *issueLoop, *managedPRAgents, int) error
	preparePR(context.Context, *managedPRAgents, int) error
}

type reviewForge interface {
	reviewRepo(string, int) (string, error)
	reviewPrompt(prWorkflowView, string, string) string
	prompts(bool) (string, string)
	mergeAuthorization(int, string) string
	setReady(context.Context, string, bool) error
	comment(context.Context, string, string) error
	checks(context.Context, string, bool) ([]draftReadyCheck, error)
	verifyChecks(context.Context, string, []draftReadyCheck) error
}

type githubForge struct{}

func (githubForge) name() string { return "github" }

type forgeContextKey struct{}

func forgeFor(ctx context.Context) loopForge {
	if f, ok := ctx.Value(forgeContextKey{}).(loopForge); ok {
		return f
	}
	return githubForge{}
}

// Empty backend is the on-disk representation used by pre-forge jobs.
func (o prLoopOptions) validateForge(f loopForge) error {
	name := o.Forge
	if name == "" {
		name = "github"
	}
	if name != f.name() {
		return fmt.Errorf("cannot run %s job with %s backend", name, f.name())
	}
	return nil
}

// Admission stores the repository namespace as a directory and type#number
// as the claim inside it. Preserve existing GitHub slots across upgrades.
func (r issueLoopRepository) admissionNamespace() string {
	key := r.host + "\x00" + r.ID
	if r.backend == "" || r.backend == "github" {
		return key
	}
	return r.backend + "\x00" + key
}

func (o prLoopOptions) forgeCommands() loopForge {
	if o.commands != nil {
		return o.commands
	}
	return githubForge{}
}

func (githubForge) linkedPR(repo issueLoopRepository, status issueLoopStatus) (issueLoopPR, error) {
	return (&issueLoop{repo: repo}).selectPR(status)
}

func (githubForge) prompts(label bool) (string, string) {
	if label {
		return genericDraftPRPrompt, genericLabelReadyPRPrompt
	}
	return genericDraftPRPrompt, genericReadyPRPrompt
}

func (githubForge) implementationPrompt(repo issueLoopRepository, issueURL string, number int, blocker string, runnerPush bool) string {
	action := fmt.Sprintf(`Commit and push to origin without force, then open one Draft PR in %s targeting %q with "Closes #%d" in its body.`, repo.selector(), repo.Default.Name, number)
	finish := "Report the PR URL when you finish."
	if runnerPush {
		action = fmt.Sprintf(`Commit locally. Do not push or create or edit a PR. The runner will push to %s and open a missing Draft PR targeting %q. Write the actual title and full multiline PR body including "Closes #%d".`, repo.selector(), repo.Default.Name, number)
		finish = fmt.Sprintf(`Atomically write {"sha":"<full git rev-parse HEAD>","title":"<actual title>","body":"<full body>"} to %q. Keep HEAD unchanged. Wait for the PR on GitHub or feedback in %q. If asked, complete the missing content and atomically replace the request. Report the PR URL when available.`, filepath.Join(filepath.Dir(blocker), "publish.json"), filepath.Join(filepath.Dir(blocker), "publish-needed.txt"))
	}
	return fmt.Sprintf(`Implement GitHub issue %s in this checkout. Read the issue and repository instructions. `+
		projectSkillNotice+
		`Make and validate only the changes needed for issue #%d. Do not add persisted state, flags, options or special cases for rare inputs that the issue does not ask for; list such cases as known limitations instead. Use the current branch %q, which may contain work from an interrupted run. %s In the PR body, also record the original failure, the expected result, the acceptance cases you ran, and a short list of what the PR does not do and its known limitations, so a later reviewer can tell which evidence belongs to which revision and leave out-of-scope cases to a follow-up instead of blocking the PR. If that PR already exists, reuse it. Leave it in Draft for the runner. Do not close the issue, mark the PR ready, merge it, or start other issues. %s If you cannot complete the task, atomically write the concrete reason as plain text under 4096 bytes to %q and return to the input prompt. For an explicit unmet same-repository dependency instead write JSON to that same path under the same limit: {"status":"blocked","reason":"dependency","blocked_by":[123],"evidence":"Requires #123"}. Quote the exact issue body lines identifying the open prerequisites by number, separated by \n in evidence. For a table, quote only this issue’s full row with an explicit prerequisite column. Do not infer prerequisites from related issues or examples.`,
		issueURL, number, issueLoopBranch(number), action, finish, blocker)
}

func (githubForge) closingInstruction(repo issueLoopRepository, item int) string {
	return fmt.Sprintf(" Before merging or enqueuing, recheck that GitHub still lists %s/issues/%d in the PR's closing issue references. Report a blocker if that link is missing.", repo.URL, item)
}

func (githubForge) mergeAuthorization(number int, url string) string {
	return fmt.Sprintf(" I authorize you to merge or enqueue PR #%d (%s) at the HEAD you review, with gh pr merge --match-head-commit as the task describes, once it qualifies.", number, url)
}

func (githubForge) setReady(ctx context.Context, url string, ready bool) error {
	args := []string{"pr", "ready", url}
	if !ready {
		args = append(args, "--undo")
	}
	_, err := runPRCheckoutCommand(ctx, "", "gh", args...)
	return err
}

func (githubForge) comment(ctx context.Context, url, body string) error {
	_, err := runPRCheckoutCommand(ctx, "", "gh", "pr", "comment", url, "--body", body)
	return err
}

func (githubForge) closeIssue(ctx context.Context, repo issueLoopRepository, number int, comment string) error {
	ctx, cancel := context.WithTimeout(ctx, issueLoopQueryTimeout)
	defer cancel()
	args := []string{"issue", "close", fmt.Sprintf("%d", number), "--repo", repo.selector()}
	if strings.TrimSpace(comment) != "" {
		args = append(args, "--comment", comment)
	}
	if _, err := runPRCheckoutCommand(ctx, "", "gh", args...); err != nil {
		return fmt.Errorf("close tracking issue #%d: %w", number, err)
	}
	return nil
}

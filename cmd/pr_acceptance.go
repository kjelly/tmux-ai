package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const acceptanceFile = "acceptance.json"

var errAcceptance = errors.New("external acceptance paused")

// Only the runner knows the command. The Draft receipt binds submit to its
// fingerprint, even when submit runs from a different checkout or process.
func (o prLoopOptions) acceptanceKey() string {
	if o.AcceptanceCommand == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(o.AcceptanceCommand)))
}

type acceptanceResult struct {
	draftReadyCandidate
	URL        string `json:"url"`
	Key        string `json:"command_sha256"`
	DurationMS int64  `json:"duration_ms"`
	Result     string `json:"result"`
	ExitCode   int    `json:"exit_code"`
}

func (r acceptanceResult) summary() string {
	return fmt.Sprintf("External acceptance %s for HEAD %s and live base %s (exit %d, %d ms).", r.Result, r.Head, r.Base, r.ExitCode, r.DurationMS)
}

// Creating g.dir would make a direct Ready PR look like a tracked Draft.
func (g *draftReadyGate) acceptancePath() string { return g.dir + "-acceptance.json" }

func (r acceptanceResult) passed() bool {
	return r.Result == "passed" && r.ExitCode == 0
}

func (g *draftReadyGate) readAcceptance(c draftReadyCandidate, key string) (acceptanceResult, error) {
	var r acceptanceResult
	data, err := readGenericPRReport(g.acceptancePath())
	if err != nil || data == nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return acceptanceResult{}, errors.New("invalid external acceptance record")
	}
	if r.URL != g.url || r.draftReadyCandidate != c || r.Key != key {
		return acceptanceResult{}, nil
	}
	return r, nil
}

func (g *draftReadyGate) requireAcceptance(c draftReadyCandidate, key string) (acceptanceResult, error) {
	r, err := g.readAcceptance(c, key)
	if err != nil {
		return r, err
	}
	if !r.passed() {
		return r, fmt.Errorf("%w: no matching pass for HEAD %s and live base %s. Check %q and retry submit after the runner reports a pass", errAcceptance, c.Head, c.Base, g.acceptancePath())
	}
	return r, nil
}

func (g *draftReadyGate) saveAcceptance(r acceptanceResult, task *genericPRTask) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := g.acceptancePath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := atomicReplaceFile(path, data); err != nil {
		return err
	}
	if task != nil {
		return atomicReplaceFile(filepath.Join(task.dir, acceptanceFile), data)
	}
	return nil
}

func (g *draftReadyGate) acceptanceRevision(ctx context.Context, o prLoopOptions) (genericPRRevision, error) {
	return retryGitHubRead(ctx, g.out, "read acceptance revision", o.PollInterval, func() (genericPRRevision, error) {
		return g.readRevision(ctx)
	})
}

// Recheck the same immutable pin after the command and immediately before
// handing the Ready prompt to the agent. Never retry the command on a read error.
func (g *draftReadyGate) checkAcceptance(ctx context.Context, o prLoopOptions, r acceptanceResult, pin *draftVersion) error {
	rev, err := g.acceptanceRevision(ctx, o)
	if err != nil {
		return err
	}
	if pin != nil {
		return g.checkPin(*pin, rev, nil)
	}
	return g.verifyRevision(rev, prReady, r.draftReadyCandidate)
}

func (g *draftReadyGate) runAcceptance(ctx context.Context, o prLoopOptions, task *genericPRTask) (result acceptanceResult, runErr error) {
	defer func() {
		if runErr != nil {
			// A graceful stop cancels only this command, not the runner.
			if cause := context.Cause(ctx); errors.Is(cause, errLoopStopped) {
				runErr = errors.Join(cause, runErr)
			}
			runErr = fmt.Errorf("%w: %w", errAcceptance, runErr)
		}
	}()
	var c draftReadyCandidate
	var pin *draftVersion
	if task != nil {
		v, data, err := g.pinnedVersion(task.receiptDigest, task.resumeDraftEvent)
		if err != nil || data == nil {
			return acceptanceResult{}, err
		}
		pin = &v
		c = v.draftReadyCandidate
	}
	if o.PhaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.PhaseTimeout)
		defer cancel()
	}
	if stopSignal(ctx) != nil {
		child, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		go func() {
			select {
			case <-stopSignal(child):
				cancel(errLoopStopped)
			case <-child.Done():
			}
		}()
		ctx = child
	}
	rev, err := g.acceptanceRevision(ctx, o)
	if err != nil {
		return acceptanceResult{}, err
	}
	if pin != nil {
		if err := g.checkPin(*pin, rev, nil); err != nil {
			return acceptanceResult{}, err
		}
	} else {
		if rev.phase != prReady {
			return acceptanceResult{}, fmt.Errorf("PR #%d is no longer Ready", g.number)
		}
		c = draftReadyCandidate{g.number, rev.head, rev.base}
	}
	r, err := g.readAcceptance(c, g.acceptanceKey)
	if err != nil {
		return r, err
	}
	if r.passed() {
		fmt.Fprintf(g.out, "PR #%d: reusing %s\n", g.number, r.summary())
		if task != nil {
			err = g.saveAcceptance(r, task)
		}
		return r, err
	}
	if err := checkPersonPause(ctx, o, g.number, g.out); err != nil {
		return r, err
	}
	if err := stopBeforeWork(ctx); err != nil {
		return r, err
	}
	startedLoopItem(ctx, fmt.Sprintf("PR #%d, waiting for external acceptance", g.number))
	fmt.Fprintf(g.out, "PR #%d: running external acceptance for HEAD %s and live base %s.\n", g.number, c.Head, c.Base)
	r = acceptanceResult{draftReadyCandidate: c, URL: g.url, Key: g.acceptanceKey, ExitCode: -1}
	start := time.Now()
	r.Result, r.ExitCode = runAcceptanceCommand(ctx, o.AcceptanceCommand, r)
	r.DurationMS = time.Since(start).Milliseconds()
	if ctx.Err() == nil {
		err = g.checkAcceptance(ctx, o, r, pin)
		if errors.As(err, new(*draftRevisionChangedError)) || errors.Is(err, errDraftAssignmentChanged) {
			r.Result = "version_changed"
		} else if err != nil {
			r.Result = "unconfirmed"
		}
	}
	if ctx.Err() != nil {
		err = ctx.Err()
		r.Result = "canceled"
		if errors.Is(err, context.DeadlineExceeded) {
			r.Result = "timed_out"
		}
	}
	if saveErr := g.saveAcceptance(r, task); saveErr != nil {
		return r, errors.Join(err, saveErr)
	}
	fmt.Fprintf(g.out, "PR #%d: %s Evidence: %q\n", g.number, r.summary(), g.acceptancePath())
	if !r.passed() {
		step := "check the command and environment, then rerun the loop"
		if task != nil {
			step += " with --observe for the same Draft task, or start a fresh task for a changed version"
		}
		return r, errors.Join(fmt.Errorf("%s See %q. %s", r.summary(), g.acceptancePath(), o.recoveryStep(step)), err)
	}
	return r, nil
}

// Fetch only from the canonical base repository. The checkout has its own
// index and Git metadata. Neither shell text nor child output goes to logs.
func runAcceptanceCommand(ctx context.Context, command string, r acceptanceResult) (string, int) {
	repo, err := reviewRepoFromPRURL(r.URL, r.PR)
	if err != nil || !r.valid(r.PR) {
		return "setup_failed", -1
	}
	baseURL, err := prBaseURL(prCheckoutTarget{URL: r.URL, Number: r.PR})
	if err != nil {
		return "setup_failed", -1
	}
	dir, err := os.MkdirTemp("", "tmux-ai-acceptance-")
	if err != nil {
		return "setup_failed", -1
	}
	defer os.RemoveAll(dir)
	git := func(args ...string) (string, error) {
		data, err := runOwnedCheckoutCommand(ctx, dir, "git", args...)
		return strings.TrimSpace(string(data)), err
	}
	format := "sha1"
	if len(r.Head) == 64 {
		format = "sha256"
	}
	if _, err := git("init", "--quiet", "--object-format="+format); err != nil {
		return "setup_failed", -1
	}
	credential := "credential." + baseURL + ".helper=!gh auth git-credential"
	if _, err := git("-c", credential, "fetch", "--no-tags", "--no-recurse-submodules", baseURL, fmt.Sprintf("refs/pull/%d/head", r.PR), r.Base); err != nil {
		return "setup_failed", -1
	}
	if head, err := git("rev-parse", "--verify", "FETCH_HEAD^{commit}"); err != nil || head != r.Head {
		return "version_changed", -1
	}
	if _, err := git("checkout", "--detach", r.Head); err != nil {
		return "setup_failed", -1
	}
	matches := func() bool {
		head, err := git("rev-parse", "--verify", "HEAD^{commit}")
		return err == nil && head == r.Head
	}
	if !matches() {
		return "version_changed", -1
	}
	process := exec.CommandContext(ctx, "sh", "-c", command)
	process.Dir = dir
	process.Env = append(ownedCheckoutEnv(),
		"PWD="+dir,
		"TMUX_AI_PR_REPO="+repo,
		"TMUX_AI_PR_NUMBER="+strconv.Itoa(r.PR),
		"TMUX_AI_PR_URL="+r.URL,
		"TMUX_AI_PR_HEAD="+r.Head,
		"TMUX_AI_PR_BASE="+r.Base,
		"TMUX_AI_PR_WORKDIR="+dir,
		"GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0",
	)
	setPRReviewCommandCancellation(process)
	if err := process.Start(); err != nil {
		return "start_failed", -1
	}
	err = process.Wait()
	code := process.ProcessState.ExitCode()
	if ctx.Err() != nil {
		return "canceled", code
	}
	if !matches() {
		return "version_changed", code
	}
	if code == 126 || code == 127 {
		return "start_failed", code
	}
	if err != nil {
		return "failed", code
	}
	return "passed", 0
}

func (g *draftReadyGate) verifyReadyAcceptance(ctx context.Context, o prLoopOptions, r acceptanceResult) error {
	if o.PhaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.PhaseTimeout)
		defer cancel()
	}
	if err := g.checkAcceptance(ctx, o, r, nil); err != nil {
		if errors.As(err, new(*draftRevisionChangedError)) {
			r.Result = "version_changed"
			err = errors.Join(err, g.saveAcceptance(r, nil))
		}
		return fmt.Errorf("%w: Ready prompt withheld. Rerun for the current version: %w", errAcceptance, err)
	}
	return nil
}

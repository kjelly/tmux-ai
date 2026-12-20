package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/localforge"
)

// localEvidence is deliberately separate from the GitHub approval path.
// A passing set of checks alone does not authorize a merge.
type localEvidence struct {
	Rounds []reviewRound
	Checks []localforge.CheckResult
}

func readLocalEvidence(ctx context.Context, s *localforge.Store, rev localforge.Revision, specs []localforge.CheckSpec) (localEvidence, error) {
	var evidence localEvidence
	o := prLoopOptions{Forge: "local", ForgeRepoID: s.Repo.ID}
	gate, err := o.reviewGate("", rev.PR)
	if err != nil {
		return evidence, err
	}
	rounds, err := gate.reviewRounds()
	if err != nil {
		return evidence, err
	}
	byID := make(map[int]reviewRound, len(rounds))
	keys := make([]localforge.ReviewKey, 0, len(rounds))
	for _, r := range rounds {
		if r.PR != rev.PR || r.Round <= 0 {
			return evidence, fmt.Errorf("invalid review round %d for local PR #%d", r.Round, rev.PR)
		}
		byID[r.Round] = r
		keys = append(keys, localforge.ReviewKey{Round: r.Round, Head: r.Head, Base: r.Base})
	}
	ids, err := s.IndexReviews(ctx, rev, keys)
	if err != nil {
		return evidence, err
	}
	for _, id := range ids {
		evidence.Rounds = append(evidence.Rounds, byID[id])
	}
	evidence.Checks, err = s.CheckResults(ctx, rev, specs)
	if err != nil {
		return localEvidence{}, err
	}
	return evidence, s.VerifyRevision(ctx, rev)
}

// Only pass explicitly configured, trusted local argv. No command discovery,
// shell expansion, or interpolation of issue text, PR content or repository files.
func runLocalChecks(ctx context.Context, s *localforge.Store, rev localforge.Revision, specs []localforge.CheckSpec) error {
	if err := localforge.ValidateChecks(specs); err != nil {
		return err
	}
	if len(specs) == 0 {
		return nil
	}
	dir := filepath.Join(filepath.Dir(s.Repo.BareDir), "check-logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, spec := range specs {
		if err := runLocalCheck(ctx, s, rev, spec, dir); err != nil {
			return err
		}
	}
	return s.VerifyRevision(ctx, rev)
}

func runLocalCheck(ctx context.Context, s *localforge.Store, rev localforge.Revision, spec localforge.CheckSpec, dir string) error {
	log, err := os.CreateTemp(dir, "check-*.log")
	if err != nil {
		return err
	}
	defer log.Close()
	id, err := s.BeginCheck(ctx, rev, spec, log.Name())
	if err != nil {
		os.Remove(log.Name())
		return err
	}
	// A temporary independent clone lets tools write build artifacts without
	// touching user worktrees or requiring a forced worktree removal.
	work, err := os.MkdirTemp("", "tmux-ai-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if _, err = runOwnedCheckoutCommand(ctx, work, "git", "clone", "--no-checkout", "--local", "--no-hardlinks", "--", s.Repo.BareDir, "."); err != nil {
		return err
	}
	if _, err = runOwnedCheckoutCommand(ctx, work, "git", "checkout", "--detach", rev.Head); err != nil {
		return err
	}
	checkCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()
	command := exec.CommandContext(checkCtx, spec.Argv[0], spec.Argv[1:]...)
	command.Dir = work
	command.Stdout, command.Stderr = log, log
	for _, entry := range command.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			command.Env = append(command.Env, entry)
		}
	}
	setPRReviewCommandCancellation(command)
	runErr := command.Run()
	timedOut := errors.Is(checkCtx.Err(), context.DeadlineExceeded)
	code := -1
	if command.ProcessState != nil {
		code = command.ProcessState.ExitCode()
	}
	if runErr != nil {
		fmt.Fprintf(log, "\ncheck: %v\n", runErr)
	}
	if err := log.Close(); err != nil {
		return err
	}
	// Persist the failed attempt even when the parent was cancelled.
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := s.FinishCheck(saveCtx, id, code, timedOut); err != nil {
		return err
	}
	return ctx.Err()
}

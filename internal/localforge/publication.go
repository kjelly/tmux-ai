package localforge

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
)

// A worktree checked out from the private bare repository shares its
// owning repository's forge settings and SQLite database.
func sourceCommon(ctx context.Context, dir string) (string, error) {
	common, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(common)
	if filepath.Base(common) == "repo.git" && filepath.Base(parent) == storageName {
		return filepath.Dir(parent), nil
	}
	return common, nil
}

// Backend reads only the owning repository's private config. A standalone
// GitHub --repo invocation can run outside any checkout.
func Backend(ctx context.Context, dir string) (string, error) {
	common, err := sourceCommon(ctx, dir)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 128 || errors.Is(err, exec.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	name, err := git(ctx, dir, "config", "--file", filepath.Join(common, "config"), "--no-includes", "--get", "tmux-ai.forge")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if name == "" {
		return "", fmt.Errorf("empty tmux-ai.forge in %s", common)
	}
	return name, nil
}

// PublishHead creates a new bare branch, or advances an existing PR only
// when its recorded revision still matches the caller's snapshot.
func (s *Store) PublishHead(ctx context.Context, dir, branch string, n int, expected string) (string, error) {
	head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	if n == 0 {
		if branch == "" || expected != "" {
			return "", fmt.Errorf("%w: first publication needs --head only", ErrInput)
		}
		return head, s.Repo.Publish(ctx, dir, branch, "", head)
	}
	if branch != "" || expected == "" {
		return "", fmt.Errorf("%w: specify PR number and --expected-head <OID> only", ErrInput)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	r, err := readRecord(ctx, tx, "pr", n)
	if err != nil {
		return "", err
	}
	if r.State != "draft" && r.State != "ready" {
		return "", ErrTransition
	}
	if r.HeadOID != expected {
		return "", fmt.Errorf("%w: PR #%d head changed to %s", ErrConflict, n, r.HeadOID)
	}
	current, err := s.Repo.BranchOID(ctx, r.Head)
	if err != nil {
		return "", err
	}
	// If Git succeeded before an interrupted SQL commit, a retry can
	// reconcile the exact same commit without replaying the ref update.
	if current != head {
		if err = s.Repo.Publish(ctx, dir, r.Head, expected, head); err != nil {
			return "", err
		}
	} else if current != expected {
		if err = requireAncestor(ctx, s.Repo.BareDir, expected, current); err != nil {
			return "", err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE records SET head_oid=? WHERE kind='pr' AND head=? AND head_oid=? AND state IN ('draft','ready')", head, r.Head, expected); err != nil {
		return "", err
	}
	return head, tx.Commit()
}

// VerifyHead prevents use of a stale SQLite snapshot after a failed publication.
func (s *Store) VerifyHead(ctx context.Context, r Record) error {
	return s.Repo.verifyBranch(ctx, r.Head, r.HeadOID)
}

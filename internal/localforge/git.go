package localforge

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Branch names are short names. Always qualify them to avoid tag ambiguity.
func (r Repository) branchRef(ctx context.Context, branch string) (string, error) {
	ref := "refs/heads/" + branch
	if _, err := git(ctx, r.BareDir, "--git-dir=.", "check-ref-format", ref); err != nil || strings.HasPrefix(branch, "-") {
		return "", fmt.Errorf("invalid branch %q", branch)
	}
	return ref, nil
}

// BranchOID returns the current commit of a branch in the private store.
func (r Repository) BranchOID(ctx context.Context, branch string) (string, error) {
	ref, err := r.branchRef(ctx, branch)
	if err != nil {
		return "", err
	}
	return git(ctx, r.BareDir, "--git-dir=.", "rev-parse", "--verify", ref+"^{commit}")
}

func (r Repository) verifyBranch(ctx context.Context, branch, want string) error {
	oid, err := r.BranchOID(ctx, branch)
	if err != nil {
		return err
	}
	if oid != want {
		return fmt.Errorf("branch %q moved: expected %s, got %s; refresh the revision", branch, want, oid)
	}
	return nil
}

// Require an immutable, full commit ID even for SHA-256 repositories.
func verifyCommit(ctx context.Context, dir, oid string) error {
	if _, err := hex.DecodeString(oid); err != nil || len(oid) != 40 && len(oid) != 64 {
		return fmt.Errorf("invalid commit ID %q", oid)
	}
	got, err := git(ctx, dir, "--git-dir=.", "rev-parse", "--verify", oid+"^{commit}")
	if err != nil {
		return err
	}
	if got != oid {
		return fmt.Errorf("expected full commit ID, got %q", oid)
	}
	return nil
}

// Workspace is a detached worktree owned by this checkout. Keep its original
// directory identity so a replacement at the same path is never removed.
type Workspace struct {
	repo     Repository
	path     string
	original os.FileInfo
}

func (w *Workspace) Path() string { return w.path }

// Checkout pins a revision without checking a branch out of the user's repo.
func (r Repository) Checkout(ctx context.Context, branch, expectedOID string) (*Workspace, error) {
	if err := r.verifyBranch(ctx, branch, expectedOID); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "tmux-ai-forge-")
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		os.Remove(dir)
		return nil, err
	}
	if _, err := git(ctx, r.BareDir, "--git-dir=.", "worktree", "add", "--detach", dir, expectedOID); err != nil {
		os.Remove(dir) // only if still empty
		return nil, err
	}
	return &Workspace{repo: r, path: dir, original: info}, nil
}

// Remove asks Git to remove this worktree only. Keep dirty or locked work,
// and keep ignored files: Git would delete them without warning.
func (w *Workspace) Remove(ctx context.Context) error {
	current, err := os.Lstat(w.path)
	if err != nil {
		return err
	}
	if !os.SameFile(current, w.original) {
		return fmt.Errorf("checkout directory %q was replaced", w.path)
	}
	ignored, err := git(ctx, w.path, "status", "--porcelain=v1", "--ignored=matching", "--untracked-files=normal")
	if err != nil {
		return err
	}
	if ignored != "" {
		return fmt.Errorf("checkout contains ignored files; remove them before deleting %q", w.path)
	}
	_, err = git(ctx, w.repo.BareDir, "--git-dir=.", "worktree", "remove", w.path)
	return err
}

// transferCommit imports a revision between explicit Git directories (a
// damaged bare store must never fall back to its parent repo). A source-only
// refspec leaves destination refs untouched until the caller's checked write.
func transferCommit(ctx context.Context, to, from, oid string) error {
	_, err := git(ctx, to, "--git-dir=.", "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--no-auto-maintenance", "--", from, oid)
	return err
}

func requireAncestor(ctx context.Context, dir, old, next string) error {
	if _, err := git(ctx, dir, "--git-dir=.", "merge-base", "--is-ancestor", old, next); err != nil {
		return fmt.Errorf("cannot fast-forward from %s to %s; reconcile the branches first: %w", old, next, err)
	}
	return nil
}

// Publish copies the selected HEAD and atomically updates a non-base branch.
// Pass an empty expectedOld only when creating the branch.
func (r Repository) Publish(ctx context.Context, dir, branch, expectedOld, expectedNew string) error {
	ref, err := r.branchRef(ctx, branch)
	if err != nil {
		return err
	}
	if branch == r.Base {
		return fmt.Errorf("cannot publish directly to base %q", branch)
	}
	head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	if head != expectedNew {
		return fmt.Errorf("checkout HEAD moved: expected %s, got %s", expectedNew, head)
	}
	from, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if from != r.BareDir {
		if filepath.Join(from, storageName, "repo.git") != r.BareDir {
			return fmt.Errorf("cannot publish from a different repository")
		}
		if err := transferCommit(ctx, r.BareDir, from, head); err != nil {
			return err
		}
	}
	if expectedOld != "" {
		if err := r.verifyBranch(ctx, branch, expectedOld); err != nil {
			return err
		}
		if err := requireAncestor(ctx, r.BareDir, expectedOld, head); err != nil {
			return err
		}
	}
	// An empty old value explicitly requires a missing ref, including on races.
	if _, err := git(ctx, r.BareDir, "--git-dir=.", "update-ref", "--no-deref", ref, head, expectedOld); err != nil {
		return fmt.Errorf("publish %q failed; refresh the branch before retrying: %w", branch, err)
	}
	return nil
}

// Diff compares two pinned commits, even after the live branches advance.
func (r Repository) Diff(ctx context.Context, baseOID, headOID string) (string, error) {
	for _, oid := range []string{baseOID, headOID} {
		if err := verifyCommit(ctx, r.BareDir, oid); err != nil {
			return "", err
		}
	}
	return gitOutput(ctx, r.BareDir, "--git-dir=.", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--binary", baseOID, headOID, "--")
}

// FastForward explicitly brings the reviewed bare base back into a clean
// checkout of the source repository. Never switch branches or auto-stash.
func (r Repository) FastForward(ctx context.Context, dir, expectedBaseOID string) error {
	common, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if filepath.Join(common, storageName, "repo.git") != r.BareDir {
		return fmt.Errorf("checkout belongs to another repository")
	}
	ref, err := git(ctx, dir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || ref != "refs/heads/"+r.Base {
		return fmt.Errorf("check out base branch %q before updating", r.Base)
	}
	status, err := git(ctx, dir, "status", "--porcelain=v1", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	if status != "" {
		return fmt.Errorf("checkout is dirty; commit or stash changes before updating %q", r.Base)
	}
	if err := r.verifyBranch(ctx, r.Base, expectedBaseOID); err != nil {
		return err
	}
	if err := transferCommit(ctx, common, r.BareDir, expectedBaseOID); err != nil {
		return err
	}
	head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	if err := requireAncestor(ctx, common, head, expectedBaseOID); err != nil {
		return err
	}
	_, err = git(ctx, dir, "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", expectedBaseOID)
	return err
}

package localforge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

type MergeResult struct {
	OperationID string
	Revision
	Target string
}

// MergeGate reads the review ledger and trusted check policy while the writer
// lock is held. It must not call back into Store.
type MergeGate func(Revision) ([]CheckSpec, error)

func (s *Store) Merge(ctx context.Context, n int, gate MergeGate) (MergeResult, error) {
	return s.merge(ctx, n, gate, func(string) {})
}

func (s *Store) merge(ctx context.Context, n int, gate MergeGate, after func(string)) (MergeResult, error) {
	var intent MergeResult
	m, err := s.mergeStep(ctx, n, gate, &intent, after)
	if err != nil || intent.Target == "" {
		return m, err
	}
	after("intent")
	return s.mergeStep(ctx, n, gate, &intent, after)
}

// Reuse the append-only operation journal. Ordinary record requests have
// no Target field. Keep superseded attempts for diagnosis.
func lastMerge(ctx context.Context, tx *sql.Tx, n int) (MergeResult, error) {
	var m MergeResult
	var id, data string
	err := tx.QueryRowContext(ctx, `SELECT id,request FROM record_operations WHERE kind='pr' AND number=? AND id LIKE 'merge/%' AND json_type(request,'$.Target') IS NOT NULL ORDER BY rowid DESC LIMIT 1`, n).Scan(&id, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if err = json.Unmarshal([]byte(data), &m); err != nil {
		return m, err
	}
	if id != m.OperationID || m.PR != n || m.Target == "" {
		return m, ErrConflict
	}
	return m, nil
}

func (s *Store) mergeStep(ctx context.Context, n int, gate MergeGate, intent *MergeResult, after func(string)) (MergeResult, error) {
	var zero MergeResult
	expected := *intent
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	pr, err := readRecord(ctx, tx, "pr", n)
	if err != nil {
		return zero, err
	}
	m, err := lastMerge(ctx, tx, n)
	if err != nil {
		return zero, err
	}
	if expected != zero && expected != m {
		return zero, ErrRevisionChanged
	}
	dir := s.Repo.BareDir
	base, err := s.Repo.BranchOID(ctx, pr.Base)
	if err != nil {
		return zero, err
	}
	ref := fmt.Sprintf("refs/tmux-ai/merges/%d", n)
	marker, err := git(ctx, dir, "--git-dir=.", "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return zero, err
	}
	if m != zero {
		if m.RepoID != s.Repo.ID {
			return zero, ErrConflict
		}
		if err = verifyCommit(ctx, dir, m.Target); err != nil {
			return zero, err
		}
		parents, err := git(ctx, dir, "--git-dir=.", "show", "-s", "--format=%P", m.Target)
		if err != nil {
			return zero, err
		}
		if parents != m.Base+" "+m.Head {
			return zero, ErrConflict
		}
	}
	if marker != "" {
		if marker != m.Target || requireAncestor(ctx, dir, marker, base) != nil || pr.HeadOID != m.Head {
			return zero, fmt.Errorf("%w: inconsistent merge ref %s", ErrConflict, ref)
		}
		if pr.State == "merged" && pr.MergeOID == marker && pr.BaseOID == m.Base {
			return m, nil
		}
		if pr.State != "ready" || pr.MergeOID != "" {
			return zero, ErrConflict
		}
		return finishMerge(ctx, tx, m, after)
	}
	if pr.State == "merged" || pr.MergeOID != "" {
		return zero, fmt.Errorf("%w: missing %s", ErrConflict, ref)
	}
	if pr.State != "ready" {
		return zero, ErrTransition
	}
	if m != zero {
		if err = ensureUnmerged(ctx, dir, m.Target, base); err != nil {
			return zero, err
		}
	}
	head, err := s.Repo.BranchOID(ctx, pr.Head)
	if err != nil {
		return zero, err
	}
	rev := Revision{RepoID: s.Repo.ID, PR: n, Head: head, Base: base}
	if head != pr.HeadOID || expected != zero && expected.Revision != rev {
		return zero, ErrRevisionChanged
	}
	if gate == nil {
		return zero, ErrInput
	}
	specs, err := gate(rev)
	if err != nil {
		return zero, err
	}
	if err = validateMergeChecks(ctx, tx, rev, specs); err != nil {
		return zero, err
	}
	if expected == zero {
		*intent, err = prepareMerge(ctx, tx, dir, rev, m)
		return *intent, err
	}
	// Both short names were validated by BranchOID. Compare the live OIDs
	// under Git's own locks, including against writers outside SQLite.
	input := fmt.Sprintf("start\nverify refs/heads/%s %s\nupdate refs/heads/%s %s %s\ncreate %s %s\nprepare\ncommit\n", pr.Head, head, pr.Base, m.Target, base, ref, m.Target)
	if _, err = gitInput(ctx, dir, input, "--git-dir=.", "update-ref", "--no-deref", "--stdin"); err != nil {
		return zero, fmt.Errorf("verify refs before retrying merge %s: %w", m.OperationID, err)
	}
	after("git")
	return finishMerge(ctx, tx, m, after)
}

// prepareMerge only writes immutable objects in the bare repository. No
// checkout or user index is involved. Commit the intent before moving refs.
func prepareMerge(ctx context.Context, tx *sql.Tx, dir string, rev Revision, m MergeResult) (MergeResult, error) {
	var zero MergeResult
	n, head, base := rev.PR, rev.Head, rev.Base
	if m.Revision == rev {
		return m, nil
	}
	if err := ensureUnmerged(ctx, dir, head, base); err != nil {
		return zero, err
	}
	tree, err := gitInput(ctx, dir, "", "--git-dir=.", "merge-tree", "--write-tree", base, head)
	if err != nil {
		return zero, fmt.Errorf("cannot merge PR #%d, resolve conflicts and publish again: %w\n%s", n, err, strings.TrimSpace(tree))
	}
	target, err := git(ctx, dir, "--git-dir=.", "-c", "user.name=tmux-ai", "-c", "user.email=local@tmux-ai.invalid", "commit-tree", strings.TrimSpace(tree), "-p", base, "-p", head, "-m", fmt.Sprintf("Merge local PR #%d", n))
	if err != nil {
		return zero, err
	}
	m = MergeResult{OperationID: "merge/" + rand.Text(), Revision: rev, Target: target}
	data, err := json.Marshal(m)
	if err != nil {
		return zero, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO record_operations VALUES(?,?,'pr',?)", m.OperationID, string(data), n); err != nil {
		return zero, err
	}
	return m, tx.Commit()
}

func ensureUnmerged(ctx context.Context, dir, oid, base string) error {
	_, err := git(ctx, dir, "--git-dir=.", "merge-base", "--is-ancestor", oid, base)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: base already contains %s without completion ref", ErrConflict, oid)
}

func finishMerge(ctx context.Context, tx *sql.Tx, m MergeResult, after func(string)) (MergeResult, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE records SET state='merged',merge_oid=?,base_oid=? WHERE kind='pr' AND number=?", m.Target, m.Base, m.PR); err != nil {
		return MergeResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE records SET state='closed' WHERE kind='issue' AND state='open' AND number IN (SELECT issue FROM links WHERE pr=? AND relation='closes')`, m.PR); err != nil {
		return MergeResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return MergeResult{}, err
	}
	after("sqlite")
	return m, nil
}

func validateMergeChecks(ctx context.Context, tx *sql.Tx, rev Revision, specs []CheckSpec) error {
	// Without a policy file, retain required checks started by the runner.
	if specs == nil {
		rows, err := tx.QueryContext(ctx, `SELECT spec FROM local_checks WHERE id IN (SELECT max(id) FROM local_checks WHERE repo=? AND pr=? AND head=? AND base=? GROUP BY name)`, rev.RepoID, rev.PR, rev.Head, rev.Base)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			var spec CheckSpec
			if err = rows.Scan(&raw); err != nil {
				return err
			}
			if err = json.Unmarshal([]byte(raw), &spec); err != nil {
				return err
			}
			specs = append(specs, spec)
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	if err := ValidateChecks(specs); err != nil {
		return err
	}
	results, err := checkResults(ctx, tx, rev, specs)
	if err != nil {
		return err
	}
	for _, r := range results {
		if r.Blocks() {
			return fmt.Errorf("required check %q has not passed (log %s)", r.Name, strings.TrimSpace(r.Output))
		}
	}
	return nil
}

// RecoverCommitted can only finish the metadata of a merge that an agent
// already committed in Git. A nil gate prevents preparing or moving refs.
func (s *Store) RecoverCommitted(ctx context.Context, n int) (bool, error) {
	ref := fmt.Sprintf("refs/tmux-ai/merges/%d", n)
	oid, err := git(ctx, s.Repo.BareDir, "--git-dir=.", "for-each-ref", "--format=%(objectname)", ref)
	if err != nil || oid == "" {
		return false, err
	}
	_, err = s.mergeStep(ctx, n, nil, &MergeResult{}, func(string) {})
	return err == nil, err
}

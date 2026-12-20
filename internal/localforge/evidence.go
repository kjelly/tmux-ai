package localforge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const evidenceSchema = `
CREATE TABLE review_index (
 repo TEXT NOT NULL, pr INTEGER NOT NULL, round INTEGER NOT NULL,
 head TEXT NOT NULL, base TEXT NOT NULL,
 PRIMARY KEY(repo,pr,round)
);
CREATE INDEX review_by_revision ON review_index(repo,pr,head,base,round);
CREATE TABLE local_checks (
 id INTEGER PRIMARY KEY, repo TEXT NOT NULL, pr INTEGER NOT NULL,
 head TEXT NOT NULL, base TEXT NOT NULL, name TEXT NOT NULL,
 spec TEXT NOT NULL, output TEXT NOT NULL, exit_code INTEGER, timed_out INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX checks_by_revision ON local_checks(repo,pr,head,base,name,id);`

var ErrRevisionChanged = errors.New("local PR revision changed")

// Revision identifies evidence. Both commits come from live bare refs, not
// the creation-time snapshot stored on the PR.
type Revision struct {
	RepoID     string
	PR         int
	Head, Base string
}

func (s *Store) CurrentRevision(ctx context.Context, pr int) (Revision, error) {
	var head, base string
	err := s.db.QueryRowContext(ctx, "SELECT head,base FROM records WHERE kind='pr' AND number=?", pr).Scan(&head, &base)
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, fmt.Errorf("%w: PR #%d", ErrMissing, pr)
	}
	if err != nil {
		return Revision{}, err
	}
	h, err := s.Repo.BranchOID(ctx, head)
	if err != nil {
		return Revision{}, err
	}
	b, err := s.Repo.BranchOID(ctx, base)
	if err != nil {
		return Revision{}, err
	}
	return Revision{RepoID: s.Repo.ID, PR: pr, Head: h, Base: b}, nil
}

func (s *Store) VerifyRevision(ctx context.Context, rev Revision) error {
	current, err := s.CurrentRevision(ctx, rev.PR)
	if err != nil {
		return err
	}
	if current != rev {
		return fmt.Errorf("%w: expected %+v, live %+v", ErrRevisionChanged, rev, current)
	}
	return nil
}

type ReviewKey struct {
	Round      int
	Head, Base string
}

// IndexReviews projects the bounded review-rounds.json history into SQLite.
// Only IDs are indexed. A round is never an independent merge authorization.
// Replacing the projection also drops rounds trimmed from the ledger.
func (s *Store) IndexReviews(ctx context.Context, rev Revision, keys []ReviewKey) ([]int, error) {
	if err := s.VerifyRevision(ctx, rev); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM review_index WHERE repo=? AND pr=?", rev.RepoID, rev.PR); err != nil {
		return nil, err
	}
	for _, k := range keys {
		if _, err = tx.ExecContext(ctx, "INSERT INTO review_index(repo,pr,round,head,base) VALUES(?,?,?,?,?)", rev.RepoID, rev.PR, k.Round, k.Head, k.Base); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT round FROM review_index WHERE repo=? AND pr=? AND head=? AND base=? ORDER BY round", rev.RepoID, rev.PR, rev.Head, rev.Base)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		ids = append(ids, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, tx.Commit()
}

// CheckSpec comes exclusively from the operator. Its entire content forms
// part of the identity, including arguments, required status and deadline.
type CheckSpec struct {
	Name     string
	Argv     []string
	Required bool
	Timeout  time.Duration
}

func ValidateChecks(specs []CheckSpec) error {
	seen := make(map[string]bool)
	for _, spec := range specs {
		if strings.TrimSpace(spec.Name) == "" || seen[spec.Name] || len(spec.Argv) == 0 || !filepath.IsAbs(spec.Argv[0]) || spec.Timeout <= 0 {
			return fmt.Errorf("%w: check %q needs a unique name, absolute executable and positive timeout", ErrInput, spec.Name)
		}
		seen[spec.Name] = true
	}
	return nil
}

type CheckResult struct {
	Revision
	CheckSpec
	ID       int64
	Output   string
	ExitCode *int // nil until completion, -1 for start failure or termination
	TimedOut bool
}

func (r CheckResult) Blocks() bool {
	return r.Required && (r.ExitCode == nil || *r.ExitCode != 0 || r.TimedOut)
}

// BeginCheck supersedes an earlier pass before starting the process. While
// pending (including after interruption) a required run cannot count as passed.
func (s *Store) BeginCheck(ctx context.Context, rev Revision, spec CheckSpec, output string) (int64, error) {
	if err := ValidateChecks([]CheckSpec{spec}); err != nil {
		return 0, err
	}
	if err := s.VerifyRevision(ctx, rev); err != nil {
		return 0, err
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return 0, err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO local_checks(repo,pr,head,base,name,spec,output) VALUES(?,?,?,?,?,?,?)`, rev.RepoID, rev.PR, rev.Head, rev.Base, spec.Name, string(data), output)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *Store) FinishCheck(ctx context.Context, id int64, exitCode int, timedOut bool) error {
	result, err := s.db.ExecContext(ctx, "UPDATE local_checks SET exit_code=?,timed_out=? WHERE id=? AND repo=? AND exit_code IS NULL", exitCode, timedOut, id, s.Repo.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: check run %d missing or already finished", ErrConflict, id)
	}
	return nil
}

// CheckResults uses the latest started attempt, even if an older attempt
// completed later. A changed command or timeout needs fresh evidence.
func (s *Store) CheckResults(ctx context.Context, rev Revision, specs []CheckSpec) ([]CheckResult, error) {
	if err := ValidateChecks(specs); err != nil {
		return nil, err
	}
	if err := s.VerifyRevision(ctx, rev); err != nil {
		return nil, err
	}
	return checkResults(ctx, s.db, rev, specs)
}

func checkResults(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, rev Revision, specs []CheckSpec) ([]CheckResult, error) {
	var results []CheckResult
	for _, spec := range specs {
		r := CheckResult{Revision: rev, CheckSpec: spec}
		data, err := json.Marshal(spec)
		if err != nil {
			return nil, err
		}
		var recorded string
		err = db.QueryRowContext(ctx, `SELECT id,spec,output,exit_code,timed_out FROM local_checks
   WHERE repo=? AND pr=? AND head=? AND base=? AND name=? ORDER BY id DESC LIMIT 1`, rev.RepoID, rev.PR, rev.Head, rev.Base, spec.Name).Scan(&r.ID, &recorded, &r.Output, &r.ExitCode, &r.TimedOut)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if recorded != string(data) {
			r = CheckResult{Revision: rev, CheckSpec: spec}
		}
		results = append(results, r)
	}
	return results, nil
}

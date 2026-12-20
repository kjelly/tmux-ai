package localforge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const recordsSchema = `
CREATE TABLE records (
 kind TEXT NOT NULL, number INTEGER NOT NULL CHECK(number>0),
 title TEXT NOT NULL, body TEXT NOT NULL, state TEXT NOT NULL,
 base TEXT NOT NULL, head TEXT NOT NULL, base_oid TEXT NOT NULL, head_oid TEXT NOT NULL,
 merge_oid TEXT,
 PRIMARY KEY(kind,number),
 CHECK((kind='issue' AND state IN ('open','closed')) OR
       (kind='pr' AND state IN ('draft','ready','closed','merged') AND head<>base))
);
CREATE INDEX records_by_state ON records(kind,state,number);
CREATE TABLE links (
 pr INTEGER NOT NULL, issue INTEGER NOT NULL, relation TEXT NOT NULL CHECK(relation IN ('references','closes')),
 pr_kind TEXT NOT NULL DEFAULT 'pr' CHECK(pr_kind='pr'),
 issue_kind TEXT NOT NULL DEFAULT 'issue' CHECK(issue_kind='issue'),
 PRIMARY KEY(pr,issue),
 FOREIGN KEY(pr_kind,pr) REFERENCES records(kind,number),
 FOREIGN KEY(issue_kind,issue) REFERENCES records(kind,number)
);
CREATE INDEX links_by_issue ON links(issue,relation,pr);
CREATE TABLE comments (
 id INTEGER PRIMARY KEY, kind TEXT NOT NULL, number INTEGER NOT NULL, body TEXT NOT NULL,
 FOREIGN KEY(kind,number) REFERENCES records(kind,number)
);
CREATE INDEX comments_by_record ON comments(kind,number,id);
CREATE TABLE record_operations (
 id TEXT PRIMARY KEY, request TEXT NOT NULL, kind TEXT NOT NULL, number INTEGER NOT NULL,
 FOREIGN KEY(kind,number) REFERENCES records(kind,number)
);`

var (
	ErrMissing    = errors.New("not_found")
	ErrInput      = errors.New("invalid_input")
	ErrRef        = errors.New("invalid_ref")
	ErrTransition = errors.New("invalid_transition")
	ErrConflict   = errors.New("operation_conflict")
	ErrAmbiguous  = errors.New("ambiguous_pr")
)

type Store struct {
	db   *sql.DB
	Repo Repository
}

// Open never initializes a missing forge or changes the selected backend.
func Open(ctx context.Context, dir string) (*Store, error) {
	return openRecords(ctx, dir, false)
}

// OpenPreview cannot create or migrate the database, even in an older checkout.
func OpenPreview(ctx context.Context, dir string) (*Store, error) {
	return openRecords(ctx, dir, true)
}

func openRecords(ctx context.Context, dir string, preview bool) (*Store, error) {
	common, err := sourceCommon(ctx, dir)
	if err != nil {
		return nil, err
	}
	root := filepath.Join(common, storageName)
	if _, err = os.Stat(filepath.Join(root, "forge.db")); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: run tmux-ai forge init --base <branch>", ErrMissing)
	}
	var db *sql.DB
	if preview {
		uri := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(root, "forge.db")), RawQuery: "mode=ro&_pragma=busy_timeout(3000)"}
		db, err = sql.Open("sqlite", uri.String())
	} else {
		db, err = openDB(ctx, root, false)
	}
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, Repo: Repository{BareDir: filepath.Join(root, "repo.git")}}
	if err = db.QueryRowContext(ctx, "SELECT id,base FROM repository WHERE singleton=1").Scan(&s.Repo.ID, &s.Repo.Base); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *Store) Close() error { return s.db.Close() }

type Record struct {
	Kind     string    `json:"kind"`
	Number   int       `json:"number"`
	Title    string    `json:"title"`
	Body     string    `json:"body"`
	State    string    `json:"state"`
	Base     string    `json:"base,omitempty"`
	Head     string    `json:"head,omitempty"`
	BaseOID  string    `json:"baseOID,omitempty"`
	HeadOID  string    `json:"headOID,omitempty"`
	MergeOID string    `json:"mergeOID,omitempty"`
	Links    []Link    `json:"links,omitempty"`
	Comments []Comment `json:"comments,omitempty"`
}
type Link struct {
	PR       int    `json:"pr"`
	Issue    int    `json:"issue"`
	Relation string `json:"relation"`
}
type Comment struct {
	ID   int    `json:"id"`
	Body string `json:"body"`
}

const selectRecord = "SELECT kind,number,title,body,state,base,head,base_oid,head_oid,COALESCE(merge_oid,'') FROM records"

func scanRecord(row interface{ Scan(...any) error }) (Record, error) {
	var r Record
	err := row.Scan(&r.Kind, &r.Number, &r.Title, &r.Body, &r.State, &r.Base, &r.Head, &r.BaseOID, &r.HeadOID, &r.MergeOID)
	return r, err
}

func readRecord(ctx context.Context, tx *sql.Tx, kind string, n int) (Record, error) {
	r, err := scanRecord(tx.QueryRowContext(ctx, selectRecord+" WHERE kind=? AND number=?", kind, n))
	if errors.Is(err, sql.ErrNoRows) {
		return r, fmt.Errorf("%w: %s #%d", ErrMissing, kind, n)
	}
	return r, err
}

func (s *Store) List(ctx context.Context, kind, state string) ([]Record, error) {
	q := selectRecord + " WHERE kind=?"
	args := []any{kind}
	switch state {
	case "all":
	case "open":
		q += " AND state IN ('open','draft','ready')"
	case "closed", "draft", "ready", "merged":
		if kind == "issue" && state != "closed" {
			return nil, ErrInput
		}
		q += " AND state=?"
		args = append(args, state)
	default:
		return nil, fmt.Errorf("%w: unknown state %q", ErrInput, state)
	}
	rows, err := s.db.QueryContext(ctx, q+" ORDER BY number", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Record{}
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func details(ctx context.Context, tx *sql.Tx, r *Record) error {
	field := "issue"
	if r.Kind == "pr" {
		field = "pr"
	}
	links, err := tx.QueryContext(ctx, "SELECT pr,issue,relation FROM links WHERE "+field+"=? ORDER BY pr,issue", r.Number)
	if err != nil {
		return err
	}
	defer links.Close()
	for links.Next() {
		var l Link
		if err := links.Scan(&l.PR, &l.Issue, &l.Relation); err != nil {
			return err
		}
		r.Links = append(r.Links, l)
	}
	if err := links.Err(); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id,body FROM comments WHERE kind=? AND number=? ORDER BY id", r.Kind, r.Number)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c Comment
		if err := rows.Scan(&c.ID, &c.Body); err != nil {
			return err
		}
		r.Comments = append(r.Comments, c)
	}
	return rows.Err()
}

// ResolvePR returns only explicit closing links. A reference alone must never
// dispatch an agent or cause an issue to close.
func (s *Store) ResolvePR(ctx context.Context, issue int) (Record, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if _, err = readRecord(ctx, tx, "issue", issue); err != nil {
		return Record{}, err
	}
	return resolvePR(ctx, tx, issue)
}

func resolvePR(ctx context.Context, tx *sql.Tx, issue int) (Record, error) {
	rows, err := tx.QueryContext(ctx, `SELECT pr FROM links JOIN records ON kind='pr' AND number=pr
 WHERE issue=? AND relation='closes' AND state IN ('draft','ready') ORDER BY pr`, issue)
	if err != nil {
		return Record{}, err
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return Record{}, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return Record{}, err
	}
	switch len(ids) {
	case 0:
		return Record{}, fmt.Errorf("%w: no open closing PR for issue #%d", ErrMissing, issue)
	case 1:
		return readRecord(ctx, tx, "pr", ids[0])
	default:
		return Record{}, fmt.Errorf("%w: issue #%d has candidates %v", ErrAmbiguous, issue, ids)
	}
}

// Request is scoped to one repository. Operation IDs are shared by both kinds.
type Request struct {
	Kind, Action            string
	Number                  int
	Title, Body, Head, Base string
	Draft                   bool
	Closes, References      []int
}

func (s *Store) Apply(ctx context.Context, q Request, op string) (Record, error) {
	var zero Record
	if q.Kind != "issue" && q.Kind != "pr" {
		return zero, ErrInput
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	r, err := s.applyRecord(ctx, tx, q, op)
	if err != nil {
		return zero, err
	}
	if err = tx.Commit(); err != nil {
		return zero, err
	}
	return r, nil
}

func (s *Store) applyRecord(ctx context.Context, tx *sql.Tx, q Request, op string) (Record, error) {
	var zero Record
	var err error
	// BEGIN IMMEDIATE serializes number allocation and the check/insert pair.
	var request []byte
	if op != "" {
		request, err = json.Marshal(q)
		if err != nil {
			return zero, err
		}
		var prev string
		var n int
		err = tx.QueryRowContext(ctx, "SELECT request,number FROM record_operations WHERE id=?", op).Scan(&prev, &n)
		switch {
		case err == nil:
			if prev != string(request) {
				return zero, fmt.Errorf("%w: operation ID already used for a different request", ErrConflict)
			}
			q.Number, q.Action = n, "view"
		case !errors.Is(err, sql.ErrNoRows):
			return zero, err
		}
	}
	if q.Action == "create" {
		q.Number, err = s.create(ctx, tx, q)
		if err != nil {
			return zero, err
		}
	}
	r, err := readRecord(ctx, tx, q.Kind, q.Number)
	if err != nil {
		return zero, err
	}
	switch q.Action {
	case "view", "create":
	case "comment":
		if strings.TrimSpace(q.Body) == "" {
			return zero, fmt.Errorf("%w: provide --body", ErrInput)
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO comments(kind,number,body) VALUES(?,?,?)", q.Kind, q.Number, q.Body)
	case "close", "draft", "ready":
		next := q.Action
		if next == "close" {
			next = "closed"
		}
		if r.State == "closed" || r.State == "merged" || r.State == next || q.Kind == "issue" && next != "closed" {
			return zero, fmt.Errorf("%w: %s to %s", ErrTransition, r.State, next)
		}
		_, err = tx.ExecContext(ctx, "UPDATE records SET state=? WHERE kind=? AND number=?", next, q.Kind, q.Number)
		r.State = next
	default:
		return zero, ErrInput
	}
	if err != nil {
		return zero, err
	}
	if op != "" && q.Action != "view" {
		if _, err = tx.ExecContext(ctx, "INSERT INTO record_operations VALUES(?,?,?,?)", op, string(request), q.Kind, q.Number); err != nil {
			return zero, err
		}
	}
	if err = details(ctx, tx, &r); err != nil {
		return zero, err
	}
	return r, nil
}

func (s *Store) branchOID(ctx context.Context, name string) (string, error) {
	oid, err := s.Repo.BranchOID(ctx, name)
	if err != nil {
		return "", fmt.Errorf("%w: missing bare branch %q: %v", ErrRef, name, err)
	}
	return oid, nil
}

func (s *Store) create(ctx context.Context, tx *sql.Tx, q Request) (int, error) {
	if strings.TrimSpace(q.Title) == "" {
		return 0, fmt.Errorf("%w: provide --title", ErrInput)
	}
	state := "open"
	var baseOID, headOID string
	if q.Kind == "pr" {
		if q.Base == "" {
			q.Base = s.Repo.Base
		}
		if q.Head == q.Base || q.Head == "" {
			return 0, fmt.Errorf("%w: specify a distinct --head branch", ErrRef)
		}
		var err error
		if baseOID, err = s.branchOID(ctx, q.Base); err != nil {
			return 0, err
		}
		if headOID, err = s.branchOID(ctx, q.Head); err != nil {
			return 0, err
		}
		state = "ready"
		if q.Draft {
			state = "draft"
		}
	} else if q.Draft || q.Base != "" || q.Head != "" || len(q.Closes)+len(q.References) > 0 {
		return 0, ErrInput
	}
	var n int
	err := tx.QueryRowContext(ctx, `INSERT INTO records(kind,number,title,body,state,base,head,base_oid,head_oid)
 SELECT ?,COALESCE(MAX(number),0)+1,?,?,?,?,?,?,? FROM records WHERE kind=? RETURNING number`, q.Kind, q.Title, q.Body, state, q.Base, q.Head, baseOID, headOID, q.Kind).Scan(&n)
	if err != nil {
		return 0, err
	}
	seen := map[int]bool{}
	for _, group := range []struct {
		kind string
		ids  []int
	}{{"closes", q.Closes}, {"references", q.References}} {
		for _, i := range group.ids {
			if seen[i] {
				return 0, fmt.Errorf("%w: duplicate link to issue #%d", ErrInput, i)
			}
			seen[i] = true
			if _, err := readRecord(ctx, tx, "issue", i); err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO links(pr,issue,relation) VALUES(?,?,?)", n, i, group.kind); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

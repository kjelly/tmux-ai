package localforge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"
)

const claimSchema = `
CREATE TABLE task_claims (
 kind TEXT NOT NULL, number INTEGER NOT NULL, operation TEXT NOT NULL,
 pane TEXT NOT NULL, receipt TEXT NOT NULL, slot TEXT NOT NULL,
 owner TEXT NOT NULL, expires INTEGER NOT NULL, done INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(kind,number,operation),
 FOREIGN KEY(kind,number) REFERENCES records(kind,number)
);
CREATE UNIQUE INDEX pending_task ON task_claims(kind,number) WHERE done=0;
CREATE UNIQUE INDEX reserved_slot ON task_claims(slot) WHERE done=0;
CREATE UNIQUE INDEX reserved_pane ON task_claims(pane) WHERE done=0;
CREATE UNIQUE INDEX reserved_receipt ON task_claims(receipt) WHERE done=0;`

var (
	ErrClaimed     = errors.New("task or dispatch resource already claimed")
	ErrLeaseLost   = errors.New("task lease lost")
	ErrCompleted   = errors.New("operation already finished")
	ErrUnconfirmed = errors.New("prior dispatch unconfirmed")
	ErrTransient   = errors.New("temporary read failure")
)

type Task struct {
	Kind   string
	Number int
}

// Operation must identify the logical phase/round, stable across both entry
// points. Slot is the repository-wide capacity reservation.
type Reservation struct {
	Operation, Pane, Receipt, Slot string
}

type Claim struct {
	Task
	Reservation
	owner string
}

// Send may submit Enter exactly once. Confirm is read-only and checks the
// saved receipt/pane against the original operation. current can be a newly
// linked PR while the outstanding claim still belongs to its issue.
type Dispatcher interface {
	Send(context.Context, Claim, Record) error
	Confirm(context.Context, Claim, Record) (bool, error)
}

func transient(err error) bool {
	// The low byte is the SQLite primary result code, including extended BUSY/LOCKED variants.
	const busy, locked = 5, 6
	var se *sqlite.Error
	return errors.Is(err, ErrTransient) || errors.As(err, &se) && (se.Code()&255 == busy || se.Code()&255 == locked)
}

// RetryRead bounds transient polling by the current phase deadline.
func RetryRead(ctx context.Context, read func(context.Context) error) error {
	if _, ok := ctx.Deadline(); !ok {
		return fmt.Errorf("%w: phase deadline required", ErrInput)
	}
	for delay := 10 * time.Millisecond; ; delay = min(delay*2, 250*time.Millisecond) {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := read(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !transient(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// BEGIN IMMEDIATE serializes resolution, fencing and metadata writes. Keep
// SQLite's normal three-second busy handler out of short phase deadlines.
// Retry only rolled-back transactions, never Send or an uncertain commit.
func (s *Store) claimTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if _, ok := ctx.Deadline(); !ok {
		return fmt.Errorf("%w: phase deadline required", ErrInput)
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		return err
	}
	defer func() {
		if _, err := conn.ExecContext(context.Background(), "PRAGMA busy_timeout=3000"); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	var commitErr error
	err = RetryRead(ctx, func(ctx context.Context) error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		commitErr = tx.Commit()
		// A reader can still block the RESERVED -> EXCLUSIVE upgrade.
		// SQLITE_BUSY means COMMIT did not apply. modernc.org/sqlite rolls
		// this transaction back before returning. Retry only the DB work,
		// never the external dispatch or any ambiguous commit failure.
		var se *sqlite.Error
		if errors.As(commitErr, &se) && se.Code()&255 == 5 {
			busy := commitErr
			commitErr = nil
			return busy
		}
		return nil
	})
	if commitErr != nil {
		// SQLite can leave an active transaction on a failed COMMIT.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return errors.Join(err, commitErr)
	}
	return err
}

func activeRecord(ctx context.Context, tx *sql.Tx, t Task) (Record, error) {
	r, err := readRecord(ctx, tx, t.Kind, t.Number)
	if err != nil {
		return Record{}, err
	}
	if r.State == "closed" || r.State == "merged" {
		return Record{}, ErrTransition
	}
	if t.Kind == "issue" {
		pr, err := resolvePR(ctx, tx, t.Number)
		if !errors.Is(err, ErrMissing) {
			return pr, err
		}
	}
	return r, nil
}

// DispatchTask reserves before sending. A crash anywhere after the commit
// (including before Enter) requires confirmation, never a second submission.
// Unknown outcomes keep the reservation until reconciliation.
func (s *Store) DispatchTask(ctx context.Context, t Task, want Reservation, ttl time.Duration, d Dispatcher) (Claim, error) {
	return s.dispatchTask(ctx, t, want, ttl, d, false)
}

// ResumeTask never reserves new work. An expired claim must be reconciled
// before deciding what stage is next, even if its PR has since advanced.
func (s *Store) ResumeTask(ctx context.Context, t Task, ttl time.Duration, d Dispatcher) (Claim, error) {
	return s.dispatchTask(ctx, t, Reservation{}, ttl, d, true)
}

func (s *Store) dispatchTask(ctx context.Context, t Task, want Reservation, ttl time.Duration, d Dispatcher, resumeOnly bool) (Claim, error) {
	if ttl <= 0 || d == nil || !resumeOnly && (want.Operation == "" || want.Pane == "" || want.Receipt == "" || want.Slot == "") {
		return Claim{}, ErrInput
	}
	var c Claim
	var resume bool
	err := s.claimTx(ctx, func(tx *sql.Tx) error {
		current, err := activeRecord(ctx, tx, t)
		if err != nil {
			return err
		}
		c = Claim{Task: Task{current.Kind, current.Number}, Reservation: want, owner: rand.Text()}
		// A PR can appear between Enter and acknowledgement. Reconcile its
		// outstanding implementation first, even when entering via pr-loop.
		var expires int64
		err = tx.QueryRowContext(ctx, `SELECT kind,number,operation,pane,receipt,slot,expires
 FROM task_claims WHERE done=0 AND ((kind=? AND number=?) OR
 (?='pr' AND kind='issue' AND number IN (SELECT issue FROM links WHERE pr=? AND relation='closes')))
 ORDER BY kind,number LIMIT 1`, current.Kind, current.Number, current.Kind, current.Number).
			Scan(&c.Kind, &c.Number, &c.Operation, &c.Pane, &c.Receipt, &c.Slot, &expires)
		now := time.Now()
		resume = err == nil
		if resume {
			if expires > now.UnixNano() {
				return ErrClaimed
			}
			_, err = tx.ExecContext(ctx, `UPDATE task_claims SET owner=?, expires=? WHERE kind=? AND number=? AND done=0`, c.owner, now.Add(ttl).UnixNano(), c.Kind, c.Number)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if resumeOnly {
			return ErrMissing
		}
		var done bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_claims WHERE kind=? AND number=? AND operation=?)`, c.Kind, c.Number, c.Operation).Scan(&done)
		if err != nil {
			return err
		}
		if done {
			return ErrCompleted
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO task_claims(kind,number,operation,pane,receipt,slot,owner,expires)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, c.Kind, c.Number, c.Operation, c.Pane, c.Receipt, c.Slot, c.owner, now.Add(ttl).UnixNano())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrClaimed
		}
		return nil
	})
	if err != nil {
		return Claim{}, err
	}
	if resume {
		err = RetryRead(ctx, func(ctx context.Context) error {
			latest, err := s.currentClaim(ctx, c)
			if err != nil {
				return err
			}
			ok, err := d.Confirm(ctx, c, latest)
			if err != nil {
				return err
			}
			if !ok {
				return ErrUnconfirmed
			}
			return nil
		})
		if err != nil {
			return Claim{}, err
		}
	} else {
		// Recheck in case a closing PR appeared after reserving the issue.
		current, err := s.currentClaim(ctx, c)
		if err != nil {
			return Claim{}, err
		}
		if current.Kind != c.Kind || current.Number != c.Number {
			// Enter was never sent. Release this implementation slot for handoff.
			if err = s.Finish(ctx, c); err != nil {
				return Claim{}, err
			}
			return Claim{}, ErrCompleted
		}
		if err = d.Send(ctx, c, current); err != nil {
			return Claim{}, err
		}
	}
	if err = s.Renew(ctx, c, ttl); err != nil {
		return Claim{}, err
	}
	return c, nil
}

func (s *Store) currentClaim(ctx context.Context, c Claim) (Record, error) {
	var r Record
	err := s.claimTx(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, c, "done", 0); err != nil {
			return err
		}
		var err error
		r, err = activeRecord(ctx, tx, c.Task)
		return err
	})
	return r, err
}

func fence(ctx context.Context, tx *sql.Tx, c Claim, set string, value any) error {
	res, err := tx.ExecContext(ctx, "UPDATE task_claims SET "+set+`=? WHERE kind=? AND number=? AND operation=? AND owner=? AND done=0 AND expires>?`, value, c.Kind, c.Number, c.Operation, c.owner, time.Now().UnixNano())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrLeaseLost
	}
	return err
}

func (s *Store) Renew(ctx context.Context, c Claim, ttl time.Duration) error {
	if ttl <= 0 {
		return ErrInput
	}
	return s.claimTx(ctx, func(tx *sql.Tx) error { return fence(ctx, tx, c, "expires", time.Now().Add(ttl).UnixNano()) })
}

func (s *Store) Finish(ctx context.Context, c Claim) error {
	return s.claimTx(ctx, func(tx *sql.Tx) error { return fence(ctx, tx, c, "done", 1) })
}

// ApplyClaim couples the lease check and the idempotent effect in one
// transaction. A recovered owner reuses the same effect key.
func (s *Store) ApplyClaim(ctx context.Context, c Claim, effect string, q Request) (Record, error) {
	comment := q.Action == "comment" && q.Kind == c.Kind && q.Number == c.Number
	create := q.Action == "create" && c.Kind == "issue" && q.Kind == "pr" && len(q.Closes) == 1 && q.Closes[0] == c.Number
	if effect == "" || !(comment || create) {
		return Record{}, ErrInput
	}
	op := fmt.Sprintf("claim/%s/%d/%q/%q", c.Kind, c.Number, c.Operation, effect)
	var r Record
	err := s.claimTx(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, c, "done", 0); err != nil {
			return err
		}
		current, err := activeRecord(ctx, tx, c.Task)
		if err != nil {
			return err
		}
		if create && current.Kind == "pr" {
			r = current
			return nil
		}
		r, err = s.applyRecord(ctx, tx, q, op)
		if err != nil {
			return err
		}
		return fence(ctx, tx, c, "done", 0)
	})
	if err != nil {
		return Record{}, err
	}
	return r, nil
}

// ReleaseTerminal frees resources after a process died between the final
// state change and Finish. A terminal record can never be dispatched again.
func (s *Store) ReleaseTerminal(ctx context.Context, t Task) error {
	return s.claimTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE task_claims SET done=1 WHERE kind=? AND number=? AND done=0 AND expires<=? AND EXISTS(SELECT 1 FROM records WHERE kind=? AND number=? AND state IN ('merged','closed'))`, t.Kind, t.Number, time.Now().UnixNano(), t.Kind, t.Number)
		return err
	})
}

// CancelUnsent releases only the caller's reservation before submission.
// Never use it after Enter, including when delivery is ambiguous.
func (s *Store) CancelUnsent(ctx context.Context, c Claim) error {
	return s.claimTx(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, c, "done", 0); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM task_claims WHERE kind=? AND number=? AND operation=? AND owner=?", c.Kind, c.Number, c.Operation, c.owner)
		return err
	})
}

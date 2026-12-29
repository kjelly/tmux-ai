package cmd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// defaultMaxParallel is the number of write-capable loop items that may run
// at once for one GitHub repository when loop.max_parallel is not set.
const defaultMaxParallel = 2

// admissionPoll is how often a waiting runner checks for a free slot.
var admissionPoll = 250 * time.Millisecond

// A runner holds at most one lease: the item it is working on. Its slot stays
// charged through every phase, including a wait for a person, and is returned
// when the item ends, the runner exits or the runner is killed.
//
// Layout under <state>/admission/<host and repository ID>/:
//
//	gate.lock         short exclusive flock around every admission decision
//	lease-T.lock      flock held by the runner for as long as it holds lease T
//	lease-T.json      the lease record, replaced atomically by its owner
//	wait-T.lock       flock held by a runner waiting for a slot
//
// A flock disappears with its process, which says nothing about the tmux
// agents the process started. A lease whose runner is gone therefore keeps
// its slot until it is shown to be idle: it never dispatched, or every agent
// pane it recorded is gone, has exited or is idle.
type admissionRecord struct {
	Token      string
	JobID      string `json:",omitempty"`
	PID        int
	Limit      int
	Claims     []string
	Started    time.Time
	Dispatched bool
	Panes      []admissionPane `json:",omitempty"`
}

type admissionPane struct{ ID, Identity string }

type loopAdmission struct {
	dir, repo   string
	historyRepo string
	limit       int
	jobID       string
	// resume is set for an item run with --observe, which takes the earlier
	// runner's agent back: it replaces that runner's lease for the same item
	// instead of waiting behind it. takeOver holds the item's claims.
	resume   bool
	takeOver []string
	// probe reports whether an agent pane recorded by an earlier runner may
	// still be working. An error means that could not be determined.
	probe func(context.Context, admissionPane) (bool, error)

	token  string
	lock   *os.File
	record admissionRecord
}

var errAdmissionDuplicate = errors.New("is already claimed")

func newLoopAdmission(stateDir string, repo issueLoopRepository, limit int, jobID string) (*loopAdmission, error) {
	if limit <= 0 {
		limit = defaultMaxParallel
	}
	sum := sha256.Sum256([]byte(repo.admissionNamespace()))
	dir := filepath.Join(stateDir, "admission", hex.EncodeToString(sum[:8]))
	if err := prepareLoopDir(stateDir); err != nil {
		return nil, fmt.Errorf("admission control is unavailable: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("admission control is unavailable: %w", err)
	}
	return &loopAdmission{dir: dir, repo: repo.path, historyRepo: historyRepo(repo.selector()), limit: limit, jobID: jobID, probe: probeAdmissionPane}, nil
}

// probeAdmissionPane reports whether the agent in a recorded pane may still be
// working. It is shown to be stopped when the pane is gone, was reused, has
// exited, or is a shell or an agent sitting at its input prompt: non-interactive
// helpers instead report their child status over the run socket.
func probeAdmissionPane(ctx context.Context, pane admissionPane) (bool, error) {
	socket, _, ok := strings.Cut(pane.Identity, "\t")
	if !ok {
		return true, errors.New("pane has no recorded identity")
	}
	ex := tmux.NewExecutor()
	out, err := ex.ExecContext(ctx, "-S", socket, "display-message", "-p", "-t", pane.ID,
		loopPaneIdentity+"\t#{pane_dead}\t#{pane_in_mode}\t#{pane_current_command}\t#{"+loopRunOption+"}")
	if err != nil {
		if isTmuxServerAbsent(err) || strings.Contains(err.Error(), "can't find pane") {
			return false, nil
		}
		return true, err
	}
	fields := strings.SplitN(strings.TrimRight(out, "\n"), "\t", 7)
	if len(fields) != 7 {
		return true, fmt.Errorf("could not identify pane %s", pane.ID)
	}
	if strings.Join(fields[:3], "\t") != pane.Identity || fields[3] == "1" {
		return false, nil
	}
	// Helpers stay alive between turns. Their output (even a success line)
	// may be from a previous turn, and copy mode only hides the screen.
	if fields[6] != "" {
		pid, err := strconv.Atoi(fields[2])
		if err != nil || pid <= 0 {
			return true, fmt.Errorf("invalid PID for pane %s", pane.ID)
		}
		state := paneState{PID: pid, HasPID: true, runSocket: fields[6]}
		return state.runRequest(ctx, loopRunRequest{})
	}
	if fields[4] == "1" {
		return true, nil // a mode hides the screen
	}
	if isShellCommand(fields[5]) {
		return false, nil
	}
	screen, err := ex.ExecContext(ctx, "-S", socket, "capture-pane", "-p", "-t", pane.ID)
	if err != nil {
		return true, err
	}
	activity, _ := inspectPRPaneScreen(screen)
	return activity != prPanePrompt, nil
}

func (a *loopAdmission) path(name string) string { return filepath.Join(a.dir, name) }

// withGate runs fn while holding the repository's admission lock.
func (a *loopAdmission) withGate(ctx context.Context, fn func() error) error {
	for {
		gate, err := lockLoopFile(a.path("gate.lock"), syscall.LOCK_EX)
		if err == nil {
			defer gate.Close()
			return fn()
		}
		if !errors.Is(err, errLoopLocked) {
			return fmt.Errorf("admission control is unavailable: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stopSignal(ctx):
			return errLoopStopped
		case <-time.After(10 * time.Millisecond):
		}
	}
}

type admissionScan struct {
	leases       []admissionRecord
	orphans      []string
	blockingPane map[string]admissionPane // first unresolved pane per exited runner token
	waiters      int
	// inherited are an exited runner's leases that this runner replaces: a
	// resumed job's own, or the same item's under --observe. They hold no slot
	// of their own. Their locks stay held, and the files in place, until the
	// caller either takes them over or lets them go.
	inherited []inheritedLease
}

type inheritedLease struct {
	record admissionRecord
	path   string
	lock   *os.File
}

func (s admissionScan) unlock() {
	for _, lease := range s.inherited {
		lease.lock.Close()
	}
}

// scan reads every lease and waiter. It must run under the gate. An
// unreadable record fails the scan: capacity that cannot be counted is not
// handed out.
func (a *loopAdmission) scan(ctx context.Context) (admissionScan, error) {
	var result admissionScan
	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return result, fmt.Errorf("admission control is unavailable: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if token, ok := strings.CutPrefix(name, "wait-"); ok {
			token = strings.TrimSuffix(token, ".lock")
			if lock, err := lockLoopFile(a.path(name), syscall.LOCK_EX); err == nil {
				os.Remove(a.path("wait-" + token + ".lock"))
				lock.Close()
			} else if errors.Is(err, errLoopLocked) {
				result.waiters++
			}
			continue
		}
		token, ok := strings.CutPrefix(name, "lease-")
		if !ok || !strings.HasSuffix(token, ".json") {
			continue
		}
		token = strings.TrimSuffix(token, ".json")
		var record admissionRecord
		if err := readLoopJSON(a.path(name), &record); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return result, fmt.Errorf("admission record %s is unreadable: %w", name, err)
		}
		if record.Token != token || record.Limit <= 0 {
			return result, fmt.Errorf("admission record %s is invalid", name)
		}
		lock, err := lockLoopFile(a.path("lease-"+token+".lock"), syscall.LOCK_EX)
		switch {
		case err == nil:
			// Its runner is gone.
			if (record.JobID != "" && record.JobID == a.jobID) ||
				slices.ContainsFunc(record.Claims, func(c string) bool { return slices.Contains(a.takeOver, c) }) {
				result.inherited = append(result.inherited, inheritedLease{record, a.path(name), lock})
				continue
			}
			reclaim := !record.Dispatched
			if !reclaim && len(record.Panes) > 0 {
				reclaim = true
				for _, pane := range record.Panes {
					if alive, err := a.probe(ctx, pane); alive || err != nil {
						reclaim = false
						if result.blockingPane == nil {
							result.blockingPane = make(map[string]admissionPane)
						}
						result.blockingPane[token] = pane
						break
					}
				}
			}
			if reclaim {
				os.Remove(a.path(name))
				os.Remove(a.path("lease-" + token + ".lock"))
				lock.Close()
				continue
			}
			lock.Close()
			result.orphans = append(result.orphans, a.path(name))
		case errors.Is(err, errLoopLocked):
		default:
			return result, fmt.Errorf("admission control is unavailable: %w", err)
		}
		result.leases = append(result.leases, record)
	}
	return result, nil
}

func (s admissionScan) conflict(claims []string, except string) error {
	for _, lease := range s.leases {
		if lease.Token == except {
			continue
		}
		for _, claim := range claims {
			if !slices.Contains(lease.Claims, claim) {
				continue
			}
			if pane, ok := s.blockingPane[lease.Token]; ok {
				return fmt.Errorf("%s %w by an exited runner. %s", claim, errAdmissionDuplicate, pane.recoveryHint())
			}
			return fmt.Errorf("%s %w by another tmux-ai runner", claim, errAdmissionDuplicate)
		}
	}
	return nil
}

func (p admissionPane) recoveryHint() string {
	socket, _, ok := strings.Cut(p.Identity, "\t")
	id, prefix := strings.CutPrefix(p.ID, "%")
	if !ok || socket == "" || !prefix || id == "" || strings.Trim(id, "0123456789") != "" {
		return "Check the previous agent before retrying."
	}
	return fmt.Sprintf("On tmux server %q, switch to the pane to inspect it:\n  tmux switch-client -t %s\n"+
		"Only if the task has stopped, close the pane and retry:\n  tmux kill-pane -t %s", socket, p.ID, p.ID)
}

func (s admissionScan) limit(requested int) int {
	limit := requested
	for _, lease := range s.leases {
		limit = min(limit, lease.Limit)
	}
	return limit
}

// reason says why a runner was or was not admitted.
func (a *loopAdmission) reason(inUse, limit int, s admissionScan) string {
	text := fmt.Sprintf("%s: %d of %d write slots in use", a.repo, inUse, limit)
	if len(s.orphans) > 0 {
		text += fmt.Sprintf(" (%d held by an exited runner whose agents are not shown to be stopped; remove %s once they are)", len(s.orphans), s.orphans[0])
	}
	return text
}

// acquire waits for a slot for one batch item and returns once it holds it.
// claims name the item, and later its PR, so a second runner cannot work on
// the same one. onWait receives the reason each time it changes.
func (a *loopAdmission) acquire(ctx context.Context, claims []string, onWait func(string)) (string, error) {
	a.takeOver = nil
	if a.resume {
		a.takeOver = claims
	}
	var waitLock *os.File
	waitToken := newAdmissionToken()
	defer func() {
		if waitLock != nil {
			os.Remove(a.path("wait-" + waitToken + ".lock"))
			waitLock.Close()
		}
	}()
	last := ""
	for {
		var admitted bool
		var reason string
		err := a.withGate(ctx, func() error {
			scan, err := a.scan(ctx)
			if err != nil {
				return err
			}
			defer scan.unlock()
			if err := scan.conflict(claims, ""); err != nil {
				return err
			}
			limit := scan.limit(a.limit)
			// A replaced lease already counted: taking it over adds no slot.
			if len(scan.leases) < limit || len(scan.inherited) > 0 {
				admitted = true
				reason = "admitted, " + a.reason(len(scan.leases)+1, limit, scan)
				return a.create(claims, scan.inherited)
			}
			if waitLock == nil {
				if waitLock, err = lockLoopFile(a.path("wait-"+waitToken+".lock"), syscall.LOCK_EX); err != nil {
					return fmt.Errorf("admission control is unavailable: %w", err)
				}
				scan.waiters++
			}
			reason = fmt.Sprintf("waiting, %s; %d waiting", a.reason(len(scan.leases), limit, scan), scan.waiters)
			return nil
		})
		if err != nil {
			return "", err
		}
		if admitted {
			return reason, nil
		}
		if reason != last && onWait != nil {
			onWait(reason)
		}
		last = reason
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-stopSignal(ctx):
			return "", errLoopStopped
		case <-time.After(admissionPoll):
		}
	}
}

func newAdmissionToken() string {
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(token[:])
}

// create must run under the gate.
func (a *loopAdmission) create(claims []string, inherited []inheritedLease) error {
	token := newAdmissionToken()
	lock, err := lockLoopFile(a.path("lease-"+token+".lock"), syscall.LOCK_EX)
	if err != nil {
		return fmt.Errorf("admission control is unavailable: %w", err)
	}
	record := admissionRecord{Token: token, JobID: a.jobID, PID: os.Getpid(), Limit: a.limit,
		Claims: slices.Clone(claims), Started: time.Now()}
	// What the replaced runner dispatched is still out there: its agents and
	// claims move to this lease, so the slot stays held until they are idle.
	for _, old := range inherited {
		record.Dispatched = record.Dispatched || old.record.Dispatched
		for _, claim := range old.record.Claims {
			if !slices.Contains(record.Claims, claim) {
				record.Claims = append(record.Claims, claim)
			}
		}
		for _, pane := range old.record.Panes {
			if !slices.Contains(record.Panes, pane) {
				record.Panes = append(record.Panes, pane)
			}
		}
	}
	if err := saveLoopJSON(a.path("lease-"+token+".json"), record); err != nil {
		os.Remove(a.path("lease-" + token + ".lock"))
		lock.Close()
		return fmt.Errorf("admission control is unavailable: %w", err)
	}
	for _, old := range inherited {
		os.Remove(old.path)
		os.Remove(strings.TrimSuffix(old.path, ".json") + ".lock")
	}
	a.token, a.lock, a.record = token, lock, record
	return nil
}

func (a *loopAdmission) save() error {
	return saveLoopJSON(a.path("lease-"+a.token+".json"), a.record)
}

// bindClaim adds a claim, such as the PR an issue resolved to, to the held
// slot without taking another one. Another runner's claim to it is an error.
func (a *loopAdmission) bindClaim(ctx context.Context, claim string) error {
	if a == nil || a.token == "" || slices.Contains(a.record.Claims, claim) {
		return nil
	}
	return a.withGate(ctx, func() error {
		scan, err := a.scan(ctx)
		if err != nil {
			return err
		}
		defer scan.unlock()
		if err := scan.conflict([]string{claim}, a.token); err != nil {
			return err
		}
		a.record.Claims = append(a.record.Claims, claim)
		return a.save()
	})
}

// markDispatch records, before the runner starts an agent, that the slot may
// now be backed by work no flock can see.
func (a *loopAdmission) markDispatch() error {
	if a == nil || a.token == "" || a.record.Dispatched {
		return nil
	}
	a.record.Dispatched = true
	return a.save()
}

func (a *loopAdmission) recordPane(ctx context.Context, ex tmux.Executor, pane string) error {
	if a == nil || a.token == "" {
		return nil
	}
	identity, err := readLoopPaneIdentity(ctx, ex, pane)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(a.record.Panes, func(p admissionPane) bool { return p.ID == pane && p.Identity == identity }) {
		return nil
	}
	a.record.Panes = append(a.record.Panes, admissionPane{ID: pane, Identity: identity})
	return a.save()
}

// dispatchExternal records, before the runner sends work to a pane the user
// started, that the slot is backed by an agent no flock can see.
func (a *loopAdmission) dispatchExternal(ctx context.Context, ex tmux.Executor, pane string) error {
	if a == nil || a.token == "" {
		return nil
	}
	if err := a.markDispatch(); err != nil {
		return err
	}
	return a.recordPane(ctx, ex, pane)
}

// release returns the held slot. It is safe to call without one.
func (a *loopAdmission) release() {
	if a == nil || a.token == "" {
		return
	}
	os.Remove(a.path("lease-" + a.token + ".json"))
	os.Remove(a.path("lease-" + a.token + ".lock"))
	a.lock.Close()
	a.token, a.lock, a.record = "", nil, admissionRecord{}
}

// abandon is how an item that did not finish gives up its slot: cancelled or
// failed. Once an agent was dispatched it outlives the runner and a retry
// starts another one rather than finding it, so the slot stays on record and
// is judged like one a killed runner left, by scan.
func (a *loopAdmission) abandon() {
	if a == nil || a.token == "" {
		return
	}
	if !a.record.Dispatched {
		a.release()
		return
	}
	a.lock.Close()
	a.token, a.lock, a.record = "", nil, admissionRecord{}
}

// releaseJobLeases drops the leases an exited job left behind. The user has
// confirmed that the job's agents were inspected, so they no longer hold
// capacity.
func releaseJobLeases(stateDir, jobID string) error {
	dirs, err := filepath.Glob(filepath.Join(stateDir, "admission", "*", "lease-*.json"))
	if err != nil {
		return err
	}
	var errs []error
	for _, path := range dirs {
		var record admissionRecord
		if err := readLoopJSON(path, &record); err != nil || record.JobID != jobID {
			continue
		}
		lockPath := strings.TrimSuffix(path, ".json") + ".lock"
		lock, err := lockLoopFile(lockPath, syscall.LOCK_EX)
		if err != nil {
			continue // its runner is still alive
		}
		errs = append(errs, os.Remove(path))
		os.Remove(lockPath)
		lock.Close()
	}
	return errors.Join(errs...)
}

// admitItem takes a slot for the item, telling the user or the job record
// why it waits.
func (a *loopAdmission) admitItem(ctx context.Context, out io.Writer, options prLoopOptions, claims []string) error {
	if a == nil {
		return nil
	}
	var phase string
	progress := options.jobProgress
	if progress != nil {
		phase = progress.Phase
	}
	reason, err := a.acquire(ctx, claims, func(reason string) {
		fmt.Fprintf(out, "Admission: %s\n", reason)
		if progress != nil {
			progress.Phase = "admission " + reason
			_ = options.saveJobProgress()
		}
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Admission: %s\n", reason)
	if progress != nil && progress.Phase != phase {
		progress.Phase = phase
		return options.saveJobProgress()
	}
	return nil
}

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/llmore/tmux-ai/internal/tmux"
)

type draftTaskReceipt struct {
	Dir, Pane, Identity, Session, Checkout, CIDir string
	DraftEvent                                    string
	Isolated                                      bool
}

func (t *genericPRTask) canResumeDraftAfter(ctx context.Context, err error) bool {
	if t == nil || t.phase != prDraft || t.resumeReceipt == "" {
		return false
	}
	var queryErr *prQueryError
	return ctx.Err() != nil || errors.As(err, &queryErr) || errors.Is(err, errDraftReadyUpdate) || errors.Is(err, errPRPromptDelivery)
}

func draftPaneIdentity(ex tmux.Executor, pane string) (string, error) {
	return ex.Exec("display-message", "-p", "-t", pane, "#{socket_path}\n#{session_id}\n#{pane_pid}")
}

func (g *draftReadyGate) prepareDraftTaskReceipt(ctx context.Context, ex tmux.Executor, task *genericPRTask, managed *managedPRAgents) (save, rollback func() error, err error) {
	identity, err := draftPaneIdentity(ex, task.pane)
	if err != nil || strings.TrimSpace(identity) == "" {
		return nil, nil, fmt.Errorf("could not identify Draft pane %s", task.pane)
	}
	revision, err := readGenericPRRevision(ctx, g.url, g.number)
	if err != nil {
		return nil, nil, err
	}
	if revision.phase != prDraft {
		return nil, nil, fmt.Errorf("PR #%d changed phase before the Draft task could be saved", g.number)
	}
	receipt := draftTaskReceipt{Dir: task.dir, Pane: task.pane, Identity: identity, DraftEvent: revision.draftEvent}
	if managed != nil {
		receipt.Session, receipt.Checkout, receipt.Isolated = managed.session, managed.checkout, managed.ownedCheckout
		if managed.draftCI != nil {
			receipt.CIDir = managed.draftCI.dir
		}
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return nil, nil, err
	}
	path := filepath.Join(g.dir, "active-draft.json")
	previous, err := readGenericPRReport(path)
	if err != nil {
		return nil, nil, err
	}
	save = func() error {
		if err := atomicReplaceFile(path, data); err != nil {
			return err
		}
		task.resumeReceipt = path
		task.resumeDraftEvent = receipt.DraftEvent
		return nil
	}
	var old draftTaskReceipt
	if previous != nil && json.Unmarshal(previous, &old) == nil && old.Pane != "" && old.Identity != "" && old.DraftEvent == receipt.DraftEvent &&
		validDraftTempDir(old.Dir, "tmux-ai-pr-task-") {
		// Restoring a receipt does not authorize using the old pane. Resume
		// validates its live identity after tmux is reachable again.
		if received, err := os.Lstat(filepath.Join(old.Dir, "received")); err == nil && received.IsDir() {
			rollback = func() error {
				if err := atomicReplaceFile(path, previous); err != nil {
					return err
				}
				task.resumeReceipt = ""
				return nil
			}
		}
	}
	return save, rollback, nil
}

func (g *draftReadyGate) resumeDraftTask(ctx context.Context, ex tmux.Executor, pane string, managed *managedPRAgents, out io.Writer) (*genericPRTask, error) {
	path := filepath.Join(g.dir, "active-draft.json")
	data, err := readGenericPRReport(path)
	if err != nil {
		return nil, err
	}
	var receipt draftTaskReceipt
	if data == nil || json.Unmarshal(data, &receipt) != nil || (pane != "" && receipt.Pane != pane) ||
		!validDraftTempDir(receipt.Dir, "tmux-ai-pr-task-") {
		return nil, fmt.Errorf("PR #%d has no resumable Draft task; omit --observe to send a new task", g.number)
	}
	if received, err := os.Lstat(filepath.Join(receipt.Dir, "received")); err != nil || !received.IsDir() {
		return nil, fmt.Errorf("PR #%d saved Draft task has no receipt; inspect pane %s before retrying", g.number, receipt.Pane)
	}
	if _, err := nativePRPaneState(ex, receipt.Pane); err != nil {
		return nil, err
	}
	identity, err := draftPaneIdentity(ex, receipt.Pane)
	if err != nil || identity != receipt.Identity {
		return nil, fmt.Errorf("PR #%d Draft pane %s changed; omit --observe to send a new task", g.number, receipt.Pane)
	}
	revision, err := readGenericPRRevision(ctx, g.url, g.number)
	if err != nil {
		return nil, err
	}
	if revision.phase != prDraft || revision.draftEvent != receipt.DraftEvent {
		return nil, fmt.Errorf("PR #%d has a new Draft assignment; omit --observe to send a new task", g.number)
	}
	if managed != nil {
		if !strings.HasPrefix(receipt.Session, "$") || !filepath.IsAbs(receipt.Checkout) || receipt.Isolated != managed.options.IsolatedCheckout {
			return nil, fmt.Errorf("PR #%d saved Draft task does not match the managed checkout options", g.number)
		}
		if receipt.Isolated {
			cache, err := os.UserCacheDir()
			if err != nil || !privateChildDir(receipt.Checkout, filepath.Join(cache, "tmux-ai"), "pr-loop-") {
				return nil, fmt.Errorf("PR #%d saved Draft checkout is unavailable", g.number)
			}
		}
		if receipt.CIDir != "" {
			if !validDraftTempDir(receipt.CIDir, "tmux-ai-pr-ci-") {
				return nil, fmt.Errorf("PR #%d saved Draft CI task is unavailable", g.number)
			}
			managed.draftCI = &prDraftCI{dir: receipt.CIDir}
		}
		managed.checkout, managed.ownedCheckout, managed.checkedOutPR = receipt.Checkout, receipt.Isolated, g.number
		managed.session, managed.activePane = receipt.Session, receipt.Pane
		managed.panes = map[prPhase]string{prDraft: receipt.Pane}
	}
	fmt.Fprintf(out, "PR #%d: resumed Draft handoff from pane %s.\n", g.number, receipt.Pane)
	return &genericPRTask{dir: receipt.Dir, pane: receipt.Pane, number: g.number, phase: prDraft, url: g.url,
		resumeReceipt: path, resumeDraftEvent: receipt.DraftEvent, recordFinding: g.recordFinding}, nil
}

func validDraftTempDir(dir, prefix string) bool {
	root, err := filepath.Abs(os.TempDir())
	return err == nil && privateChildDir(dir, root, prefix)
}

func privateChildDir(dir, root, prefix string) bool {
	if !filepath.IsAbs(dir) || filepath.Dir(dir) != root || !strings.HasPrefix(filepath.Base(dir), prefix) {
		return false
	}
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm()&0o077 == 0
}

func (t *genericPRTask) forgetDraftTask(out io.Writer) {
	if t.resumeReceipt == "" {
		return
	}
	data, err := readGenericPRReport(t.resumeReceipt)
	var receipt draftTaskReceipt
	if err == nil && data != nil && json.Unmarshal(data, &receipt) == nil && receipt.Dir == t.dir {
		if err := os.Remove(t.resumeReceipt); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(out, "Could not remove Draft task receipt %q: %v\n", t.resumeReceipt, err)
		}
	}
}

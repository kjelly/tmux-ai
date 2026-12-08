package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const draftPaneIdentityFormat = "#{socket_path}|#{pid}|#{pane_id}|#{pane_pid}|#{session_id}"

type draftTaskRecord struct {
	URL, Pane, Identity      string
	TaskDir, CIDir           string
	Checkout, Session        string
	ReadyPane, ReadyIdentity string
	PromptHash               [sha256.Size]byte
	CheckoutSequence         int
	OwnedCheckout            bool
	Submitted                time.Time
}

type draftTaskRecovery struct {
	path   string
	lock   *os.File
	record *draftTaskRecord
}

func openDraftTaskRecovery(url string) (*draftTaskRecovery, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(cache, "tmux-ai-draft-tasks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(url))))
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("cannot acquire Draft task for %s; another runner may be monitoring it: %w", url, err)
	}
	recovery := &draftTaskRecovery{path: path, lock: lock}
	data, err := readGenericPRReport(path)
	if err == nil && data != nil {
		var record draftTaskRecord
		err = json.Unmarshal(data, &record)
		if err == nil {
			if record.URL != url || record.Submitted.IsZero() || record.Pane == "" || record.Identity == "" ||
				!validDraftTaskDir(record.TaskDir, "tmux-ai-pr-task-") ||
				record.CIDir != "" && !validDraftTaskDir(record.CIDir, "tmux-ai-pr-ci-") {
				err = errors.New("invalid saved Draft task")
			} else {
				recovery.record = &record
			}
		}
	}
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("load Draft task for %s: %w", url, err)
	}
	return recovery, nil
}

func validDraftTaskDir(path, prefix string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && strings.HasPrefix(filepath.Base(path), prefix)
}

func (r *draftTaskRecovery) save(record *draftTaskRecord) error {
	if record == nil {
		if err := os.Remove(r.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		r.record = nil
		return nil
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(r.path), ".draft-task-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), r.path); err != nil {
		return err
	}
	r.record = record
	return nil
}

func captureDraftPaneIdentity(ex tmux.Executor, pane string) (string, error) {
	out, err := ex.Exec("display-message", "-p", "-t", pane, draftPaneIdentityFormat)
	if err != nil {
		return "", err
	}
	identity := strings.TrimSpace(out)
	fields := strings.Split(identity, "|")
	if len(fields) != 5 || fields[0] == "" || fields[1] == "" || fields[2] != pane || fields[3] == "" || fields[4] == "" {
		return "", fmt.Errorf("could not identify Draft pane %s", pane)
	}
	return identity, nil
}

func draftPromptHash(dir string) ([sha256.Size]byte, error) {
	path := filepath.Join(dir, "prompt.txt")
	info, err := os.Lstat(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	if !info.Mode().IsRegular() {
		return [sha256.Size]byte{}, errors.New("saved prompt is not a regular file")
	}
	data, err := os.ReadFile(path)
	return sha256.Sum256(data), err
}

func (r *draftTaskRecord) restore(ex tmux.Executor, pane string, managed *managedPRAgents, number int) (*genericPRTask, error) {
	if (managed == nil) != (r.Session == "") || pane != "" && pane != r.Pane ||
		managed != nil && managed.options.IsolatedCheckout != r.OwnedCheckout {
		return nil, fmt.Errorf("saved Draft task for pane %s requires the original pane and checkout settings", r.Pane)
	}
	identity, err := captureDraftPaneIdentity(ex, r.Pane)
	if err != nil {
		return nil, fmt.Errorf("saved Draft pane %s is unavailable: %w", r.Pane, err)
	}
	if identity != r.Identity {
		return nil, fmt.Errorf("saved Draft pane %s has changed; inspect it before dispatching another task", r.Pane)
	}
	hash, err := draftPromptHash(r.TaskDir)
	if err != nil {
		return nil, fmt.Errorf("saved Draft task in pane %s: %w", r.Pane, err)
	}
	if hash != r.PromptHash {
		return nil, fmt.Errorf("saved Draft prompt for pane %s has changed", r.Pane)
	}
	if r.CIDir != "" {
		info, err := os.Lstat(r.CIDir)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("saved CI handoff directory for pane %s is unavailable", r.Pane)
		}
	}
	if managed != nil {
		managed.session, managed.activePane = r.Session, r.Pane
		managed.panes = map[prPhase]string{prDraft: r.Pane}
		if r.ReadyPane != "" {
			if identity, err := captureDraftPaneIdentity(ex, r.ReadyPane); err == nil && identity == r.ReadyIdentity && !readPaneState(ex, r.ReadyPane).Dead {
				managed.panes[prReady] = r.ReadyPane
			}
		}
		managed.checkout, managed.ownedCheckout, managed.checkedOutPR = r.Checkout, r.OwnedCheckout, number
		managed.checkoutSequence = r.CheckoutSequence
		managed.draftCI = draftCIFromRecord(r)
	}
	return &genericPRTask{dir: r.TaskDir, url: r.URL, number: number, phase: prDraft, pane: r.Pane}, nil
}

func draftCIFromRecord(record *draftTaskRecord) *prDraftCI {
	if record.CIDir == "" {
		return nil
	}
	return &prDraftCI{dir: record.CIDir}
}

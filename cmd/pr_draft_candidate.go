package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
)

const (
	draftVersionFile  = "draft-version.json"
	draftVerifiedFile = "verified.json"
	draftExpiredFile  = "draft-expired.txt"
)

var errDraftHandoff = errors.New("missing verified Draft handoff")

// A dispatch can precede the final push. Pin the forge version only when the
// author starts verification. The receipt digest also binds the pane, task
// directory, submission time and Draft assignment across --observe.
type draftVersion struct {
	draftReadyCandidate
	URL     string `json:"url"`
	Event   string `json:"draft_event"`
	Receipt string `json:"receipt"`
}

type draftVerification struct {
	Version  string `json:"version"`
	Verified string `json:"verified"`
	Disputed string `json:"disputed,omitempty"`
}

func init() {
	rootCmd.AddCommand(newDraftCandidateCommand())
}

func newDraftCandidateCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "draft-candidate", Short: "Pin and submit a GitHub Draft task for independent review",
		Long: `Run begin after the final push and before verifying the candidate. Check the
printed pushed HEAD and live base (baseRef.target.oid). After confirming the
checks for that version, run submit with --verified and an optional --disputed.
The runner stores one immutable pin and result per receipt. Task files are
read-back copies. Use the runner's TMPDIR and state root. Both steps are
repeatable for the same task and version. Neither marks the PR Ready. If the version changed, start
a fresh Draft task and recheck affected evidence.`}
	for _, action := range []string{"begin", "submit"} {
		var verified, disputed string
		sub := &cobra.Command{Use: action + " PR-URL TASK-DIR", Args: cobra.ExactArgs(2), Annotations: map[string]string{noLLMAnnotation: "true"},
			RunE: func(cmd *cobra.Command, args []string) error {
				number, err := strconv.Atoi(filepath.Base(args[0]))
				if err != nil || number <= 0 {
					return errors.New("expected a GitHub pull request URL")
				}
				if _, err := reviewRepoFromPRURL(args[0], number); err != nil {
					return err
				}
				gate, err := newDraftReadyGate(args[0], number)
				if err != nil {
					return err
				}
				return gate.draftCandidate(cmd.Context(), args[1], action, verified, disputed, cmd.OutOrStdout())
			}}
		sub.Short = "Pin the pushed HEAD, live base and Draft assignment before verification"
		if action == "submit" {
			sub.Short = "Submit results for the pinned version without copying SHAs"
			sub.Flags().StringVar(&verified, "verified", "", "Single-line summary of the checks confirmed for this version (required)")
			sub.Flags().StringVar(&disputed, "disputed", "", "Single-line rebuttal of a saved finding")
		}
		cmd.AddCommand(sub)
	}
	return cmd
}

func (g *draftReadyGate) activeDraft(dir string) (draftTaskReceipt, string, error) {
	data, err := readGenericPRReport(filepath.Join(g.dir, "active-draft.json"))
	if err != nil {
		return draftTaskReceipt{}, "", err
	}
	var r draftTaskReceipt
	if json.Unmarshal(data, &r) != nil || r.Dir != dir || r.Pane == "" || r.Identity == "" || !validDraftTempDir(dir, "tmux-ai-pr-task-") {
		return r, "", fmt.Errorf("PR #%d category=task repair=false has no matching active Draft task in %q. Check the PR URL and use the active prompt's command", g.number, dir)
	}
	if info, err := os.Lstat(filepath.Join(dir, "received")); err != nil || !info.IsDir() {
		return r, "", fmt.Errorf("PR #%d Draft task has no valid receipt", g.number)
	}
	return r, draftReceiptDigest(data), nil
}

// publishDraftRecord never replaces earlier evidence, even if two callers
// race. An identical retry also covers interruption after publication.
func publishDraftRecord(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data) > maxReportSize {
		return errors.New("the Draft record exceeds 4096 bytes")
	}
	if err := publishTaskResult(path, string(data), nil); err != nil {
		return err
	}
	got, err := readGenericPRReport(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(bytes.TrimSpace(got), data) {
		return fmt.Errorf("conflicting Draft record at %q; keep the original and inspect the active task", path)
	}
	return nil
}

// The task directory is an inbox. Only the runner's write-once state for this
// receipt can attest which revision was pinned or submitted. Keep that state
// when the task and its read-back copies are cleaned up. A recorded expiry is
// not an error here: checkPin holds the live revision needed to report it.
func (g *draftReadyGate) recordPath(id, name string) string {
	return filepath.Join(g.dir, id+"-"+name)
}

func (g *draftReadyGate) pinnedVersion(id, event string) (draftVersion, []byte, error) {
	var v draftVersion
	if id == "" {
		return v, nil, nil
	}
	data, err := readGenericPRReport(g.recordPath(id, draftVersionFile))
	if err != nil || data == nil {
		return v, nil, err
	}
	if json.Unmarshal(data, &v) != nil || !v.matches(g, id, event) {
		return v, nil, errors.New("invalid or superseded Draft verification snapshot")
	}
	return v, data, nil
}

func (g *draftReadyGate) recoveryCommand(observe bool) string {
	repo, err := reviewRepoFromPRURL(g.url, g.number)
	if err != nil {
		return "rerun the original loop with its original options"
	}
	cmd := fmt.Sprintf("tmux-ai pr-loop %d --repo %s", g.number, shellQuote(repo))
	if observe {
		cmd += " --observe"
	}
	return cmd + " (include the original agent or pane options)"
}

func (g *draftReadyGate) checkPin(v draftVersion, rev genericPRRevision, queryErr error) error {
	if queryErr != nil {
		return fmt.Errorf("category=query repair=false expected phase=draft HEAD=%s live base=%s; actual phase=%s HEAD=%s live base=%s. Retry the failed command once the query succeeds or resume with %s: %w",
			knownRevisionField(v.Head), knownRevisionField(v.Base), knownRevisionField(string(rev.phase)), knownRevisionField(rev.head), knownRevisionField(rev.base), g.recoveryCommand(true), queryErr)
	}
	// A recorded invalidation is final: the version stays unusable even when a
	// force-push back makes the live revision match it again.
	if v.Receipt != "" {
		expired, err := readGenericPRReport(g.recordPath(v.Receipt, draftExpiredFile))
		if err != nil {
			return err
		}
		if expired != nil {
			return &draftRevisionChangedError{number: g.number, want: prDraft, head: v.Head, base: v.Base, actual: rev, recorded: singleLine(string(expired))}
		}
	}
	err := g.verifyRevision(rev, prDraft, v.draftReadyCandidate)
	if err == nil && rev.draftEvent != v.Event {
		err = fmt.Errorf("PR #%d %w (earlier assignment). category=assignment repair=false expected phase=draft HEAD=%s live base=%s event=%q; actual phase=%s HEAD=%s live base=%s event=%q",
			g.number, errDraftAssignmentChanged, v.Head, v.Base, v.Event, rev.phase, rev.head, rev.base, rev.draftEvent)
	}
	if err == nil {
		return nil
	}
	err = fmt.Errorf("%w If still Draft, stop the old task and revalidate with %s", err, g.recoveryCommand(false))
	// Never revive a pin after an observed change, even after a force-push back.
	expiryErr := publishTaskResult(g.recordPath(v.Receipt, draftExpiredFile), err.Error(), nil)
	// An observed change also retires the cached pass, even if the branch is
	// subsequently pushed back to the old commit.
	if g.acceptanceKey != "" {
		r, readErr := g.readAcceptance(v.draftReadyCandidate, g.acceptanceKey)
		if readErr != nil {
			return errors.Join(err, expiryErr, readErr)
		}
		if r.passed() {
			r.Result = "version_changed"
			return errors.Join(err, expiryErr, g.saveAcceptance(r, nil))
		}
	}
	return errors.Join(err, expiryErr)
}

// A poll or the reviewer's final recheck can be the first to see a new
// HEAD or live base. Only replace the active task for the same Draft
// assignment, and only after its expiry was recorded successfully.
func (g *draftReadyGate) canRevalidateDraft(task *genericPRTask, cause error) (bool, error) {
	var changed *draftRevisionChangedError
	if !errors.As(cause, &changed) || changed.want != prDraft || changed.actual.phase != prDraft ||
		changed.actual.draftEvent != task.resumeDraftEvent {
		return false, nil
	}
	return g.supersededDraftTask(task)
}

func (g *draftReadyGate) supersededDraftTask(task *genericPRTask) (bool, error) {
	if task == nil || task.phase != prDraft || task.readyAccepted || task.receiptDigest == "" || task.resumeReceipt == "" {
		return false, nil
	}
	_, id, err := g.activeDraft(task.dir)
	if err != nil || id != task.receiptDigest {
		return false, nil
	}
	expired, err := readGenericPRReport(g.recordPath(id, draftExpiredFile))
	if err != nil || expired == nil {
		return false, err
	}
	return true, nil
}

func knownRevisionField(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func (g *draftReadyGate) draftCandidate(ctx context.Context, dir, action, verified, disputed string, out io.Writer) error {
	receipt, id, err := g.activeDraft(dir)
	if err != nil {
		return err
	}
	g.acceptanceKey = receipt.AcceptanceKey
	if !receipt.BoundCandidate {
		expired, err := readGenericPRReport(filepath.Join(dir, draftExpiredFile))
		if err != nil {
			return err
		}
		if expired != nil {
			return errors.New("expired legacy Draft task. Start a fresh task without --observe")
		}
	}
	version, saved, err := g.pinnedVersion(id, receipt.DraftEvent)
	if err != nil {
		return err
	}
	if saved == nil && action != "begin" {
		return errors.New("run draft-candidate begin before verifying this task")
	}
	rev, err := readGenericPRRevision(ctx, g.url, g.number)
	if err == nil {
		err = g.validateRevision(rev)
	}
	if saved == nil {
		version = draftVersion{draftReadyCandidate{g.number, rev.head, rev.base}, g.url, receipt.DraftEvent, id}
	}
	if err := g.checkPin(version, rev, err); err != nil {
		return err
	}
	if _, current, err := g.activeDraft(dir); err != nil {
		return err
	} else if current != id {
		return errDraftAssignmentChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	name, record := draftVersionFile, any(version)
	if action == "submit" {
		if receipt.AcceptanceKey != "" {
			result, err := g.requireAcceptance(version.draftReadyCandidate, receipt.AcceptanceKey)
			if err != nil {
				return err
			}
			fmt.Fprintln(out, result.summary())
		}
		report := draftVerification{candidateSubmission(dir, saved), verified, disputed}
		if !report.valid() {
			return errors.New("supply --verified with a single-line verification summary and keep --disputed on one line")
		}
		name, record = draftVerifiedFile, report
	}
	if err := publishDraftRecord(g.recordPath(id, name), record); err != nil {
		return err
	}
	// A crash or task cleanup here cannot lose or change a committed result.
	if err := publishDraftRecord(filepath.Join(dir, name), record); err != nil {
		if _, writeErr := fmt.Fprintf(out, "Runner saved %s. Could not publish task copy: %v\n", name, err); writeErr != nil {
			return writeErr
		}
	}
	_, err = fmt.Fprintf(out, "%s %s phase=draft HEAD=%s live base=%s Draft event=%q\n", action, g.url, rev.head, rev.base, rev.draftEvent)
	return err
}

func (v draftVersion) matches(g *draftReadyGate, id, event string) bool {
	return id != "" && v.valid(g.number) && v.URL == g.url && v.Receipt == id && v.Event == event
}

func (r draftVerification) valid() bool {
	return strings.TrimSpace(r.Verified) != "" && strings.IndexFunc(r.Verified+r.Disputed, unicode.IsControl) < 0
}

func draftReceiptDigest(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type draftCandidateReport struct {
	candidate draftReadyCandidate
	data      []byte
	verified  string
	original  bool
	conflict  draftReadyCandidate
}

// A verified submission is independent of the legacy, hand-written ready.json.
// Never infer which revision was tested from a dispatch or a current query.
func (g *draftReadyGate) candidateReport(task *genericPRTask) (draftCandidateReport, error) {
	var result draftCandidateReport
	legacy, err := readGenericPRReport(filepath.Join(task.dir, readyCandidateFile))
	if err != nil {
		return result, err
	}
	if legacy != nil && (json.Unmarshal(legacy, &result.candidate) != nil || !result.candidate.valid(g.number)) {
		return result, fmt.Errorf("PR #%d Draft pane %s submitted an invalid Ready candidate", g.number, task.pane)
	}
	data, err := readGenericPRReport(g.recordPath(task.receiptDigest, draftVerifiedFile))
	if err != nil {
		return result, err
	}
	// A submit publishes its pin first. Read in reverse order to avoid
	// seeing a complete result without its pin during concurrent publication.
	version, versionData, err := g.pinnedVersion(task.receiptDigest, task.resumeDraftEvent)
	if err != nil {
		return result, err
	}
	if data == nil {
		if versionData == nil && !task.boundCandidate {
			return g.legacyCandidate(task, result, legacy)
		}
		if legacy == nil {
			return result, nil
		}
		if err := g.saveOriginalCandidate(task, legacy); err != nil {
			return result, errors.Join(errDraftHandoff, err)
		}
		return result, fmt.Errorf("%w: category=unverified repair=false. ready.json has no bound verification. Run %s, confirm checks for the pinned version and run %s --verified '<results>' before --observe", errDraftHandoff, task.candidateCommand("begin"), task.candidateCommand("submit"))
	}
	var report draftVerification
	if versionData == nil ||
		json.Unmarshal(data, &report) != nil || !report.valid() || report.Version != candidateSubmission(task.dir, versionData) {
		return result, fmt.Errorf("PR #%d invalid or superseded Draft verification; inspect the active task before restarting", g.number)
	}
	if legacy != nil && result.candidate != version.draftReadyCandidate {
		if err := g.saveOriginalCandidate(task, legacy); err != nil {
			return result, err
		}
		result.conflict = result.candidate
	}
	result.candidate, result.data, result.verified = version.draftReadyCandidate, data, report.Verified
	return result, nil
}

func (g *draftReadyGate) legacyCandidate(task *genericPRTask, result draftCandidateReport, legacy []byte) (draftCandidateReport, error) {
	// Legacy receipts may use a matching ready.json. Never downgrade a
	// two-step submission from an older runner to a bare legacy report.
	for _, name := range []string{draftVersionFile, draftVerifiedFile, draftExpiredFile} {
		old, err := readGenericPRReport(filepath.Join(task.dir, name))
		if err != nil {
			return result, err
		}
		if old != nil {
			return result, fmt.Errorf("%w: old %s needs fresh verification with %s and submit before --observe", errDraftHandoff, name, task.candidateCommand("begin"))
		}
	}
	if legacy == nil {
		return result, nil
	}
	if task.receiptDigest != "" {
		original, err := readGenericPRReport(g.originalCandidate(task))
		if err != nil {
			return result, err
		}
		if original != nil {
			result.candidate = draftReadyCandidate{}
			if json.Unmarshal(original, &result.candidate) != nil || !result.candidate.valid(g.number) {
				return result, errors.New("invalid archived Draft candidate")
			}
			result.original = true
			legacy = original
		}
	}
	result.data = legacy
	return result, nil
}

func (g *draftReadyGate) originalCandidate(task *genericPRTask) string {
	return filepath.Join(g.dir, "original-ready-"+task.receiptDigest+".json")
}

func (g *draftReadyGate) saveOriginalCandidate(task *genericPRTask, data []byte) error {
	return publishTaskResult(g.originalCandidate(task), string(data), nil)
}

func (g *draftReadyGate) legacyMismatch(task *genericPRTask, data []byte, change error) error {
	if err := g.saveOriginalCandidate(task, data); err != nil {
		return errors.Join(errDraftHandoff, change, err)
	}
	return fmt.Errorf("%w: %w. Legacy ready.json cannot prove prior verification. Original saved at %q. Run %s, confirm affected checks, then %s --verified '<results>' and resume the original loop with --observe", errDraftHandoff, change, g.originalCandidate(task), task.candidateCommand("begin"), task.candidateCommand("submit"))
}

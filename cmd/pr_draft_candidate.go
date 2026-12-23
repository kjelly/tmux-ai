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
Use the runner's TMPDIR and state root. Both steps are repeatable for the same
task and version. Neither marks the PR Ready. If the version changed, start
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
		return r, "", fmt.Errorf("PR #%d has no matching active Draft task in %q", g.number, dir)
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

func (g *draftReadyGate) draftCandidate(ctx context.Context, dir, action, verified, disputed string, out io.Writer) error {
	receipt, id, err := g.activeDraft(dir)
	if err != nil {
		return err
	}
	if err := draftExpiry(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, draftVersionFile)
	saved, err := readGenericPRReport(path)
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
	if err != nil {
		return err
	}
	if _, current, err := g.activeDraft(dir); err != nil {
		return err
	} else if current != id {
		return errDraftAssignmentChanged
	}
	var version draftVersion
	if saved == nil {
		version = draftVersion{draftReadyCandidate{g.number, rev.head, rev.base}, g.url, receipt.DraftEvent, id}
	} else if json.Unmarshal(saved, &version) != nil || !version.matches(g, id, receipt.DraftEvent) {
		return errors.New("invalid or superseded Draft verification snapshot")
	}
	if err := g.verifyRevision(rev, prDraft, version.draftReadyCandidate); err != nil {
		return expireDraftVersion(dir, err)
	}
	if rev.draftEvent != receipt.DraftEvent {
		return expireDraftVersion(dir, fmt.Errorf("PR #%d %w (expected event %q, actual %q)", g.number, errDraftAssignmentChanged, receipt.DraftEvent, rev.draftEvent))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if action == "begin" {
		if err := publishDraftRecord(path, version); err != nil {
			return err
		}
	} else {
		report := draftVerification{candidateSubmission(dir, saved), verified, disputed}
		if !report.valid() {
			return errors.New("supply --verified with a single-line verification summary and keep --disputed on one line")
		}
		if err := publishDraftRecord(filepath.Join(dir, draftVerifiedFile), report); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "%s %s phase=draft HEAD=%s live base=%s Draft event=%q\n", action, g.url, rev.head, rev.base, rev.draftEvent)
	return err
}

// A failed submit must wake the runner even when the author has no
// candidate to publish. A later force-push back cannot revive that evidence.
func expireDraftVersion(dir string, cause error) error {
	err := fmt.Errorf("%w Start a fresh task without --observe if still Draft", cause)
	return errors.Join(err, publishTaskResult(filepath.Join(dir, draftExpiredFile), err.Error(), nil))
}

func draftExpiry(dir string) error {
	data, err := readGenericPRReport(filepath.Join(dir, draftExpiredFile))
	if err != nil || data == nil {
		return err
	}
	return fmt.Errorf("expired Draft verification: %s", singleLine(string(data)))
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
}

// A verified submission is independent of the legacy, hand-written ready.json.
// Never infer which revision was tested from a dispatch or a current query.
func (g *draftReadyGate) candidateReport(task *genericPRTask) (draftCandidateReport, error) {
	var result draftCandidateReport
	if err := draftExpiry(task.dir); err != nil {
		return result, err
	}
	legacy, err := readGenericPRReport(filepath.Join(task.dir, readyCandidateFile))
	if err != nil {
		return result, err
	}
	if legacy != nil && (json.Unmarshal(legacy, &result.candidate) != nil || !result.candidate.valid(g.number)) {
		return result, fmt.Errorf("PR #%d Draft pane %s submitted an invalid Ready candidate", g.number, task.pane)
	}
	data, err := readGenericPRReport(filepath.Join(task.dir, draftVerifiedFile))
	if err != nil || data == nil && legacy == nil {
		return result, err
	}
	versionData, err := readGenericPRReport(filepath.Join(task.dir, draftVersionFile))
	if err != nil {
		return result, err
	}
	if data == nil {
		// Once verification starts, only its bound submission is eligible.
		if versionData != nil {
			return result, fmt.Errorf("%w: ready.json has no bound verification. Confirm checks for the pinned version and run %s --verified '<results>' before --observe", errDraftHandoff, task.candidateCommand("submit"))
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
	var version draftVersion
	var report draftVerification
	if json.Unmarshal(versionData, &version) != nil || !version.matches(g, task.receiptDigest, task.resumeDraftEvent) ||
		json.Unmarshal(data, &report) != nil || !report.valid() || report.Version != candidateSubmission(task.dir, versionData) {
		return result, fmt.Errorf("PR #%d invalid or superseded Draft verification; inspect the active task before restarting", g.number)
	}
	if legacy != nil && result.candidate != version.draftReadyCandidate {
		if err := g.saveOriginalCandidate(task, legacy); err != nil {
			return result, err
		}
		if g.out != nil {
			if _, err := fmt.Fprintf(g.out, "PR #%d: ignored conflicting ready.json (phase=draft HEAD=%s live base=%s). Using the separately verified submission (phase=draft HEAD=%s live base=%s). Original saved at %q.\n", g.number, result.candidate.Head, result.candidate.Base, version.Head, version.Base, g.originalCandidate(task)); err != nil {
				return result, err
			}
		}
	}
	return draftCandidateReport{candidate: version.draftReadyCandidate, data: data, verified: report.Verified}, nil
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

package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// reviewRoundsFile keeps the outcome of each independent Draft review round so
// that a later run, or a person taking over, can see which HEAD and live base
// were reviewed, which evidence was verified and what remains to be done.
// The record never authorizes a transition: approved.json and GitHub do.
const reviewRoundsFile = "review-rounds.json"

// maxReviewRounds bounds the saved history; the oldest rounds are dropped.
const maxReviewRounds = 50

// maxReviewRoundsSize bounds the history file read back from disk.
const maxReviewRoundsSize = 1 << 20

type reviewOutcome string

const (
	// reviewPassed: the reviewer approved and the runner verified the checks.
	reviewPassed reviewOutcome = "passed"
	// reviewNeedsFix: the independent reviewer rejected the candidate with a
	// blocking finding. Only these rounds count as blocking reviews.
	reviewNeedsFix reviewOutcome = "needs_fix"
	// reviewFindingsChanged: the reviewer approved, but a finding saved after
	// the review started invalidated the approval. The candidate was never
	// rejected: the Draft agent addresses the newer finding and the
	// submission is reviewed again. It neither counts as a blocking round nor
	// ends the streak.
	reviewFindingsChanged reviewOutcome = "findings_changed"
	// reviewRevisionChanged: the PR HEAD, live base or Draft assignment moved
	// while the round ran, so its evidence does not apply to the live revision.
	reviewRevisionChanged reviewOutcome = "revision_changed"
	// reviewAborted: the round ended without a usable verdict or evidence.
	reviewAborted reviewOutcome = "aborted"
)

type reviewRound struct {
	ReviewerSkills *dispatchSkills `json:"reviewer_skills,omitempty"`
	Timing         *reviewTiming   `json:"timing,omitempty"`
	reviewElapsed  string          // live output only
	PRURL          string          `json:"pr_url,omitempty"`
	Dispatch       *draftDispatch  `json:"dispatch,omitempty"`
	ReviewerModel  string          `json:"reviewer_model,omitempty"`
	Round          int             `json:"round"`
	Time           string          `json:"time"`
	PR             int             `json:"pr"`
	Head           string          `json:"head_sha"`
	Base           string          `json:"base_sha"`
	DraftEvent     string          `json:"draft_event,omitempty"`
	// Only runner-generated summaries of malformed submissions are saved.
	VerdictRetries int      `json:"verdict_retries,omitempty"`
	VerdictErrors  []string `json:"verdict_errors,omitempty"`

	// ReportedChecks and ReportedCoverageChecks are the checks the reviewer
	// listed. They are the reviewer's claim, not evidence the runner verified.
	ReportedChecks         []string `json:"reported_checks,omitempty"`
	ReportedCoverageChecks []string `json:"reported_coverage_checks,omitempty"`
	// VerifiedChecks and VerifiedCoverageChecks are set only when the runner
	// confirmed their passing results in GitHub for this HEAD and live base
	// and the round passed.
	VerifiedChecks         []string      `json:"verified_checks,omitempty"`
	VerifiedCoverageChecks []string      `json:"verified_coverage_checks,omitempty"`
	Outcome                reviewOutcome `json:"outcome"`
	Reason                 string        `json:"reason"`
	Missing                string        `json:"missing_evidence,omitempty"`
	Next                   string        `json:"next_action"`
	// Severity and Scope are the reviewer's classification of a rejection.
	Severity reviewSeverity `json:"severity,omitempty"`
	Scope    reviewScope    `json:"scope,omitempty"`
	// FollowUp marks a round whose reviewer reported a non-blocking finding.
	// FollowUpFinding keeps that finding apart from Reason, so a round that
	// later aborts or changes revision still records it.
	FollowUp        bool   `json:"follow_up,omitempty"`
	FollowUpFinding string `json:"follow_up_finding,omitempty"`
	// BlockingRounds counts the consecutive blocking rounds up to and
	// including this one, so the count survives the trimmed history. Rounds
	// saved before it existed leave it nil.
	BlockingRounds *int `json:"blocking_rounds,omitempty"`
	// Escalated marks a blocking round that stopped the runner for a person;
	// Next records the takeover instead of another repair.
	Escalated bool `json:"escalated,omitempty"`
	// ScopeReview without a Redesign plan retains the original keep meaning.
	ScopeReview string        `json:"scope_review,omitempty"`
	Redesign    *redesignPlan `json:"redesign,omitempty"`
	// Submission identifies the Draft task report the round reviewed, so a
	// rerun that restores the same task does not review it again.
	Submission string `json:"submission,omitempty"`
	// ReviewerRejected marks a needs_fix round whose independent reviewer
	// rejected the submission with a blocking finding. Other needs_fix rounds,
	// such as a newer finding seen after an approval, are not rejections of
	// the submission and are never reused for it.
	ReviewerRejected bool `json:"reviewer_rejected,omitempty"`
	// FindingsDigest binds a completed review to its saved findings.
	// A newer finding needs a fresh review.
	FindingsDigest string `json:"findings_digest,omitempty"`
	// Repeated marks a failed round whose failure class matches the round
	// before it. Two in a row point at the shared handoff flow first; for
	// needs_fix rounds it means both findings name the same files.
	Repeated bool `json:"repeated,omitempty"`
}

// failureClass identifies rounds that failed the same way. Passed rounds have
// no failure class.
func (r reviewRound) failureClass() string {
	switch r.Outcome {
	case reviewNeedsFix:
		return string(r.Outcome) + "\x00" + r.Reason
	case reviewAborted:
		return string(r.Outcome) + "\x00" + r.Missing
	case reviewRevisionChanged, reviewFindingsChanged:
		return string(r.Outcome)
	}
	return ""
}

func (g *draftReadyGate) reviewRoundsPath() string {
	return filepath.Join(g.dir, reviewRoundsFile)
}

func (g *draftReadyGate) reviewData() ([]byte, error) {
	path := g.reviewRoundsPath()
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxReviewRoundsSize {
		return nil, fmt.Errorf("invalid review round record %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (g *draftReadyGate) reviewRounds() ([]reviewRound, error) {
	data, err := g.reviewData()
	if err != nil || data == nil {
		return nil, err
	}
	var rounds []reviewRound
	if err := json.Unmarshal(data, &rounds); err != nil {
		return nil, fmt.Errorf("invalid review round record %q: %w", g.reviewRoundsPath(), err)
	}
	for i := range rounds {
		normalizeReviewRound(&rounds[i])
	}
	return rounds, nil
}

func normalizeReviewRound(r *reviewRound) {
	// Before findings_changed existed, an approval invalidated by a newer
	// finding was saved as needs_fix with this exact reason. It never
	// rejected the candidate, so read it as findings_changed.
	if r.Outcome == reviewNeedsFix && !r.ReviewerRejected && r.Reason == findingsChangedReason(r.PR) {
		r.Outcome = reviewFindingsChanged
	}
}

// findingsChangedReason is the reason saved for an approval that a newer
// finding invalidated.
func findingsChangedReason(pr int) string {
	return fmt.Sprintf("PR #%d has findings newer than its reviewed Draft candidate", pr)
}

// recordReviewRound appends one round and reports it. An aborted round is
// reported with its version and missing evidence; a failure repeating the
// previous round's class asks to check the shared handoff flow first.
func (g *draftReadyGate) recordReviewRound(round reviewRound, out io.Writer) error {
	if err := os.MkdirAll(g.dir, 0o700); err != nil {
		return err
	}
	rounds, err := g.reviewRounds()
	if err != nil {
		return err
	}
	round.PR = g.number
	round.Round = 1
	if round.Time == "" {
		round.Time = time.Now().UTC().Format(time.RFC3339)
	}
	round.Reason = singleLine(round.Reason)
	round.Missing = singleLine(round.Missing)
	round.FollowUpFinding = singleLine(round.FollowUpFinding)
	blocking := blockingCount(rounds)
	switch round.Outcome {
	case reviewPassed:
		blocking = 0
	case reviewNeedsFix:
		blocking++
	}
	round.BlockingRounds = &blocking
	var sharedCode []string
	if len(rounds) > 0 {
		last := rounds[len(rounds)-1]
		round.Round = last.Round + 1
		if round.Outcome == reviewNeedsFix && last.Outcome == reviewNeedsFix {
			// An escalated round already hands the PR to a person, so it
			// carries no repair advice.
			if shared := sharedFindingFiles(last.Reason, round.Reason); len(shared) > 0 {
				sharedCode = shared
				round.Repeated = true
				if !round.Escalated {
					round.Next = fmt.Sprintf("Consecutive findings hit the same code (%s): check whether the approach or its scope must change before another case-by-case repair. Then: ", strings.Join(shared, ", ")) + round.Next
				}
			} else if round.Reason == last.Reason {
				round.Repeated = true
				if !round.Escalated {
					round.Next = "Check the shared handoff flow (task receipt, pane ownership, CI handoff and GitHub revision checks) before choosing the next fix scope. Then: " + round.Next
				}
			}
		} else if class := round.failureClass(); class != "" && class == last.failureClass() {
			round.Repeated = true
			round.Next = "Check the shared handoff flow (task receipt, pane ownership, CI handoff and GitHub revision checks) before choosing the next fix scope. Then: " + round.Next
		}
	}
	rounds = append(rounds, round)
	if len(rounds) > maxReviewRounds {
		rounds = rounds[len(rounds)-maxReviewRounds:]
	}
	data, err := json.MarshalIndent(rounds, "", "  ")
	if err != nil {
		return err
	}
	// Drop optional validation before sacrificing existing attribution.
	if len(data)+1 > maxReviewRoundsSize {
		for i := range rounds {
			rounds[i].Dispatch = rounds[i].Dispatch.withoutValidation()
		}
		data, err = json.MarshalIndent(rounds, "", "  ")
		if err != nil {
			return err
		}
	}
	if len(data)+1 > maxReviewRoundsSize {
		for i := range rounds {
			rounds[i].ReviewerSkills = nil
			rounds[i].Dispatch = rounds[i].Dispatch.withoutSkills()
		}
		data, err = json.MarshalIndent(rounds, "", "  ")
		if err != nil {
			return err
		}
	}
	if err := atomicReplaceFile(g.reviewRoundsPath(), append(data, '\n')); err != nil {
		return err
	}
	if round.reviewElapsed != "" {
		round.reportTiming(out)
	}
	// A passed round is reported by the Ready transition that follows it.
	if out != nil && round.Outcome != reviewPassed {
		if round.Outcome == reviewAborted {
			fmt.Fprintf(out, "PR #%d: review round %d aborted at HEAD %.12s, base %.12s; missing evidence: %s; next: %s\n",
				g.number, round.Round, round.Head, round.Base, round.Missing, round.Next)
		} else {
			fmt.Fprintf(out, "PR #%d: review round %d %s at HEAD %.12s, base %.12s; recorded in %s.\n",
				g.number, round.Round, round.Outcome, round.Head, round.Base, g.reviewRoundsPath())
		}
		if comparison := rejectionComparison(rounds); comparison != "" {
			fmt.Fprintln(out, comparison)
		}
		if len(sharedCode) > 0 {
			fmt.Fprintf(out, "PR #%d: review rounds %d and %d found defects in the same code (%s); check whether the approach or its scope must change before another case-by-case repair.\n",
				g.number, round.Round-1, round.Round, strings.Join(sharedCode, ", "))
		} else if round.Repeated {
			fmt.Fprintf(out, "PR #%d: review rounds %d and %d both ended with %s; check the shared handoff flow before choosing the next fix scope.\n",
				g.number, round.Round-1, round.Round, round.Outcome)
		}
	}
	return nil
}

// evidenceStatus says whether a round's evidence still applies to the live
// revision. Only a passed round on the same HEAD and live base carries evidence
// the runner verified; nothing else is labeled reusable.
func (r reviewRound) evidenceStatus(head, base string) string {
	same := r.Head == head && r.Base == base
	var moved []string
	if r.Head != head {
		moved = append(moved, fmt.Sprintf("HEAD is now %.12s", head))
	}
	if r.Base != base {
		moved = append(moved, fmt.Sprintf("live base is now %.12s", base))
	}
	switch {
	case !same && r.Outcome == reviewPassed:
		return "re-verify: " + strings.Join(moved, ", ")
	case !same:
		return "superseded: " + strings.Join(moved, ", ")
	case r.Outcome == reviewPassed:
		return "reusable: same HEAD and live base"
	case r.Outcome == reviewNeedsFix && r.Escalated:
		return "a person takes over at this HEAD"
	case r.Outcome == reviewNeedsFix:
		return "fix required at this HEAD"
	case r.Outcome == reviewFindingsChanged:
		return "review this HEAD again with the newer finding; the approval does not apply"
	case r.Outcome == reviewAborted:
		return "not verified: review this HEAD again; missing evidence: " + r.Missing
	}
	return "re-verify: the round did not finish on one revision"
}

// checkEvidence separates the checks the runner verified from those the
// reviewer only reported.
func (r reviewRound) checkEvidence() string {
	verified := append(append([]string(nil), r.VerifiedChecks...), r.VerifiedCoverageChecks...)
	var unverified []string
	for _, name := range append(append([]string(nil), r.ReportedChecks...), r.ReportedCoverageChecks...) {
		if !slices.Contains(verified, name) && !slices.Contains(unverified, name) {
			unverified = append(unverified, name)
		}
	}
	text := "verified checks: none"
	if len(verified) > 0 {
		text = "verified checks: " + quotedCheckNames(verified)
	}
	if len(unverified) > 0 {
		text += "; reported but not verified: " + quotedCheckNames(unverified)
	}
	return text
}

func (r reviewRound) summary(head, base string) string {
	outcome := string(r.Outcome)
	switch {
	case r.FollowUp:
		outcome += fmt.Sprintf(" with a non-blocking follow-up (%s, %s)", r.Severity, r.Scope)
	case r.Severity != "" || r.Scope != "":
		outcome += fmt.Sprintf(" (%s, %s)", r.Severity, r.Scope)
	}
	reason := r.Reason
	if r.FollowUpFinding != "" && r.FollowUpFinding != r.Reason {
		reason += "; follow-up finding: " + r.FollowUpFinding
	}
	return fmt.Sprintf("round %d %s at HEAD %.12s, base %.12s (%s): %s; next: %s [%s]",
		r.Round, outcome, r.Head, r.Base, r.checkEvidence(), reason, r.Next, r.evidenceStatus(head, base))
}

// reviewHistory describes the latest rounds against a live revision, for a
// reviewer or a person taking over.
func (g *draftReadyGate) reviewHistory(head, base string, limit int) (string, error) {
	rounds, err := g.reviewRounds()
	if err != nil || len(rounds) == 0 {
		return "", err
	}
	if len(rounds) > limit {
		rounds = rounds[len(rounds)-limit:]
	}
	var history strings.Builder
	for _, round := range rounds {
		history.WriteString("\n- ")
		history.WriteString(round.summary(head, base))
	}
	return history.String() + rejectionComparison(rounds), nil
}

// showReviewHistory prints the saved rounds once per runner against the first
// live revision it reads, so a rerun shows which evidence still applies.
func (g *draftReadyGate) showReviewHistory(revision genericPRRevision) {
	if g.out == nil || g.historyShown {
		return
	}
	g.historyShown = true
	history, err := g.reviewHistory(revision.head, revision.base, 5)
	if err != nil {
		fmt.Fprintf(g.out, "PR #%d: could not read review rounds: %v\n", g.number, err)
		return
	}
	if history != "" {
		fmt.Fprintf(g.out, "PR #%d: earlier review rounds (%s), review=unknown (no saved start time):%s\n", g.number, g.reviewRoundsPath(), history)
	}
}

func singleLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// reviewRoundFailure classifies an error that ended a review round.
func reviewRoundFailure(err error) (reviewOutcome, string) {
	var changed *draftRevisionChangedError
	if errors.As(err, &changed) || errors.Is(err, errDraftAssignmentChanged) {
		return reviewRevisionChanged, ""
	}
	return reviewAborted, "GitHub confirmation of the reviewed HEAD and live base"
}

// candidateSubmission identifies one Ready candidate report: the Draft task
// that wrote it and its content. A repair task writes its report in a new
// task directory, so a resubmitted candidate is a new submission.
func candidateSubmission(dir string, report []byte) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%s\x00", dir)
	sum.Write(report)
	return fmt.Sprintf("%x", sum.Sum(nil))
}

// findingsDigest is the saved form of a findings digest.
func findingsDigest(sum [32]byte) string {
	return fmt.Sprintf("%x", sum)
}

// reviewedSubmission only recognizes the last completed verdict for this
// exact task, version and findings. Earlier rounds are history, never authority.
func (g *draftReadyGate) reviewedSubmission(candidate draftReadyCandidate, draftEvent, submission string, findings [32]byte) (*reviewRound, error) {
	rounds, err := g.reviewRounds()
	if err != nil || len(rounds) == 0 {
		return nil, err
	}
	last := rounds[len(rounds)-1]
	if last.Submission == "" || last.Submission != submission || last.PR != g.number ||
		last.Head != candidate.Head || last.Base != candidate.Base || last.DraftEvent != draftEvent ||
		last.FindingsDigest != findingsDigest(findings) {
		return nil, nil
	}
	if last.Outcome == reviewPassed && last.PRURL == g.url && !last.ReviewerRejected ||
		last.Outcome == reviewNeedsFix && last.ReviewerRejected {
		return &last, nil
	}
	return nil, nil
}

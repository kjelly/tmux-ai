package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const genericPRRevisionQuery = `query($url: URI!, $queueBefore: String) {
  resource(url: $url) {
    ... on PullRequest {
      number state isDraft isInMergeQueue headRefOid headRefName headRepository { url }
      mergeQueueEntry { id }
      baseRef { target { oid } }
      labels(first: 100) { nodes { name } }
      draftTransitions: timelineItems(last: 1, itemTypes: [CONVERT_TO_DRAFT_EVENT]) {
        nodes { ... on ConvertToDraftEvent { id } }
      }
      timelineItems(last: 100, before: $queueBefore, itemTypes: [ADDED_TO_MERGE_QUEUE_EVENT, REMOVED_FROM_MERGE_QUEUE_EVENT, LABELED_EVENT, UNLABELED_EVENT, MERGED_EVENT, READY_FOR_REVIEW_EVENT, CONVERT_TO_DRAFT_EVENT]) {
        nodes {
          __typename
          ... on AddedToMergeQueueEvent { id }
          ... on RemovedFromMergeQueueEvent { id reason }
          ... on LabeledEvent { id label { name } }
          ... on UnlabeledEvent { label { name } }
        }
        pageInfo { hasPreviousPage startCursor }
      }
    }
  }
}`

var genericPRSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)

type genericPRBlocker struct {
	PR     int    `json:"pr"`
	Head   string `json:"head_sha"`
	Reason string `json:"reason"`
}

func (t *genericPRTask) blockerInstructions() string {
	var condition string
	switch t.phase {
	case prDraft:
		condition = "Use this report only if you verified that you cannot proceed within this task. A fixable review finding is work to complete, not a reason to stop. Explain what prevents progress and what would unblock it."
	case prReady:
		condition = "Use this report only for a blocker that the Draft phase cannot repair. Continue monitoring checks that are still running."
	default:
		return ""
	}
	return "\n\nIf a blocker prevents further work, verify the current GitHub PR head and atomically write " +
		strconv.Quote(filepath.Join(t.dir, "blocker.json")) + " as " +
		`{"pr":` + strconv.Itoa(t.number) + `,"head_sha":"<40-character current PR head SHA>","reason":"<concise single-line blocker>"}. ` +
		condition + " Report the blocker and return to your input prompt.\n"
}

func readGenericPRBlocker(path string, number int) (*genericPRBlocker, error) {
	data, err := readGenericPRReport(path)
	if err != nil || data == nil {
		return nil, err
	}
	var result genericPRBlocker
	if json.Unmarshal(data, &result) != nil || result.PR != number ||
		!genericPRSHA.MatchString(result.Head) || strings.TrimSpace(result.Reason) == "" ||
		strings.IndexFunc(result.Reason, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("invalid or mismatched generic PR blocker")
	}
	return &result, nil
}

func (t *genericPRTask) checkBlocker(ctx context.Context, number int, phase prPhase, out io.Writer) error {
	if t == nil || number != t.number || phase != t.phase || (phase != prDraft && phase != prReady) {
		return nil
	}
	// A current repair handoff takes precedence while GitHub catches up.
	if phase == prReady {
		if pending, err := t.checkReadyRepair(ctx, out); pending || err != nil {
			return err
		}
	}
	result, err := readGenericPRBlocker(filepath.Join(t.dir, "blocker.json"), number)
	if err != nil {
		t.warnBlocker(out, fmt.Sprintf("ignoring blocker from pane %s: %v", t.pane, err))
		return nil
	}
	if result == nil || t.staleBlocker != nil && *t.staleBlocker == *result {
		return nil
	}
	revision, err := readGenericPRRevision(ctx, t.url, number)
	if err != nil {
		t.warnBlocker(out, fmt.Sprintf("could not verify blocker from pane %s: %v", t.pane, err))
		return nil
	}
	if revision.phase != phase {
		// GitHub changed phase while the agent was reporting the blocker.
		return nil
	}
	if err := t.verifyDraftReportAssignment(revision.draftEvent, revision.draftHistoryKnown); err != nil {
		return err
	}
	if revision.head != result.Head {
		t.staleBlocker = result
		t.warnBlocker(out, fmt.Sprintf("ignoring blocker from pane %s for an older HEAD", t.pane))
		return nil
	}
	label := "Ready"
	if phase == prDraft {
		label = "Draft"
	}
	return &prAgentBlocker{pr: number, agent: label, pane: t.pane, head: revision.head, reason: result.Reason}
}

// prAgentBlocker stops the runner: an agent verified that it cannot proceed
// within its task, and a person decides how the PR continues.
type prAgentBlocker struct {
	pr                        int
	agent, pane, head, reason string
}

func (b *prAgentBlocker) Error() string {
	return fmt.Sprintf("PR #%d %s agent in pane %s reported a blocker at HEAD %.12s: %s", b.pr, b.agent, b.pane, b.head, b.reason)
}

func (t *genericPRTask) verifyDraftReportAssignment(event string, known bool) error {
	if t.phase != prDraft || t.resumeReceipt == "" {
		return nil
	}
	if !known {
		return fmt.Errorf("PR #%d could not verify the Draft assignment for the report", t.number)
	}
	if event != t.resumeDraftEvent {
		return fmt.Errorf("PR #%d %w; omit --observe to send a new task", t.number, errDraftAssignmentChanged)
	}
	return nil
}

type prDraftTransitions struct {
	Nodes []struct{ ID string }
}

func (t prDraftTransitions) assignment() (string, bool) {
	switch {
	case t.Nodes == nil:
		return "", false
	case len(t.Nodes) == 0:
		return "", true
	case len(t.Nodes) == 1 && t.Nodes[0].ID != "":
		return t.Nodes[0].ID, true
	default:
		return "", false
	}
}

func (t *genericPRTask) verifyReadyOutcome(number int, outcome, head string) error {
	if t == nil || t.phase != prReady || t.number != number {
		return nil
	}
	for _, name := range []string{"repair.json", "blocker.json"} {
		result, err := readGenericPRBlocker(filepath.Join(t.dir, name), number)
		if err != nil || result == nil || result.Head != head {
			continue
		}
		if t.recordFinding != nil {
			if err := t.recordFinding(*result); err != nil {
				return err
			}
		}
		return fmt.Errorf("PR #%d cannot confirm %s with an unresolved Ready report %s at HEAD %.12s: %s", number, outcome, name, head, result.Reason)
	}
	return nil
}

func (t *genericPRTask) warnBlocker(out io.Writer, message string) {
	if message != t.blockerWarning {
		t.blockerWarning = message
		fmt.Fprintf(out, "PR #%d: %s\n", t.number, message)
	}
}

// queryGenericPRRevision reports the PR's phase and HEAD. The phase is empty
// for a closed PR; the HEAD is set only for an open PR.
func queryGenericPRRevision(ctx context.Context, prURL string, number int) (prPhase, string, error) {
	revision, err := readGenericPRRevision(ctx, prURL, number)
	if err != nil {
		return "", "", err
	}
	if revision.phase == prMerged {
		return prMerged, "", err
	}
	return revision.phase, revision.head, err
}

type genericPRRevision struct {
	phase                  prPhase
	head, base             string
	sourceURL, branch      string
	draftEvent             string
	draftHistoryKnown      bool
	queueEvent             string
	queueEntry             string
	queueTransition        string
	queueEventFromLabel    bool
	queueLabeled           bool
	nativeQueued           bool
	nativeQueueCompleting  bool
	uncertainNativeRemoval bool
	uncertainNativeEvent   string
	nativeWithdrawnEvents  []string
	queueHistoryPartial    bool
	queueHistoryKnown      bool
	queueHistoryCursor     string
	queueEvents            []prQueueEvent
	conflictingQueuePage   *genericPRRevision
}

// showsQueue reports queue evidence that must survive an incomplete read.
func (r genericPRRevision) showsQueue() bool {
	return r.phase != prDraft && (r.nativeQueued || r.queueLabeled || r.nativeQueueCompleting ||
		r.uncertainNativeRemoval || r.phase == prMerged && r.queueEvent != "")
}

type prQueueEvent struct {
	Type   string `json:"__typename"`
	ID     string
	Reason string
	Label  struct{ Name string }
}

func readGenericPRRevision(ctx context.Context, prURL string, number int) (genericPRRevision, error) {
	return forgeFor(ctx).revision(ctx, prURL, number)
}

func (githubForge) revision(ctx context.Context, prURL string, number int) (genericPRRevision, error) {
	parsed, err := url.Parse(prURL)
	if err != nil || parsed.Host == "" {
		return genericPRRevision{}, fmt.Errorf("invalid URL for PR #%d", number)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"api", "--hostname", parsed.Host, "graphql", "-f", "query=" + genericPRRevisionQuery, "-f", "url=" + prURL}
	readPage := func(args []string) (genericPRRevision, error) {
		data, err := runPRCheckoutCommand(ctx, "", "gh", args...)
		if err != nil {
			return genericPRRevision{}, &prQueryError{err}
		}
		return parseGenericPRRevision(data, number)
	}
	revision, err := readPage(args)
	if err != nil {
		return revision, err
	}
	for revision.phase != "" && revision.phase != prDraft && revision.queueHistoryPartial {
		if revision.phase == prQueued && revision.queueEvent != "" &&
			(!revision.uncertainNativeRemoval || revision.uncertainNativeEvent != "") {
			break
		}
		cursor := revision.queueHistoryCursor
		if cursor == "" {
			return revision, &prQueryError{fmt.Errorf("GitHub did not return an earlier queue history cursor for PR #%d", number)}
		}
		page, err := readPage(append(args, "-f", "queueBefore="+cursor))
		if err != nil {
			if page.showsQueue() || len(page.nativeWithdrawnEvents) > 0 {
				revision.conflictingQueuePage = &page
			}
			return revision, err
		}
		sameRevision := page.head == revision.head && page.draftEvent == revision.draftEvent && page.draftHistoryKnown == revision.draftHistoryKnown
		if page.phase != revision.phase || !sameRevision ||
			page.queueLabeled != revision.queueLabeled || page.nativeQueued != revision.nativeQueued || page.queueEntry != revision.queueEntry {
			if page.showsQueue() || len(page.nativeWithdrawnEvents) > 0 {
				revision.conflictingQueuePage = &page
			}
			if sameRevision && revision.queueHistoryKnown && page.queueHistoryKnown {
				// The enqueue and removal can be on different pages even
				// when the live queue field disagrees between the reads.
				revision.queueEvents = append(page.queueEvents, revision.queueEvents...)
				revision.resolveQueueEvent()
			}
			return revision, &prQueryError{fmt.Errorf("PR #%d changed while reading queue history", number)}
		}
		if !page.queueHistoryKnown {
			return revision, &prQueryError{fmt.Errorf("GitHub did not return the requested queue history for PR #%d", number)}
		}
		if page.queueHistoryPartial && page.queueHistoryCursor == cursor {
			return revision, &prQueryError{fmt.Errorf("GitHub repeated a queue history cursor for PR #%d", number)}
		}
		revision.queueEvents = append(page.queueEvents, revision.queueEvents...)
		revision.queueHistoryPartial = page.queueHistoryPartial
		revision.queueHistoryCursor = page.queueHistoryCursor
		revision.resolveQueueEvent()
	}
	revision.queueEvents = nil
	return revision, nil
}

func parseGenericPRRevision(data []byte, number int) (genericPRRevision, error) {
	var response struct {
		Errors []json.RawMessage
		Data   struct {
			Resource struct {
				Number          int
				State           string
				IsDraft         *bool
				IsInMergeQueue  *bool
				HeadRefOid      string
				HeadRefName     string
				HeadRepository  struct{ URL string }
				BaseRef         struct{ Target struct{ Oid string } }
				MergeQueueEntry struct{ ID string }
				Labels          struct {
					Nodes []struct{ Name string }
				}
				DraftTransitions prDraftTransitions
				TimelineItems    *struct {
					Nodes    []prQueueEvent
					PageInfo *struct {
						HasPreviousPage *bool
						StartCursor     string
					}
				}
			}
		}
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return genericPRRevision{}, &prQueryError{fmt.Errorf("decode PR #%d state: %w", number, err)}
	}
	if len(response.Errors) != 0 {
		return genericPRRevision{}, &prQueryError{fmt.Errorf("GitHub returned GraphQL errors for PR #%d", number)}
	}
	pr := response.Data.Resource
	if pr.Number == 0 || pr.State == "" {
		return genericPRRevision{}, &prQueryError{fmt.Errorf("GitHub state response is missing PR #%d identity or state", number)}
	}
	if pr.Number != number {
		return genericPRRevision{}, fmt.Errorf("GitHub returned PR #%d, expected #%d", pr.Number, number)
	}
	draftEvent, draftHistoryKnown := pr.DraftTransitions.assignment()
	revision := genericPRRevision{sourceURL: pr.HeadRepository.URL, branch: pr.HeadRefName, head: pr.HeadRefOid, base: pr.BaseRef.Target.Oid, draftEvent: draftEvent, draftHistoryKnown: draftHistoryKnown}
	if timeline := pr.TimelineItems; timeline != nil && timeline.Nodes != nil && timeline.PageInfo != nil && timeline.PageInfo.HasPreviousPage != nil {
		revision.queueHistoryKnown = validPRQueueHistory(timeline.Nodes)
		revision.queueHistoryPartial = *timeline.PageInfo.HasPreviousPage
		revision.queueHistoryCursor = timeline.PageInfo.StartCursor
		revision.queueEvents = timeline.Nodes
	}
	for _, label := range pr.Labels.Nodes {
		if strings.EqualFold(label.Name, "merge-queue") {
			revision.queueLabeled = true
			break
		}
	}
	switch pr.State {
	case "MERGED":
		revision.phase = prMerged
		revision.resolveQueueEvent()
		return revision, nil
	case "CLOSED":
		return genericPRRevision{}, nil
	case "OPEN":
		revision.nativeQueued = pr.IsInMergeQueue != nil && *pr.IsInMergeQueue
		if revision.nativeQueued {
			revision.queueEntry = pr.MergeQueueEntry.ID
		}
		if pr.IsDraft == nil || pr.IsInMergeQueue == nil {
			return revision, &prQueryError{fmt.Errorf("PR #%d state response is missing Draft or merge queue information", number)}
		}
		if !genericPRSHA.MatchString(pr.HeadRefOid) {
			return revision, &prQueryError{fmt.Errorf("PR #%d state response is missing a valid HEAD SHA", number)}
		}
		revision.phase = prReady
		if *pr.IsDraft {
			revision.phase = prDraft
			return revision, nil
		}
		if revision.nativeQueued || revision.queueLabeled {
			revision.phase = prQueued
		}
		revision.resolveQueueEvent()
		return revision, nil
	default:
		return genericPRRevision{}, fmt.Errorf("unknown GitHub PR state %q", pr.State)
	}
}

func validPRQueueHistory(events []prQueueEvent) bool {
	for _, event := range events {
		switch event.Type {
		case "AddedToMergeQueueEvent", "RemovedFromMergeQueueEvent":
			if event.ID == "" {
				return false
			}
		case "LabeledEvent":
			if event.ID == "" || event.Label.Name == "" {
				return false
			}
		case "UnlabeledEvent":
			if event.Label.Name == "" {
				return false
			}
		case "MergedEvent", "ReadyForReviewEvent", "ConvertToDraftEvent":
			// Only the event's type is requested for these timeline items.
		default:
			return false
		}
	}
	return true
}

func (r *genericPRRevision) resolveQueueEvent() {
	var nativeEvent, labelEvent, labelTransition string
	nativeActive, labelActive := false, false
	r.queueEvent, r.queueEventFromLabel = "", false
	r.nativeQueueCompleting = false
	r.uncertainNativeRemoval, r.uncertainNativeEvent = false, ""
	r.nativeWithdrawnEvents = r.nativeWithdrawnEvents[:0]
	r.queueTransition = ""
	for _, event := range r.queueEvents {
		switch event.Type {
		case "MergedEvent":
			if r.phase == prMerged {
				return
			}
		case "ReadyForReviewEvent", "ConvertToDraftEvent":
			nativeEvent, nativeActive = "", false
			r.nativeQueueCompleting = false
			r.uncertainNativeRemoval, r.uncertainNativeEvent = false, ""
			r.nativeWithdrawnEvents = r.nativeWithdrawnEvents[:0]
			labelTransition, r.queueTransition = "", ""
			r.queueEvent, r.queueEventFromLabel = "", false
			if event.Type == "ReadyForReviewEvent" && labelActive {
				r.queueEvent, r.queueEventFromLabel = labelEvent, true
			}
		case "AddedToMergeQueueEvent":
			nativeEvent, nativeActive = event.ID, true
			r.queueEvent, r.queueEventFromLabel = event.ID, false
			r.queueTransition = ""
			r.nativeQueueCompleting = false
			r.uncertainNativeRemoval, r.uncertainNativeEvent = false, ""
		case "RemovedFromMergeQueueEvent":
			r.uncertainNativeRemoval, r.uncertainNativeEvent = false, ""
			if event.Reason == "" {
				r.uncertainNativeRemoval, r.uncertainNativeEvent = true, nativeEvent
			}
			if event.Reason == "merged" {
				// GitHub records successful removal before the merged event.
				r.nativeQueueCompleting = true
				nativeActive = true
				r.queueEvent, r.queueEventFromLabel, r.queueTransition = nativeEvent, false, ""
				continue
			}
			if event.Reason != "" && nativeEvent != "" {
				r.nativeWithdrawnEvents = append(r.nativeWithdrawnEvents, nativeEvent)
			}
			nativeEvent, nativeActive = "", false
			r.nativeQueueCompleting = false
			if labelActive {
				labelTransition = event.ID
				r.queueEvent, r.queueEventFromLabel = labelEvent, true
				r.queueTransition = labelTransition
			} else {
				r.queueEvent, r.queueEventFromLabel = "", false
				r.queueTransition = ""
			}
		case "LabeledEvent":
			if strings.EqualFold(event.Label.Name, "merge-queue") {
				labelEvent, labelActive = event.ID, true
				labelTransition = ""
				r.uncertainNativeRemoval, r.uncertainNativeEvent = false, ""
				// A label added during a native entry does not replace that entry.
				if !nativeActive {
					r.queueEvent, r.queueEventFromLabel = event.ID, true
					r.queueTransition = ""
				}
			}
		case "UnlabeledEvent":
			if strings.EqualFold(event.Label.Name, "merge-queue") {
				labelActive = false
			}
		}
	}
	if r.phase == prQueued || r.nativeQueueCompleting {
		if r.nativeQueued || r.nativeQueueCompleting {
			r.queueEvent, r.queueEventFromLabel = nativeEvent, false
			r.queueTransition = ""
		} else if labelActive {
			r.queueEvent, r.queueEventFromLabel = labelEvent, true
			r.queueTransition = labelTransition
		} else {
			r.queueEvent, r.queueEventFromLabel, r.queueTransition = "", false, ""
		}
	}
}

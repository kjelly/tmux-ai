package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/spf13/cobra"
)

func newTimelineCommand() *cobra.Command {
	c := loopCommand("timeline", "Show local dispatches, reviews and handoffs for one issue or PR offline")
	c.Args = cobra.NoArgs
	var pr, issue int
	var repo string
	var jsonOutput bool
	c.Flags().IntVar(&pr, "pr", 0, "Pull request number")
	c.Flags().IntVar(&issue, "issue", 0, "Issue number")
	c.Flags().StringVar(&repo, "repo", "", "GitHub repository (owner/name)")
	c.Flags().BoolVar(&jsonOutput, "json", false, "Print report as JSON")
	c.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
	c.RunE = func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("pr") == cmd.Flags().Changed("issue") || pr < 0 || issue < 0 || (pr == 0 && issue == 0) {
			return fmt.Errorf("specify exactly one positive --pr or --issue number")
		}
		if repo != "" && (strings.Count(repo, "/") != 1 || !failureRepoPattern.MatchString(historyRepo(repo))) {
			return fmt.Errorf("expected --repo owner/name")
		}
		h, err := readLoopHistory()
		if err != nil {
			return fmt.Errorf("cannot locate local loop history")
		}
		report, err := buildTimeline(h, pr, issue, historyRepo(repo))
		if err != nil {
			return err
		}
		if jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		}
		return report.write(cmd.OutOrStdout())
	}
	return c
}

type timelineEvent struct {
	Return *readyReturnDetails `json:"ready_return,omitempty"`
	runs   validationReport

	HandoffStatus    string `json:"handoff_status,omitempty"`
	ValidationStatus string `json:"validation_status,omitempty"`

	Validation  []timelineValidation `json:"validation,omitempty"`
	Verified    int                  `json:"runner_verified_checks,omitempty"`
	Attempt     string               `json:"attempt,omitempty"`
	PR          int                  `json:"pr,omitempty"`
	Recovery    string               `json:"recovery,omitempty"`
	DispatchID  string               `json:"dispatch_id,omitempty"`
	SkillStatus string               `json:"agent_skill_report,omitempty"`
	Skills      *[]string            `json:"agent_reported_skills,omitempty"`
	At          *time.Time           `json:"time,omitempty"`
	Source      string               `json:"source"`
	Event       string               `json:"event"`
	Issue       int                  `json:"issue,omitempty"`
	Round       int                  `json:"round,omitempty"`
	Head        string               `json:"head_sha,omitempty"`
	Base        string               `json:"base_sha,omitempty"`
	Result      string               `json:"result,omitempty"`
	CI          *int64               `json:"ci_wait_ms,omitempty"`
	Gap         *float64             `json:"interval_seconds,omitempty"`
	Unobserved  bool                 `json:"unobserved,omitempty"`
}

func (e timelineEvent) withSkills(s *dispatchSkills) timelineEvent {
	e.SkillStatus = "unknown"
	if s != nil {
		e.DispatchID = s.ID
		if s.Names != nil {
			e.SkillStatus = "reported"
			e.Skills = &s.Names
		}
	}
	return e
}

type timelineReport struct {
	PR     int             `json:"pr,omitempty"`
	Issue  int             `json:"issue,omitempty"`
	Repo   string          `json:"repo,omitempty"`
	Status string          `json:"status"`
	Events []timelineEvent `json:"events"`
	Notes  []string        `json:"notes"`
}

func timelineTime(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	utc := at.UTC()
	return &utc
}

func parseTimelineTime(s string) *time.Time {
	at, _ := time.Parse(time.RFC3339Nano, s)
	return timelineTime(at)
}

var timelineSHA = regexp.MustCompile("(?i)^[0-9a-f]{1,64}$")

func timelineVersion(s string) string {
	if timelineSHA.MatchString(s) {
		return s
	}
	return ""
}

func buildTimeline(h loopHistory, pr, issue int, repo string) (timelineReport, error) {
	r := timelineReport{PR: pr, Issue: issue, Repo: repo, Status: "no_data", Events: []timelineEvent{}}
	// Resolve the requested identity first. Only expand an unambiguous link.
	repos := map[string]bool{}
	links := map[string]map[int]bool{}
	issuePRs := map[string]map[int]bool{}
	unknown := false
	consider := func(source string, i, p int) {
		if i > 0 && p > 0 {
			key := fmt.Sprintf("%s#%d", source, i)
			if issuePRs[key] == nil {
				issuePRs[key] = map[int]bool{}
			}
			issuePRs[key][p] = true
		}
		if pr > 0 && p != pr || issue > 0 && i != issue {
			return
		}
		if !failureRepoPattern.MatchString(source) {
			unknown = true
			return
		}
		repos[source] = true
		if i > 0 && p > 0 {
			if links[source] == nil {
				links[source] = map[int]bool{}
			}
			if issue > 0 {
				links[source][p] = true
			} else {
				links[source][i] = true
			}
		}
	}
	type item struct {
		j     historyJob
		t     taskView
		issue int
	}
	var items []item
	for _, j := range h.jobs {
		if j.job.Spec.Options.Forge == "local" {
			continue
		}
		tasks, active := savedJobTasks(j.job, j.progress, "")
		for index, t := range tasks {
			if _, ok := j.progress.Results[t.Number]; !ok && j.progress.Phase == inputError && j.failedItem(index, active, t.Number) {
				t.State = inputError
			}
			i := 0
			if t.Kind == "issue" {
				i = t.Number
			}
			consider(j.repo, i, t.PR)
			items = append(items, item{j, t, i})
		}
	}
	for _, f := range h.foreground {
		consider(f.Repo, f.Issue, f.PR)
	}
	for _, ledger := range h.ledgers {
		for _, row := range ledger {
			i := 0
			if d := row.Dispatch; d != nil && d.Issue != nil {
				i = d.Issue.Number
			}
			consider(row.repo, i, row.PR)
		}
	}
	if repo == "" {
		if len(repos) > 1 {
			return r, fmt.Errorf("number #%d occurs in multiple repositories; select one with --repo owner/name", max(pr, issue))
		}
		for name := range repos {
			r.Repo = name
		}
	}
	if unknown {
		r.Notes = append(r.Notes, "Skipped records with unknown repository.")
	}
	if h.invalid > 0 {
		r.Notes = append(r.Notes, "Unreadable or incomplete history.")
	}
	// A PR URL also identifies an active receipt before any job or round was saved.
	if pr > 0 && r.Repo != "" && !repos[r.Repo] {
		r.addActiveDraft(map[int]bool{})
		if len(r.Events) > 0 {
			r.finish()
		}
		return r, nil
	}
	if !repos[r.Repo] {
		return r, nil
	}
	linkedIssue := issue
	if candidates := links[r.Repo]; len(candidates) > 1 {
		r.Notes = append(r.Notes, "Multiple candidates. No inferred handoff; other history is unobserved.")
		if issue > 0 {
			for _, n := range slices.Sorted(maps.Keys(candidates)) {
				r.Events = append(r.Events, timelineEvent{Source: "history", Event: "candidate", Issue: issue, PR: n, Unobserved: true})
			}
		}
	} else {
		for n := range candidates {
			if issue > 0 {
				r.PR = n
			} else {
				linkedIssue = n
			}
		}
	}
	matches := func(i, p int) bool {
		if i > 0 && issue > 0 {
			return i == issue
		}
		return r.PR > 0 && p == r.PR || linkedIssue > 0 && i == linkedIssue && p == 0
	}
	for _, e := range h.readyReturns(historyWindow{repo: r.Repo}) {
		if e.Repo == r.Repo && matches(e.Issue, e.PR) {
			r.Events = append(r.Events, timelineEvent{
				Event: "ready_return", At: timelineTime(e.At), Source: e.Source,
				Issue: e.Issue, PR: e.PR, Head: e.Head, Base: e.Base, Return: &e.readyReturnDetails,
			})
		}
	}
	handoffs := map[int]bool{}
	if r.PR > 0 {
		for _, ledger := range h.ledgers {
			r.addRounds(ledger, handoffs)
		}
		r.addActiveDraft(handoffs)
		if issue == 0 && len(links[r.Repo]) == 0 && len(handoffs) == 1 {
			for n := range handoffs {
				linkedIssue = n
			}
		}
	}
	// An attempt without a PR cannot be assigned when its issue has several.
	if issue == 0 && len(issuePRs[fmt.Sprintf("%s#%d", r.Repo, linkedIssue)]) > 1 {
		r.Notes = append(r.Notes, fmt.Sprintf("Multiple candidates for issue #%d. Attempts without a PR are omitted; use --issue.", linkedIssue))
		inner := matches
		matches = func(i, p int) bool { return p > 0 && inner(i, p) }
	}
	launches, unreadable, err := loadLaunchRecords()
	if err != nil || len(unreadable) > 0 {
		r.Notes = append(r.Notes, "Agent history unavailable or incomplete.")
	}
	for _, it := range items {
		j, t, i := it.j, it.t, it.issue
		if j.repo != r.Repo || !matches(i, t.PR) {
			continue
		}
		if i > 0 && t.PR > 0 && !handoffs[i] && r.PR > 0 {
			r.Events = append(r.Events, timelineEvent{Source: "issue-loop", Event: "draft_found", Issue: i, PR: t.PR})
			handoffs[i] = true
		}
		r.addLaunches(launches, j.job.ID, t.Number, i)
		outcome := t.State
		if result, ok := j.progress.Results[t.Number]; ok {
			if result.Paused {
				outcome = "paused"
			} else if t.PR > 0 && result.Reason == string(prMerged) {
				outcome = "merged"
			}
		}
		e := timelineEvent{Source: j.job.Spec.Kind, Event: "task", Issue: i, PR: t.PR, Attempt: j.job.ID, Result: outcome}
		if outcome == taskCancelled || outcome == taskBlocked || outcome == "paused" {
			e.Unobserved = true
			e.Recovery = "Inspect tmux-ai jobs logs " + j.job.ID + " and the retained pane before resuming."
			r.addAgentExit(j, t, i)
		}
		r.Events = append(r.Events, e)
	}
	r.addForeground(h.foreground, matches, handoffs, linkedIssue)
	r.finish()
	return r, nil
}

func (r *timelineReport) addLaunches(launches []*agentsession.Record, jobID string, number, i int) {
	for _, a := range launches {
		if a.JobID != jobID || a.Item != number {
			continue
		}
		switch prPhase(a.Phase) {
		case issueImplementation, prDraft, prReady:
			if a.Phase == "issue" && i == 0 {
				continue
			}
			e := timelineEvent{Source: "agent-sessions", Event: a.Phase + "_launch", At: timelineTime(a.StartedAt), Issue: i, Attempt: jobID}
			r.Events = append(r.Events, e)
			if !a.DispatchedAt.IsZero() {
				e.At = timelineTime(a.DispatchedAt)
				e.Event = a.Phase + "_dispatch"
				if !r.hasReceipt(launches, a, e) {
					r.Events = append(r.Events, e.withSkills(nil))
				}
			}
		}
	}
}

// hasReceipt reports whether a saved receipt already lists this dispatch. The
// launch is marked before the paste and the receipt is stamped later, in whole
// seconds, so the receipt belongs to the last launch started before it.
func (r *timelineReport) hasReceipt(launches []*agentsession.Record, a *agentsession.Record, e timelineEvent) bool {
	return slices.ContainsFunc(r.Events, func(receipt timelineEvent) bool {
		return receipt.Source != "agent-sessions" && receipt.Event == e.Event && receipt.At != nil &&
			(e.Event != "issue_dispatch" || receipt.Issue == e.Issue) &&
			!receipt.At.Before(a.DispatchedAt.Truncate(time.Second)) &&
			!slices.ContainsFunc(launches, func(next *agentsession.Record) bool {
				return next.Phase == a.Phase && (next.Item == a.Item || next.Item == r.PR) &&
					next.StartedAt.After(a.DispatchedAt) && !next.StartedAt.After(*receipt.At)
			})
	})
}

func (r *timelineReport) addForeground(items []foregroundItem, matches func(int, int) bool, handoffs map[int]bool, linkedIssue int) {
	for _, f := range items {
		if f.Repo != r.Repo || !matches(f.Issue, f.PR) {
			continue
		}
		e := timelineEvent{Source: "foreground", Event: "runner_started", Attempt: f.Token, At: timelineTime(f.Started), Issue: f.Issue, PR: f.PR}
		r.Events = append(r.Events, e)
		if f.Issue > 0 && f.PR > 0 && !handoffs[f.Issue] && r.PR > 0 {
			r.Events = append(r.Events, timelineEvent{Source: "foreground", Event: "draft_found", Issue: f.Issue, PR: f.PR})
			handoffs[f.Issue] = true
		}
		for _, stage := range f.Stages {
			if slices.Contains(statsStages, stage.Name) {
				e.Event, e.At, e.Result = "stage", timelineTime(stage.At), stage.Name
				r.Events = append(r.Events, e)
			}
		}
		e.Event, e.At, e.Result = "runner", timelineTime(f.Updated), f.outcome()
		if f.PR > 0 && f.State == taskDone && f.Reason == "merged" {
			e.Result = "merged"
			// A later direct PR run confirmed the result outside the stopped issue runner.
			if f.Issue == 0 && linkedIssue > 0 && f.PR == r.PR && slices.ContainsFunc(items, func(prev foregroundItem) bool {
				return prev.Repo == f.Repo && prev.Issue == linkedIssue && prev.PR == f.PR && prev.Token != f.Token &&
					(prev.State == taskCancelled || prev.State == taskBlocked || prev.State == jobFailed) && prev.Updated.Before(f.Started)
			}) {
				e.Event = "external_takeover"
				e.Unobserved = true
			}
		}
		if f.Reason == "agent_exit" {
			r.Events = append(r.Events, timelineEvent{Source: "foreground", Event: "agent_exit", Result: "exited", Issue: f.Issue, PR: f.PR, Attempt: f.Token})
		}
		if e.Result != inputError && f.State != taskDone && f.State != taskRunning {
			e.Unobserved = true
			e.Recovery = "Inspect the retained pane and checkout before resuming."
			if f.Issue > 0 {
				e.Recovery += " Check branch " + issueLoopBranch(f.Issue) + "."
			}
		}
		r.Events = append(r.Events, e)
	}
}

var timelineAgentExit = regexp.MustCompile(`(?:^|: )non-interactive agent: (signal: killed|exit status [0-9]+)$`)

// The diagnostic belongs to the job item, not the runner's exit status.
// Never print arbitrary log text or infer why a process was killed.
func (r *timelineReport) addAgentExit(j historyJob, t taskView, issue int) {
	info, err := os.Lstat(j.logPath)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	file, err := os.Open(j.logPath)
	if err != nil {
		return
	}
	defer file.Close()
	selected := len(j.job.Spec.Numbers) == 1 && j.progress.Dependencies == nil
	scan := bufio.NewScanner(file)
	for scan.Scan() {
		line := scan.Text()
		if m := itemHeading.FindStringSubmatch(line); m != nil {
			selected = m[2] == fmt.Sprint(t.Number) && (m[1] == "Issue") == (t.Kind == "issue")
		}
		if match := timelineAgentExit.FindStringSubmatch(line); selected && match != nil {
			result := strings.TrimPrefix(match[1], "signal: ")
			r.Events = append(r.Events, timelineEvent{Source: "job-log", Event: "agent_exit", Issue: issue, PR: t.PR, Attempt: j.job.ID, Result: result})
			return
		}
	}
}

func (r *timelineReport) addActiveDraft(handoffs map[int]bool) {
	gate, err := newDraftReadyGate(fmt.Sprintf("https://%s/pull/%d", r.Repo, r.PR), r.PR)
	if err != nil {
		return
	}
	data, err := readGenericPRReport(filepath.Join(gate.dir, "active-draft.json"))
	var receipt draftTaskReceipt
	if err != nil || data == nil || json.Unmarshal(data, &receipt) != nil || receipt.Dir == "" {
		return
	}
	e := timelineEvent{Source: "active-draft", Event: "draft_pending", Unobserved: true, Recovery: "Inspect the saved Draft task and pane before using --observe."}
	received := false
	if validDraftTempDir(receipt.Dir, "tmux-ai-pr-task-") {
		if info, err := os.Lstat(filepath.Join(receipt.Dir, "received")); err == nil && info.IsDir() {
			received = true
			e.Event, e.Unobserved = "draft_received", false
			e.At = timelineTime(info.ModTime())
		}
	}
	d := receipt.Dispatch
	if d == nil {
		d = &draftDispatch{}
	}
	if d.Started == "" && !receipt.Submitted.IsZero() {
		d.Started = receipt.Submitted.UTC().Format(time.RFC3339Nano)
	}
	if !received {
		e.At = timelineTime(receipt.Submitted)
	}
	if received {
		d.Skills = readDispatchSkills(receipt.Dir)
		d.Validation = readValidation(receipt.Dir)
		e = e.withSkills(d.Skills)
	}
	r.addDispatch(d, 0, e.Source, handoffs, received)
	r.Events = append(r.Events, e)
}

func (r *timelineReport) addDispatch(d *draftDispatch, round int, source string, handoffs map[int]bool, confirmed bool) {
	add := func(e timelineEvent) {
		for i := range r.Events {
			old := &r.Events[i]
			if old.Event != e.Event || old.Issue != e.Issue {
				continue
			}
			same := old.Head == e.Head && old.Base == e.Base && old.At != nil && e.At != nil && old.At.Equal(*e.At)
			if old.DispatchID != "" && e.DispatchID != "" {
				same = old.DispatchID == e.DispatchID
			}
			if same {
				// A reused receipt may have gained runs. linkValidation drops repeats.
				old.runs = slices.Concat(old.runs, e.runs)
				return
			}
		}
		r.Events = append(r.Events, e)
	}
	if i := d.Issue; i != nil && i.Number > 0 && (r.Issue == 0 || i.Number == r.Issue) {
		add(timelineEvent{runs: i.Validation, Source: source, Event: "issue_dispatch", Issue: i.Number, At: parseTimelineTime(i.Started), Head: timelineVersion(i.Head)}.withSkills(i.Skills))
		if !handoffs[i.Number] {
			r.Events = append(r.Events, timelineEvent{Source: source, Event: "draft_found", Issue: i.Number, Head: timelineVersion(i.SubmittedHead)})
			handoffs[i.Number] = true
		}
	}
	if confirmed {
		add(timelineEvent{runs: d.Validation, Source: source, Event: "draft_dispatch", Round: round, At: parseTimelineTime(d.Started), Head: timelineVersion(d.Head), Base: timelineVersion(d.Base)}.withSkills(d.Skills))
	}
}

func (r *timelineReport) addRounds(rows []historyRound, handoffs map[int]bool) {
	const source = "review-rounds"

	last := 0
	for _, row := range rows {
		if row.PR != r.PR || row.repo != r.Repo {
			continue
		}
		if last == 0 && (row.Round > 1 || len(rows) >= maxReviewRounds) {
			r.Notes = append(r.Notes, "Earlier history may be trimmed.")
		}
		if last > 0 && row.Round > last+1 {
			r.Notes = append(r.Notes, "Missing review rounds.")
		}
		last = row.Round
		if d := row.Dispatch; d != nil {
			r.addDispatch(d, row.Round, source, handoffs, true)
		} else {
			r.Notes = append(r.Notes, fmt.Sprintf("Round %d missing dispatch.", row.Round))
		}
		e := timelineEvent{Source: source, Event: "review", Round: row.Round, At: timelineTime(row.at), Head: timelineVersion(row.Head), Base: timelineVersion(row.Base), Result: "unknown"}.withSkills(row.ReviewerSkills)
		if row.Outcome == reviewPassed {
			e.Verified = len(row.VerifiedChecks) + len(row.VerifiedCoverageChecks)
		}
		switch row.Outcome {
		case reviewPassed, reviewNeedsFix, reviewFindingsChanged, reviewRevisionChanged, reviewAborted:
			e.Result = string(row.Outcome)
		}
		if t := row.Timing; t != nil {
			if t.CIWaitMS != nil && *t.CIWaitMS >= 0 {
				e.CI = t.CIWaitMS
			}
			if started := parseTimelineTime(t.ReviewStarted); started != nil {
				r.Events = append(r.Events, timelineEvent{Source: source, Event: "review_started", Round: row.Round, At: started, Head: e.Head, Base: e.Base})
			}
			if t.Resumed != nil && *t.Resumed {
				r.Events = append(r.Events, timelineEvent{Source: source, Event: "resumed", Round: row.Round, At: parseTimelineTime(t.ObservedFrom), Unobserved: true})
				e.Unobserved = true
			}
		}
		r.Events = append(r.Events, e)
	}
}

func (r *timelineReport) finish() {
	r.Status = "ok"
	r.linkValidation()
	slices.SortStableFunc(r.Events, func(a, b timelineEvent) int {
		if a.At == nil && b.At == nil {
			return 0
		}
		if a.At == nil {
			return 1
		}
		if b.At == nil {
			return -1
		}
		return a.At.Compare(*b.At)
	})
	var prev *time.Time
	reviews := 0
	for i := range r.Events {
		e := &r.Events[i]
		if e.Event == "review" {
			reviews++
		}
		if e.At == nil {
			continue
		}
		if e.Unobserved {
			prev = nil
		}
		if e.Event != "review" && e.Event != "draft_dispatch" && e.Event != "issue_dispatch" {
			continue
		}
		if prev != nil {
			seconds := e.At.Sub(*prev).Seconds()
			e.Gap = &seconds
		}
		prev = e.At
	}
	if reviews == 0 {
		r.Notes = append(r.Notes, "No linked review history.")
	}
	if r.Events[len(r.Events)-1].At == nil {
		r.Notes = append(r.Notes, "Unknown times listed last, outside chronological order.")
	}
	r.Notes = append(r.Notes, "Intervals between known dispatches and review results may include missing events or unobserved time.")
}

func (r timelineReport) write(out io.Writer) error {
	var b strings.Builder
	if r.Issue > 0 {
		fmt.Fprintf(&b, "%s issue #%d %s", r.Repo, r.Issue, r.Status)
		if r.PR > 0 {
			fmt.Fprintf(&b, " pr=%d", r.PR)
		}
		b.WriteByte('\n')
	} else {
		fmt.Fprintf(&b, "%s #%d %s\n", r.Repo, r.PR, r.Status)
	}
	for _, e := range r.Events {
		at := "unknown"
		if e.At != nil {
			at = e.At.Format(time.RFC3339Nano)
		}
		fmt.Fprintf(&b, "%s %s %s", at, e.Source, e.Event)
		if e.Attempt != "" {
			fmt.Fprintf(&b, " attempt=%s", e.Attempt)
		}
		if e.PR > 0 {
			fmt.Fprintf(&b, " pr=%d", e.PR)
		}
		if e.Recovery != "" {
			fmt.Fprintf(&b, " recovery=%q", e.Recovery)
		}
		if e.Issue > 0 {
			fmt.Fprintf(&b, " issue=%d", e.Issue)
		}
		if e.Round > 0 {
			fmt.Fprintf(&b, " round=%d", e.Round)
		}
		fmt.Fprintf(&b, " head=%s base=%s result=%s", orDash(e.Head), orDash(e.Base), orDash(e.Result))
		if e.Return != nil {
			e.Return.write(&b)
		}
		if e.SkillStatus != "" {
			fmt.Fprintf(&b, " dispatch_id=%s agent_skill_report=%s", orDash(e.DispatchID), e.SkillStatus)
			if e.Skills != nil {
				fmt.Fprintf(&b, " agent_reported_skills=[%s]", strings.Join(*e.Skills, ","))
			}
		}
		if e.ValidationStatus != "" {
			fmt.Fprintf(&b, " handoff_status=%s validation_status=%s", e.HandoffStatus, e.ValidationStatus)
		}
		if e.Verified > 0 {
			fmt.Fprintf(&b, " runner_verified_checks=%d", e.Verified)
		}
		for _, run := range e.Validation {
			fmt.Fprintf(&b, " validation run_id=%s source=%s head_sha=%s base_sha=%s clean=%t check=%s scope=%s environment=%s duration_seconds=%v exit_code=%d", run.ID, run.Source, run.Head, run.Base, *run.Clean, run.Check, run.Scope, run.Environment, *run.Seconds, *run.Exit)
			if run.Duplicate != "" {
				fmt.Fprintf(&b, " possible_duplicate_of=%s", run.Duplicate)
			}
		}
		if e.CI != nil {
			fmt.Fprintf(&b, " ci_wait_ms=%d", *e.CI)
		}
		if e.Gap != nil {
			fmt.Fprintf(&b, " interval_seconds=%v", *e.Gap)
		}
		if e.Unobserved {
			b.WriteString(" unobserved=true")
		}
		b.WriteByte('\n')
	}
	for _, note := range r.Notes {
		fmt.Fprintln(&b, note)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

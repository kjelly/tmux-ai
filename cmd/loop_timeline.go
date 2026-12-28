package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func newTimelineCommand() *cobra.Command {
	c := loopCommand("timeline", "Show local dispatches, reviews and handoffs for one PR offline")
	c.Args = cobra.NoArgs
	var pr int
	var repo string
	var jsonOutput bool
	c.Flags().IntVar(&pr, "pr", 0, "Pull request number (required)")
	c.Flags().StringVar(&repo, "repo", "", "GitHub repository (owner/name)")
	c.Flags().BoolVar(&jsonOutput, "json", false, "Print report as JSON")
	c.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
	c.RunE = func(cmd *cobra.Command, _ []string) error {
		if pr <= 0 {
			return fmt.Errorf("expected a positive --pr number")
		}
		if repo != "" && (strings.Count(repo, "/") != 1 || !failureRepoPattern.MatchString(historyRepo(repo))) {
			return fmt.Errorf("expected --repo owner/name")
		}
		h, err := readLoopHistory()
		if err != nil {
			return fmt.Errorf("cannot locate local loop history")
		}
		report, err := buildTimeline(h, pr, historyRepo(repo))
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
	DispatchID  string     `json:"dispatch_id,omitempty"`
	SkillStatus string     `json:"agent_skill_report,omitempty"`
	Skills      *[]string  `json:"agent_reported_skills,omitempty"`
	At          *time.Time `json:"time,omitempty"`
	Source      string     `json:"source"`
	Event       string     `json:"event"`
	Issue       int        `json:"issue,omitempty"`
	Round       int        `json:"round,omitempty"`
	Head        string     `json:"head_sha,omitempty"`
	Base        string     `json:"base_sha,omitempty"`
	Result      string     `json:"result,omitempty"`
	CI          *int64     `json:"ci_wait_ms,omitempty"`
	Gap         *float64   `json:"interval_seconds,omitempty"`
	Unobserved  bool       `json:"unobserved,omitempty"`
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
	PR     int             `json:"pr"`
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

func buildTimeline(h loopHistory, pr int, repo string) (timelineReport, error) {
	r := timelineReport{PR: pr, Repo: repo, Status: "no_data", Events: []timelineEvent{}}
	// Resolve identity before joining any sources. A number alone is never a key.
	repos := map[string]bool{}
	unknown := false
	consider := func(source string) {
		if !failureRepoPattern.MatchString(source) {
			unknown = true
			return
		}
		repos[source] = true
	}
	type item struct {
		j historyJob
		t taskView
	}
	var items []item
	for _, j := range h.jobs {
		if j.job.Spec.Options.Forge == "local" {
			continue
		}
		tasks, _ := savedJobTasks(j.job, j.progress, "")
		for _, t := range tasks {
			if t.PR == pr {
				consider(j.repo)
				items = append(items, item{j, t})
			}
		}
	}
	for _, ledger := range h.ledgers {
		for _, row := range ledger {
			if row.PR == pr {
				consider(row.repo)
			}
		}
	}
	if repo == "" {
		if len(repos) > 1 {
			return r, fmt.Errorf("PR #%d occurs in multiple repositories; select one with --repo owner/name", pr)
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
	if !repos[r.Repo] {
		return r, nil
	}

	launches, unreadable, err := loadLaunchRecords()
	if err != nil || len(unreadable) > 0 {
		r.Notes = append(r.Notes, "Agent history unavailable or incomplete.")
	}
	// A handoff and a merge are confirmed states without per-item timestamps.
	handoffs := map[int]bool{}
	for _, ledger := range h.ledgers {
		r.addRounds(ledger, handoffs)
	}
	receipts := map[string]bool{}
	for _, e := range r.Events {
		if e.Event == "issue_dispatch" || e.Event == "draft_dispatch" {
			receipts[e.Event] = true
		}
	}
	for _, it := range items {
		j, t := it.j, it.t
		if j.repo != r.Repo {
			continue
		}
		issue := 0
		if t.Kind == "issue" {
			issue = t.Number
			if !handoffs[issue] {
				r.Events = append(r.Events, timelineEvent{Source: "issue-loop", Event: "draft_found", Issue: issue})
				handoffs[issue] = true
			}
		}
		for _, a := range launches {
			if a.JobID != j.job.ID || a.Item != t.Number {
				continue
			}
			switch prPhase(a.Phase) {
			case issueImplementation, prDraft, prReady:
				if a.Phase == "issue" && issue == 0 {
					continue
				}
				// Launch time alone does not establish prompt delivery.
				if !a.DispatchedAt.IsZero() && !receipts[a.Phase+"_dispatch"] {
					r.Events = append(r.Events, timelineEvent{Source: "agent-sessions", Event: a.Phase + "_dispatch", At: timelineTime(a.DispatchedAt), Issue: issue}.withSkills(nil))
				}
				r.Events = append(r.Events, timelineEvent{Source: "agent-sessions", Event: a.Phase + "_launch", At: timelineTime(a.StartedAt), Issue: issue})
			}
		}
		result, ok := j.progress.Results[t.Number]
		outcome := "recorded"
		if ok && !result.Paused && result.Reason == string(prMerged) {
			outcome = "merged"
		} else if ok && result.Paused {
			outcome = "paused"
		}
		r.Events = append(r.Events, timelineEvent{Source: j.job.Spec.Kind, Event: "task", Issue: issue, Result: outcome})
	}
	r.finish()
	return r, nil
}

func (r *timelineReport) addRounds(rows []historyRound, handoffs map[int]bool) {
	const source = "review-rounds"
	seen := map[[4]string]bool{}
	issues := map[[4]string]bool{}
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
			if i := d.Issue; i != nil && i.Number > 0 {
				e := timelineEvent{Source: source, Event: "issue_dispatch", Issue: i.Number, At: parseTimelineTime(i.Started), Head: timelineVersion(i.Head)}.withSkills(i.Skills)
				key := [4]string{fmt.Sprint(i.Number), e.DispatchID, i.Started, i.Head}
				if !issues[key] {
					issues[key] = true
					r.Events = append(r.Events, e)
				}
				if !handoffs[i.Number] {
					r.Events = append(r.Events, timelineEvent{Source: source, Event: "draft_found", Issue: i.Number, Head: timelineVersion(i.SubmittedHead)})
					handoffs[i.Number] = true
				}
			}
			e := timelineEvent{Source: source, Event: "draft_dispatch", Round: row.Round, At: parseTimelineTime(d.Started), Head: timelineVersion(d.Head), Base: timelineVersion(d.Base)}.withSkills(d.Skills)
			key := [4]string{e.DispatchID, d.Started, d.Head, d.Base}
			if !seen[key] {
				seen[key] = true
				r.Events = append(r.Events, e)
			}
		} else {
			r.Notes = append(r.Notes, fmt.Sprintf("Round %d missing dispatch.", row.Round))
		}
		e := timelineEvent{Source: source, Event: "review", Round: row.Round, At: timelineTime(row.at), Head: timelineVersion(row.Head), Base: timelineVersion(row.Base), Result: "unknown"}.withSkills(row.ReviewerSkills)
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
	fmt.Fprintf(&b, "%s #%d %s\n", r.Repo, r.PR, r.Status)
	for _, e := range r.Events {
		at := "unknown"
		if e.At != nil {
			at = e.At.Format(time.RFC3339Nano)
		}
		fmt.Fprintf(&b, "%s %s %s", at, e.Source, e.Event)
		if e.Issue > 0 {
			fmt.Fprintf(&b, " issue=%d", e.Issue)
		}
		if e.Round > 0 {
			fmt.Fprintf(&b, " round=%d", e.Round)
		}
		fmt.Fprintf(&b, " head=%s base=%s result=%s", orDash(e.Head), orDash(e.Base), orDash(e.Result))
		if e.SkillStatus != "" {
			fmt.Fprintf(&b, " dispatch_id=%s agent_skill_report=%s", orDash(e.DispatchID), e.SkillStatus)
			if e.Skills != nil {
				fmt.Fprintf(&b, " agent_reported_skills=[%s]", strings.Join(*e.Skills, ","))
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

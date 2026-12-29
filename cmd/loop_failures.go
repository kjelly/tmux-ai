package cmd

import (
	"cmp"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

type failureRow struct {
	Category     string   `json:"category"`
	Unlinked     bool     `json:"unlinked"`
	Events       int      `json:"events"`
	Affected     int      `json:"affected_tasks"`
	Repeats      int      `json:"repeats"`
	Seconds      float64  `json:"interval_seconds"`
	Samples      int      `json:"samples"`
	Unknown      int      `json:"unknown"`
	IntervalRank int      `json:"interval_rank,omitempty"`
	Cases        []string `json:"cases"`
}

type failureReport struct {
	Returns  []readyReturn `json:"ready_returns"`
	Failures []*failureRow `json:"failures"`
	Invalid  int           `json:"invalid_records"`
	Note     string        `json:"note"`
}

func reviewFailure(r historyRound) string {
	switch r.Outcome {
	case reviewNeedsFix:
		if r.ReviewerRejected {
			return "rejected"
		}
		return "needs_fix"
	case reviewAborted, reviewRevisionChanged, reviewFindingsChanged:
		return string(r.Outcome)
	}
	return ""
}

// Only emit repository identifiers, never arbitrary selectors or ledger text.
var failureRepoPattern = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9_.-]+/[a-z0-9_.-]+$`)

func summarizeLoopFailures(h loopHistory, w historyWindow) failureReport {
	report := failureReport{Returns: h.readyReturns(w), Failures: []*failureRow{}, Invalid: h.invalid, Note: "Task outcomes and review events overlap. Intervals may include human work and downtime."}
	type key struct {
		category string
		unlinked bool
	}
	rows := map[key]*failureRow{}
	seen := map[key]map[string]bool{}
	add := func(category, id string, unlinked bool) *failureRow {
		k := key{category, unlinked}
		row := rows[k]
		if row == nil {
			row = &failureRow{Category: category, Unlinked: unlinked}
			rows[k] = row
			seen[k] = map[string]bool{}
			report.Failures = append(report.Failures, row)
		}
		row.Events++
		if !seen[k][id] {
			seen[k][id] = true
			row.Cases = append(row.Cases, id)
			row.Affected++
		}
		return row
	}
	for _, f := range h.foreground {
		if !f.matches(w) || f.State == taskRunning || f.State == taskDone {
			continue
		}
		category := f.Reason
		switch category {
		case inputError, "agent_blocked", "agent_exit", "human", "deferred", "cancelled", "interrupted", "failed":
		default:
			category = "unknown"
		}
		id := "fg/" + f.Token
		if f.Issue > 0 {
			id += fmt.Sprintf("/issue/%d", f.Issue)
		}
		if f.PR > 0 {
			id += fmt.Sprintf("/pull/%d", f.PR)
		}
		add(category, id, f.Repo == "")
	}
	for _, j := range h.jobs {
		if !w.includes(j.updated) || w.repo != "" && j.repo != w.repo {
			continue
		}
		tasks, active := savedJobTasks(j.job, j.progress, "")
		for i, t := range tasks {
			result, confirmed := j.progress.Results[t.Number]
			switch {
			case !confirmed && j.failedItem(i, active, t.Number):
				add(j.failureCategory(), t.ID, j.repo == "")
			case result.Paused || (!confirmed && j.job.State == jobDone && i == active && strings.HasPrefix(t.Phase, "left to a person")):
				add("human", t.ID, j.repo == "")
			}
		}
	}
	for l, ledger := range h.ledgers {
		for i, r := range ledger {
			category := reviewFailure(r)
			if category == "" || !w.includes(r.at) || w.repo != "" && r.repo != w.repo {
				continue
			}
			linked := failureRepoPattern.MatchString(r.repo)
			id := fmt.Sprintf("%s/pull/%d", r.repo, r.PR)
			if !linked {
				id = fmt.Sprintf("ledger-%d/pull/%d", l+1, r.PR)
			}
			row := add(category, id, !linked)
			// Ledger position, not timestamp sorting, establishes the next result.
			samePR := func(other historyRound) bool {
				return other.repo == r.repo && other.PR == r.PR && w.includes(other.at)
			}
			if i > 0 && samePR(ledger[i-1]) && reviewFailure(ledger[i-1]) == category {
				row.Repeats++
			}
			if i+1 < len(ledger) && samePR(ledger[i+1]) && !ledger[i+1].at.Before(r.at) {
				row.Samples++
				row.Seconds += ledger[i+1].at.Sub(r.at).Seconds()
			} else {
				row.Unknown++
			}
		}
	}
	for _, row := range report.Failures {
		slices.Sort(row.Cases)
	}
	slices.SortFunc(report.Failures, func(a, b *failureRow) int {
		if a.Seconds != b.Seconds {
			return cmp.Compare(b.Seconds, a.Seconds)
		}
		return strings.Compare(a.Category, b.Category)
	})
	rank := 0
	for _, row := range report.Failures {
		if row.Samples > 0 {
			rank++
			row.IntervalRank = rank
		}
	}
	slices.SortStableFunc(report.Failures, func(a, b *failureRow) int { return cmp.Compare(b.Events, a.Events) })
	return report
}

func (r failureReport) write(out io.Writer) error {
	var b strings.Builder
	fmt.Fprintln(&b, "category unlinked events affected_tasks repeats interval_seconds samples unknown interval_rank cases")
	for _, f := range r.Failures {
		rank := "-"
		if f.IntervalRank > 0 {
			rank = fmt.Sprint(f.IntervalRank)
		}
		fmt.Fprintf(&b, "%s %t %d %d %d %g %d %d %s %s\n", f.Category, f.Unlinked, f.Events, f.Affected, f.Repeats, f.Seconds, f.Samples, f.Unknown, rank, strings.Join(f.Cases, ","))
	}
	fmt.Fprintf(&b, "invalid_records=%d\n%s\n", r.Invalid, r.Note)
	writeReadyReturns(&b, r.Returns)
	_, err := io.WriteString(out, b.String())
	return err
}

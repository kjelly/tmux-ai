package cmd

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

type retroReport struct {
	Returns     []readyReturn             `json:"ready_returns"`
	Rounds      int                       `json:"rounds"`
	Outcomes    map[string]int            `json:"outcomes"`
	UnknownRepo int                       `json:"unknown_repo_rounds"`
	Invalid     int                       `json:"invalid_records"`
	Trimmed     int                       `json:"trimmed_ledgers"`
	Escalated   int                       `json:"escalated"`
	Resumed     int                       `json:"resumed"`
	Transitions []*retroGroup             `json:"by_next_result"`
	Classes     []*retroGroup             `json:"by_rejection_class"`
	Stages      map[string]*retroDuration `json:"stages"`
	Cases       []retroCase               `json:"cases"`
	Note        string                    `json:"note"`
}

type retroCase struct {
	ID            string   `json:"id"`
	Round         int      `json:"round"`
	Next          string   `json:"next"`
	Class         string   `json:"class"`
	Version       string   `json:"version_change"`
	Escalated     bool     `json:"escalated"`
	Resumed       *bool    `json:"resumed"`
	Interval      *float64 `json:"interval_seconds"`
	ToDispatch    *float64 `json:"to_dispatch_seconds"`
	AfterDispatch *float64 `json:"after_dispatch_seconds"`
	Unobserved    *float64 `json:"unobserved_seconds"`
	CI            *float64 `json:"ci_wait_seconds"`
	Review        *float64 `json:"review_seconds"`
}

type retroDuration struct {
	Samples int      `json:"samples"`
	Unknown int      `json:"unknown"`
	Total   *float64 `json:"total_seconds"`
	Median  *float64 `json:"median_seconds"`
	values  []float64
}

func (d *retroDuration) add(seconds *float64) {
	if seconds == nil {
		d.Unknown++
		return
	}
	if d.Total == nil {
		d.Total = new(float64)
	}
	*d.Total += *seconds
	d.Samples++
	d.values = append(d.values, *seconds)
}

func (d *retroDuration) finish() {
	if n := d.Samples; n > 0 {
		slices.Sort(d.values)
		d.Median = new((d.values[(n-1)/2] + d.values[n/2]) / 2)
		d.values = nil
	}
}

type retroGroup struct {
	Name     string         `json:"name"`
	Count    int            `json:"count"`
	TimeRank int            `json:"time_rank,omitempty"`
	Versions map[string]int `json:"version_changes"`
	retroDuration
}

// Keep frequency order and a separate time rank. Unknown intervals do not
// compete with measured zeroes for a time rank.
func rankRetro(cases []retroCase, key func(retroCase) string) []*retroGroup {
	groups := map[string]*retroGroup{}
	rows := []*retroGroup{}
	for _, c := range cases {
		name := key(c)
		if groups[name] == nil {
			groups[name] = &retroGroup{Name: name, Versions: map[string]int{}}
			rows = append(rows, groups[name])
		}
		g := groups[name]
		g.Count++
		g.Versions[c.Version]++
		g.add(c.Interval)
	}
	for _, g := range rows {
		g.finish()
	}
	slices.SortFunc(rows, func(a, b *retroGroup) int {
		if a.Total == nil || b.Total == nil {
			return cmp.Or(cmp.Compare(b.Samples, a.Samples), strings.Compare(a.Name, b.Name))
		}
		return cmp.Or(cmp.Compare(*b.Total, *a.Total), strings.Compare(a.Name, b.Name))
	})
	for i, g := range rows {
		if g.Total != nil {
			g.TimeRank = i + 1
		}
	}
	slices.SortStableFunc(rows, func(a, b *retroGroup) int { return cmp.Compare(b.Count, a.Count) })
	return rows
}

func retroOutcome(r historyRound) string {
	if r.Outcome == reviewPassed {
		return "passed"
	}
	return cmp.Or(reviewFailure(r), "unknown")
}

func retroClass(r historyRound) string {
	switch r.Severity {
	case reviewBlocker, reviewMajor, reviewMinor:
	default:
		return "unknown"
	}
	switch r.Scope {
	case reviewInScope, reviewRegression, reviewEdgeCase:
		return string(r.Severity) + "/" + string(r.Scope)
	}
	return "unknown"
}

func retroVersion(a, b historyRound) string {
	switch {
	case a.Head == "" || b.Head == "" || a.Base == "" || b.Base == "":
		return "unknown"
	case a.Head != b.Head && a.Base != b.Base:
		return "both"
	case a.Head != b.Head:
		return "head"
	case a.Base != b.Base:
		return "base"
	default:
		return "same"
	}
}

func (c *retroCase) measure(start time.Time, next historyRound) {
	t := next.Timing
	if t != nil {
		c.Resumed = t.Resumed
	}
	end := next.at
	if end.IsZero() || end.Before(start) {
		return
	}
	c.Interval = new(end.Sub(start).Seconds())
	if next.Dispatch != nil {
		at, err := time.Parse(time.RFC3339, next.Dispatch.Started)
		if err == nil && !at.Before(start) && !at.After(end) {
			c.ToDispatch = new(at.Sub(start).Seconds())
			c.AfterDispatch = new(end.Sub(at).Seconds())
		}
	}
	if t == nil {
		return
	}
	observed := parseTimelineTime(t.ObservedFrom)
	review := parseTimelineTime(t.ReviewStarted)
	// Ledger results have second precision, but stage timestamps include
	// fractions. A normal observer starts at the previous review's return,
	// before verification. A takeover predating the result overlaps it.
	limit := end.Truncate(time.Second).Add(time.Second)
	if observed == nil || (observed.Before(start) && (t.Resumed == nil || *t.Resumed)) {
		return
	}
	if review == nil || review.Before(*observed) || review.Before(start) || !review.Before(limit) {
		return
	}
	if !observed.After(end) {
		c.Unobserved = new(max(0, observed.Sub(start)).Seconds())
	}
	if ms := t.CIWaitMS; ms != nil && *ms >= 0 && *ms <= review.Sub(*observed).Milliseconds() && *ms <= review.Sub(start).Milliseconds() {
		c.CI = new(float64(*ms) / 1000)
	}
	if ms := t.ReviewMS; ms != nil && *ms >= 0 && *ms <= (limit.Sub(*review)-time.Nanosecond).Milliseconds() {
		c.Review = new(float64(*ms) / 1000)
	}
}

func summarizeRetro(h loopHistory, w historyWindow) retroReport {
	s := retroReport{
		Returns: h.readyReturns(w),
		Invalid: h.invalid, Outcomes: map[string]int{}, Cases: []retroCase{},
		Stages: map[string]*retroDuration{"to_dispatch": {}, "after_dispatch": {}, "unobserved": {}, "ci_wait": {}, "review": {}},
		Note:   "Ready returns are separate from local reviewed rounds (up to 50 per ledger). No pre-review failures, downtime causes or post-merge regressions. Wall intervals may overlap and include human work or downtime. Stage observations overlap dispatch splits. Repeated rejection does not establish a shared cause.",
	}
	for l, ledger := range h.ledgers {
		included := false
		for i, r := range ledger {
			// Select the physical neighbor before filtering, never bridge a
			// missing or excluded row or join separate ledgers by PR number.
			var next *historyRound
			if i+1 < len(ledger) && ledger[i+1].PR == r.PR && ledger[i+1].repo == r.repo {
				next = &ledger[i+1]
			}
			if !w.includes(r.at) {
				continue
			}
			linked := failureRepoPattern.MatchString(r.repo)
			if !linked {
				s.UnknownRepo++
			}
			if w.repo != "" && (!linked || r.repo != w.repo) {
				continue
			}
			if !included && ledger[0].Round > 1 {
				s.Trimmed++
			}
			included = true
			s.Rounds++
			result := retroOutcome(r)
			s.Outcomes[result]++
			if r.Escalated {
				s.Escalated++
			}
			if result != "rejected" {
				continue
			}
			source := r.repo
			if !linked {
				source = fmt.Sprintf("ledger-%d", l+1)
			}
			c := retroCase{
				ID: fmt.Sprintf("%s/pull/%d", source, r.PR), Round: r.Round,
				Class: retroClass(r), Escalated: r.Escalated,
				Next: "unknown", Version: "unknown",
			}
			if next != nil {
				c.Next = retroOutcome(*next)
				c.Version = retroVersion(r, *next)
				c.measure(r.at, *next)
			}
			if c.Resumed != nil && *c.Resumed {
				s.Resumed++
			}
			s.Cases = append(s.Cases, c)
			s.Stages["to_dispatch"].add(c.ToDispatch)
			s.Stages["after_dispatch"].add(c.AfterDispatch)
			s.Stages["unobserved"].add(c.Unobserved)
			s.Stages["ci_wait"].add(c.CI)
			s.Stages["review"].add(c.Review)
		}
	}
	for _, stage := range s.Stages {
		stage.finish()
	}
	s.Transitions = rankRetro(s.Cases, func(c retroCase) string { return c.Next })
	s.Classes = rankRetro(s.Cases, func(c retroCase) string { return c.Class })
	return s
}

func (s retroReport) write(out io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "rounds=%d unknown_repo_rounds=%d invalid_records=%d trimmed_ledgers=%d escalated=%d resumed=%d\n", s.Rounds, s.UnknownRepo, s.Invalid, s.Trimmed, s.Escalated, s.Resumed)
	for _, k := range slices.Sorted(maps.Keys(s.Outcomes)) {
		fmt.Fprintf(&b, "%s=%d ", k, s.Outcomes[k])
	}
	fmt.Fprintln(&b)
	writeGroups := func(label string, rows []*retroGroup) {
		fmt.Fprintln(&b, label, "count samples unknown total_seconds median_seconds time_rank version_changes")
		for _, g := range rows {
			rank := "unknown"
			if g.TimeRank > 0 {
				rank = fmt.Sprint(g.TimeRank)
			}
			fmt.Fprintln(&b, g.Name, g.Count, g.Samples, g.Unknown, statsValue(g.Total), statsValue(g.Median), rank, g.Versions)
		}
	}
	writeGroups("by_next_result", s.Transitions)
	writeGroups("by_rejection_class", s.Classes)
	fmt.Fprintln(&b, "stage samples unknown total_seconds median_seconds")
	for _, k := range slices.Sorted(maps.Keys(s.Stages)) {
		d := s.Stages[k]
		fmt.Fprintln(&b, k, d.Samples, d.Unknown, statsValue(d.Total), statsValue(d.Median))
	}
	fmt.Fprintln(&b, "id round next class version_change escalated resumed interval_seconds to_dispatch_seconds after_dispatch_seconds unobserved_seconds ci_wait_seconds review_seconds")
	for _, c := range s.Cases {
		resumed := "unknown"
		if c.Resumed != nil {
			resumed = fmt.Sprint(*c.Resumed)
		}
		fmt.Fprintln(&b, c.ID, c.Round, c.Next, c.Class, c.Version, c.Escalated, resumed, statsValue(c.Interval), statsValue(c.ToDispatch), statsValue(c.AfterDispatch), statsValue(c.Unobserved), statsValue(c.CI), statsValue(c.Review))
	}
	fmt.Fprintln(&b, s.Note)
	writeReadyReturns(&b, s.Returns)
	_, err := io.WriteString(out, b.String())
	return err
}

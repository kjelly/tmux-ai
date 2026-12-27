package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Only complete declarations can add work. In particular a parent reference,
// an example, or a qualified owner/repo#123 must not start a local issue.
var (
	blockedByLine      = regexp.MustCompile(`(?i)^(?:[-*+]\s+)?blocked by:?\s+(#[1-9][0-9]*(?:\s*,\s*#[1-9][0-9]*)*)\.?$`)
	prerequisiteLine   = regexp.MustCompile(`^(?:拆自 #[1-9][0-9]*。\s*)?前置 PR 須先合併（(#[1-9][0-9]*(?:、#[1-9][0-9]*)*)）。?$`)
	dependencyLanguage = regexp.MustCompile(`(?i)\b(?:blocked by|depends on|requires?|prerequisites?|must (?:be )?merge[d]?|wait for)\b|前置|須先合併|必須先|依賴|合併後`)
	localIssueRef      = regexp.MustCompile(`(?:^|[^[:alnum:]_./-])#([1-9][0-9]*)\b`)
)

func issueProse(body string) []string {
	var lines []string
	fence := ""
	comment := false
	for raw := range strings.SplitSeq(body, "\n") {
		line := strings.TrimSpace(raw)
		if fence != "" {
			if strings.HasPrefix(line, fence) && strings.Trim(line, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if comment || strings.Contains(line, "<!--") {
			comment = !strings.Contains(line, "-->")
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fence = line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
			continue
		}
		if strings.HasPrefix(raw, "    ") || strings.HasPrefix(raw, "\t") || strings.HasPrefix(line, ">") {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

func issueRefs(line string) []int {
	var ids []int
	for _, m := range localIssueRef.FindAllStringSubmatch(line, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && !slices.Contains(ids, n) {
			ids = append(ids, n)
		}
	}
	return ids
}

func declaredDependencies(lines []string) []int {
	var ids []int
	for _, line := range lines {
		m := blockedByLine.FindStringSubmatch(line)
		if m == nil {
			m = prerequisiteLine.FindStringSubmatch(line)
		}
		if m != nil {
			ids = append(ids, issueRefs(m[1])...)
		}
	}
	return ids
}

type dependencyReport struct {
	Status    string `json:"status"`
	Reason    string `json:"reason"`
	BlockedBy []int  `json:"blocked_by"`
	Evidence  string `json:"evidence"`
}

// Require the original text and a complete, unqualified reference for every
// reported issue. Revalidate this again on retries and after job resumption.
func (r dependencyReport) matches(number int, lines []string) bool {
	if r.Status != "blocked" || r.Reason != "dependency" || len(r.BlockedBy) == 0 || !dependencyLanguage.MatchString(r.Evidence) {
		return false
	}
	refs := issueRefs(r.Evidence)
	for _, n := range r.BlockedBy {
		if n == number || !slices.Contains(refs, n) {
			return false
		}
	}
	for _, line := range lines {
		if strings.Contains(line, r.Evidence) && !strings.Contains(line, "`") {
			all := issueRefs(line)
			if !slices.ContainsFunc(r.BlockedBy, func(n int) bool { return !slices.Contains(all, n) }) {
				return true
			}
		}
	}
	return false
}

func (l *issueLoop) agentDependency(ctx context.Context, status issueLoopStatus, data []byte) error {
	var r dependencyReport
	n := status.Issue.Number
	if json.Unmarshal(data, &r) != nil || !r.matches(n, issueProse(status.Issue.Body)) {
		return nil
	}
	open, err := l.openReferences(ctx, n, r.BlockedBy, nil)
	if err != nil {
		return err
	}
	if len(open) == 0 {
		return nil
	}
	if l.dependencies.Reports == nil {
		l.dependencies.Reports = make(map[int]dependencyReport)
	}
	l.dependencies.Reports[n] = r
	return l.waitForDependencies(open, true)
}

func (l *issueLoop) openReferences(ctx context.Context, number int, refs []int, urls []string) ([]string, error) {
	seen := map[int]bool{}
	for _, n := range refs {
		if seen[n] || l.simulatedDone[n] {
			continue
		}
		seen[n] = true
		url := fmt.Sprintf("%s/issues/%d", l.repo.URL, n)
		if slices.Contains(urls, url) {
			continue
		}
		s, err := l.queryWithRetry(ctx, n)
		if err != nil {
			// A declared prerequisite that GitHub does not return as an Issue,
			// such as a pull request or a number that does not exist, can never
			// close by itself. Wait only this item out and keep the batch's
			// independent work.
			if errors.Is(err, errIssueNotFound) {
				return nil, deferredTrackingIssue{
					reason: fmt.Sprintf("prerequisite #%d is not an issue in %s; correct the blocking reference before running it again", n, l.repo.path),
					plain:  true,
				}
			}
			return nil, fmt.Errorf("check prerequisite #%d of #%d: %w", n, number, err)
		}
		switch s.Issue.State {
		case "OPEN":
			fmt.Fprintf(l.out, "Issue #%d: open prerequisite #%d from issue text.\n", number, n)
			urls = append(urls, url)
		case "CLOSED":
		default:
			return nil, fmt.Errorf("unexpected state for prerequisite #%d: %q", n, s.Issue.State)
		}
	}
	return urls, nil
}

func (l *issueLoop) openDependencies(ctx context.Context, status issueLoopStatus) ([]string, error) {
	n := status.Issue.Number
	urls, err := l.openTrackingRelationsWithRetry(ctx, n, "dependencies/blocked_by")
	if err != nil {
		return nil, err
	}
	lines := issueProse(status.Issue.Body)
	refs := declaredDependencies(lines)
	if report, ok := l.dependencies.Reports[n]; ok && report.matches(n, lines) {
		refs = append(refs, report.BlockedBy...)
	}
	return l.openReferences(ctx, n, refs, filterSimulatedIssues(urls, l.repo, l.simulatedDone))
}

func (l *issueLoop) waitForDependencies(urls []string, plain bool) deferredTrackingIssue {
	d := deferredTrackingIssue{reason: "open blocking issues: " + strings.Join(urls, ", "), plain: plain, retryable: !plain}
	for _, u := range urls {
		if n, ok := l.repo.parseIssueURL(u); ok {
			d.deps = append(d.deps, n)
		}
	}
	return d
}

// The original batch stays immutable. Extra holds only work appended after
// a pass, so a background worker can resume by the same absolute index.
type issueDependencyState struct {
	Planned   map[int]bool             `json:",omitempty"`
	Attempted map[int]string           `json:",omitempty"`
	Waiting   map[int][]int            `json:",omitempty"`
	Reports   map[int]dependencyReport `json:",omitempty"`
	Extra     []int                    `json:",omitempty"`
	Woken     map[int][]int            `json:",omitempty"`
}

func (l *issueLoop) prepareDependencies(options prLoopOptions) {
	if len(options.jobNumbers) > 0 {
		l.numbers = options.jobNumbers
	}
	if p := options.jobProgress; p != nil {
		if p.Dependencies != nil {
			l.dependencies = *p.Dependencies
		}
		p.Dependencies = &l.dependencies
	}
	if l.dependencies.Planned == nil {
		l.dependencies.Planned = make(map[int]bool)
	}
	if l.dependencies.Attempted == nil {
		l.dependencies.Attempted = make(map[int]string)
	}
	l.simulatedDone = l.dependencies.Planned
}

func (l *issueLoop) recordWait(item int, d deferredTrackingIssue) {
	if len(d.deps) == 0 {
		delete(l.dependencies.Waiting, item)
		return
	}
	if l.dependencies.Waiting == nil {
		l.dependencies.Waiting = map[int][]int{}
	}
	l.dependencies.Waiting[item] = d.deps
}

// Only a verified closure can wake a waiting item, once per prerequisite.
// Open blockers never cause polling. Expansion takes the normal admission,
// tracking, checkout and PR paths on the next pass.
func (l *issueLoop) nextDependencyRound(ctx context.Context, deferred []int, attempted map[int]string) ([]int, error) {
	state := &l.dependencies
	if len(state.Waiting) == 0 {
		return nil, nil
	}
	var next []int
	seen := map[int]bool{}
	for _, n := range l.numbers {
		seen[n] = true
	}
	for _, n := range state.Extra {
		seen[n] = true
	}
	for n := range attempted {
		seen[n] = true
	}
	closed := map[int]bool{}
	for _, item := range deferred {
		if err := stopBeforeWork(ctx); err != nil {
			return nil, err
		}
		wake := false
		for _, n := range state.Waiting[item] {
			if slices.Contains(state.Woken[item], n) {
				continue
			}
			if !seen[n] && !l.options.IncludeDependencies && !l.simulatedDone[n] {
				continue
			}
			if _, read := closed[n]; !read {
				closed[n] = l.simulatedDone[n]
				if !closed[n] && !l.options.DryRun {
					s, err := l.queryWithRetry(ctx, n)
					if err != nil {
						return nil, err
					}
					if s.Issue.State != "OPEN" && s.Issue.State != "CLOSED" {
						return nil, fmt.Errorf("unexpected prerequisite #%d state %q", n, s.Issue.State)
					}
					closed[n] = s.Issue.State == "CLOSED"
				}
			}
			if closed[n] {
				if state.Woken == nil {
					state.Woken = map[int][]int{}
				}
				state.Woken[item] = append(state.Woken[item], n)
				wake = true
			} else if !seen[n] && l.options.IncludeDependencies {
				fmt.Fprintf(l.out, "Including prerequisite #%d for issue #%d.\n", n, item)
				next = append(next, n)
				seen[n] = true
			}
		}
		if wake {
			fmt.Fprintf(l.out, "Rechecking issue #%d after prerequisite completion.\n", item)
			next = append(next, item)
		}
	}
	if len(next) == 0 {
		if cycle := findDependencyCycle(deferred, state.Waiting); len(cycle) > 0 {
			fmt.Fprintf(l.out, "Unresolved dependency cycle: %s.\n", formatIssueCycle(cycle))
		}
	}
	state.Extra = append(state.Extra, next...)
	return next, nil
}

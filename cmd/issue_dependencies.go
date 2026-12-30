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
const (
	reportedRefs = `#[1-9][0-9]*(?:\s*(?:,|、| and )\s*#[1-9][0-9]*)*`
	directRef    = `#[1-9][0-9]*(?:（[A-Za-z][A-Za-z0-9]*）)?`
)

var (
	dependencyDeclarations = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^(?:[-*+]\s+)?blocked by:?\s+(#[1-9][0-9]*(?:\s*,\s*#[1-9][0-9]*)*)\.?$`),
		regexp.MustCompile(`^(?:拆自 #[1-9][0-9]*。\s*)?前置 PR 須先合併（(#[1-9][0-9]*(?:、#[1-9][0-9]*)*)）。?$`),
		regexp.MustCompile(`^\*\*直接相依\*\*[ \x{3000}]+(` + directRef + `(?:、` + directRef + `)*)$`),
	}
	dependencyLanguage = regexp.MustCompile(`(?i)\b(?:blocked by|depends on|requires?|prerequisites?|must (?:be )?merge[d]?|wait for)\b|前置|須先合併|必須先|依賴|合併後`)
	parenthetical      = regexp.MustCompile(`[(（]([^()（）]*)[)）]`)
	sentenceEnd        = regexp.MustCompile(`[;；。]|\.\s`)
	tableRefs          = regexp.MustCompile(`(?i)^` + reportedRefs + `$`)
	tableSeparator     = regexp.MustCompile(`^:?-+:?$`)
	localIssueRef      = regexp.MustCompile(`(?:^|[^[:alnum:]_./-])#([1-9][0-9]*)\b`)
)

func issueProse(body string) []string {
	var lines []string
	fence := ""
	comment := false
	for raw := range strings.SplitSeq(body, "\n") {
		// Keep excluded lines as boundaries between Markdown table rows.
		lines = append(lines, "")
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
		lines[len(lines)-1] = line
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

func declaredPrerequisites(line string) []int {
	for _, declaration := range dependencyDeclarations {
		if m := declaration.FindStringSubmatch(line); m != nil {
			return issueRefs(m[1])
		}
	}
	return nil
}

func declaredDependencies(lines []string) []int {
	var ids []int
	for _, line := range lines {
		ids = append(ids, declaredPrerequisites(line)...)
	}
	return ids
}

type dependencyReport struct {
	Status    string `json:"status"`
	Reason    string `json:"reason"`
	BlockedBy []int  `json:"blocked_by"`
	Evidence  string `json:"evidence"`
}

func tableCells(line string) []string {
	if !strings.Contains(line, "|") || strings.ContainsAny(line, "\\`") {
		return nil
	}
	cells := strings.Split(strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|"), "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

// Bind a quoted row to its own table header and the issue being implemented.
func tablePrerequisites(number int, lines []string, row int) []int {
	cells := tableCells(lines[row])
	if len(cells) < 2 {
		return nil
	}
	start := row
	for start > 0 && len(tableCells(lines[start-1])) == len(cells) {
		start--
	}
	if row < start+2 {
		return nil
	}
	for _, sep := range tableCells(lines[start+1]) {
		if !tableSeparator.MatchString(sep) {
			return nil
		}
	}
	item, deps := -1, -1
	for i, header := range tableCells(lines[start]) {
		switch strings.ToLower(header) {
		case "issue", "item", "項目", "議題":
			if item >= 0 {
				return nil
			}
			item = i
		case "requires", "blocked by", "depends on", "prerequisite", "prerequisites", "dependencies", "前置 issue", "前置", "前置條件", "依賴":
			if deps >= 0 {
				return nil
			}
			deps = i
		}
	}
	if item < 0 || deps < 0 || cells[item] != fmt.Sprintf("#%d", number) {
		return nil
	}
	if tableRefs.MatchString(cells[deps]) {
		return issueRefs(cells[deps])
	}
	return nil
}

// Take references only from sentences that state a dependency. An aside such as
// "(see #12)" stands alone, while "(#11, #12)" belongs to its sentence.
func prosePrerequisites(quote string) []int {
	var asides []string
	text := parenthetical.ReplaceAllStringFunc(quote, func(s string) string {
		inner := strings.TrimSpace(parenthetical.FindStringSubmatch(s)[1])
		if tableRefs.MatchString(inner) {
			return s
		}
		asides = append(asides, inner)
		return " "
	})
	var ids []int
	for _, sentence := range append(sentenceEnd.Split(text, -1), asides...) {
		if dependencyLanguage.MatchString(sentence) {
			ids = append(ids, issueRefs(sentence)...)
		}
	}
	return ids
}

func quotedPrerequisites(number int, lines []string, quote string) ([]int, error) {
	found := false
	for i, line := range lines {
		if !strings.Contains(line, quote) || strings.Contains(line, "`") {
			continue
		}
		found = true
		if line == quote {
			if ids := declaredPrerequisites(line); len(ids) > 0 {
				return ids, nil
			}
		}
		var ids []int
		if !strings.Contains(line, "|") {
			ids = prosePrerequisites(quote)
		} else if line == quote {
			ids = tablePrerequisites(number, lines, i)
		}
		// A quote cut inside #110 must not verify #11.
		all := issueRefs(line)
		ids = slices.DeleteFunc(ids, func(n int) bool { return !slices.Contains(all, n) })
		if len(ids) > 0 {
			return ids, nil
		}
	}
	if !found {
		return nil, fmt.Errorf("dependency evidence does not match issue #%d prose", number)
	}
	return nil, fmt.Errorf("no explicit local prerequisites for #%d in quoted line", number)
}

func (r dependencyReport) validate(number int, lines []string) error {
	if r.Status != "blocked" || r.Reason != "dependency" || len(r.BlockedBy) == 0 || strings.TrimSpace(r.Evidence) == "" {
		return errors.New("incomplete dependency report")
	}
	var refs []int
	for raw := range strings.SplitSeq(strings.TrimSpace(r.Evidence), "\n") {
		quote := strings.TrimSpace(raw)
		if quote == "" {
			continue
		}
		ids, err := quotedPrerequisites(number, lines, quote)
		if err != nil {
			return err
		}
		refs = append(refs, ids...)
	}
	for _, n := range r.BlockedBy {
		if n == number || !slices.Contains(refs, n) {
			return fmt.Errorf("#%d is not a verified prerequisite of #%d", n, number)
		}
	}
	return nil
}

func (l *issueLoop) agentDependency(ctx context.Context, status issueLoopStatus, data []byte) (string, error) {
	var r dependencyReport
	n := status.Issue.Number
	if err := json.Unmarshal(data, &r); err != nil {
		if strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
			return "invalid dependency JSON", nil
		}
		return "", nil
	}
	var invalid error
	open, err := l.retryDependencyRead(ctx, status, func(ctx context.Context, current issueLoopStatus) ([]string, error) {
		invalid = r.validate(n, issueProse(current.Issue.Body))
		if invalid != nil {
			return nil, nil
		}
		return l.openReferences(ctx, n, r.BlockedBy, nil)
	})
	if err != nil {
		return "", err
	}
	if invalid != nil {
		return invalid.Error(), nil
	}
	if len(open) == 0 {
		return "no reported prerequisite is open", nil
	}
	if l.dependencies.Reports == nil {
		l.dependencies.Reports = make(map[int]dependencyReport)
	}
	l.dependencies.Reports[n] = r
	return "", l.waitForDependencies(open, true)
}

// Retry the entire read so a later prerequisite failure cannot preserve stale
// evidence or earlier open states. Never replay the agent handoff.
func (l *issueLoop) retryDependencyRead(ctx context.Context, status issueLoopStatus, read func(context.Context, issueLoopStatus) ([]string, error)) ([]string, error) {
	if l.options.PhaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, l.options.PhaseTimeout)
		defer cancel()
	}
	n := status.Issue.Number
	first := true
	return retryGitHubRead(ctx, l.out, fmt.Sprintf("Issue #%d prerequisites", n), l.retryInterval(), func() ([]string, error) {
		if !first {
			fresh, err := l.queryOnce(ctx, n)
			if err != nil {
				return nil, err
			}
			status = fresh
		}
		first = false
		return read(ctx, status)
	})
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
		s, err := l.queryOnce(ctx, n)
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
	return l.retryDependencyRead(ctx, status, func(ctx context.Context, status issueLoopStatus) ([]string, error) {
		n := status.Issue.Number
		urls, err := l.openTrackingRelations(ctx, n, "dependencies/blocked_by")
		if err != nil {
			return nil, err
		}
		lines := issueProse(status.Issue.Body)
		refs := declaredDependencies(lines)
		if report, ok := l.dependencies.Reports[n]; ok && report.validate(n, lines) == nil {
			refs = append(refs, report.BlockedBy...)
		}
		return l.openReferences(ctx, n, refs, filterSimulatedIssues(urls, l.repo, l.simulatedDone))
	})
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

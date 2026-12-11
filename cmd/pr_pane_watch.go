package cmd

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

type prPaneActivity int

const (
	prPaneUnknown prPaneActivity = iota + 1
	prPaneWorking
	prPaneNeedsInput
	prPanePrompt
	prPaneReturnedToPrompt
	prPaneExited
	prPaneShell
	prPaneInMode
	prPaneUnavailable
)

const prHorizontalSpace = `[\t\p{Zs}]`

var (
	prWorkingLine        = regexp.MustCompile(`(?i)(?:^|[ (·•])(?:esc|ctrl\+c) to interrupt\)?(?: · .+)?$`)
	prInputLine          = regexp.MustCompile(`(?i)^[│\s]*(?:waiting for (?:your )?(?:approval|input)[.!…]?|would you like to run (?:the following|this) command\?|do you want to proceed\?|press enter to confirm or esc to cancel\.?)[│\s]*$`)
	prPromptLine         = regexp.MustCompile(`^(?:[›❯](?:` + prHorizontalSpace + `.*)?|>)$`)
	prNumberedSelection  = regexp.MustCompile(`^[›❯>]` + prHorizontalSpace + `*[0-9]+[.)](?:` + prHorizontalSpace + `|$)`)
	prHorizontalRule     = regexp.MustCompile(`^─{3,}$`)
	agyWorkingFooter     = regexp.MustCompile(`(?i)^esc to cancel(?:` + prHorizontalSpace + `{2,}\S.*)?$`)
	agyRunningTimer      = regexp.MustCompile(`^● +\[[0-9]{2}:[0-9]{2}:[0-9]{2}\] .+ timer running$`)
	agySpinner           = regexp.MustCompile(`^[⠀-⣿]+\s+`)
	agyProgressAge       = regexp.MustCompile(`(?: ·)?\s+[0-9]+[hms](?:[0-9]+[ms])*$`)
	claudeBackgroundTask = regexp.MustCompile(`(?:^| · |, )[1-9][0-9]* (?:shells?|monitors?)(?:, ?| · |$)`)
	openCodeBorder       = regexp.MustCompile(`^( *)╹(▀{3,})(?: |$)`)
	openCodeCommands     = regexp.MustCompile(`(?:^|\s)\S+\s+commands(?:\s|$)`)
	openCodeInterrupt    = regexp.MustCompile(`(?:^|\s)esc\s+(?:again to )?interrupt(?:\s|$)`)
	openCodePalette      = regexp.MustCompile(`\bSearch commands[ \t]{2,}esc(?:\s|$)`)
	piContextUsage       = regexp.MustCompile(`(?:^| )(?:(?:[0-9]+(?:\.[0-9]+)?)%|\?)/[0-9]+(?:\.[0-9]+)?[kKmM]?(?: |$)`)
)

// OpenCode centers the composer on its home screen and moves it to the
// bottom of the conversation. Use its border to find the input and shortcut
// rows in either layout, including panes where a sidebar shares those rows.
func inspectOpenCodeComposer(lines []string) (start, end int, activity prPaneActivity) {
	start, end, _, _, activity = inspectOpenCodeComposerSpan(lines)
	return start, end, activity
}

// inspectOpenCodeComposerSpan also returns the composer's columns, which is
// where its footer sits on a row that a sidebar may share.
func inspectOpenCodeComposerSpan(lines []string) (start, end, left, right int, activity prPaneActivity) {
	for row := len(lines) - 2; row >= 4; row-- {
		border := openCodeBorder.FindStringSubmatch(lines[row])
		if border == nil {
			continue
		}
		left = len(border[1])
		right = left + 1 + len([]rune(border[2]))
		composerText := func(line string) string {
			columns := []rune(line)
			return string(columns[min(left, len(columns)):min(right, len(columns))])
		}
		model := composerText(lines[row-1])
		if !strings.HasPrefix(model, "┃  ") || !strings.Contains(model, " · ") {
			continue
		}
		footer := composerText(lines[row+1])
		if openCodeInterrupt.MatchString(footer) {
			return row + 1, row + 2, left, right, prPaneWorking
		}
		if !openCodeCommands.MatchString(footer) {
			continue
		}
		// An empty composer has one input row, surrounded by padding. A
		// session may omit the placeholder after its first prompt.
		input, bordered := strings.CutPrefix(composerText(lines[row-3]), "┃")
		input = strings.TrimSpace(input)
		if bordered && strings.TrimSpace(composerText(lines[row-4])) == "┃" &&
			strings.TrimSpace(composerText(lines[row-2])) == "┃" &&
			(input == "" || strings.HasPrefix(input, "Ask anything…")) {
			return row - 4, row + 2, left, right, prPanePrompt
		}
		return 0, 0, 0, 0, prPaneNeedsInput
	}
	return 0, 0, 0, 0, prPaneUnknown
}

// Pi's default editor draws a blank input row between two horizontal rules.
// Its working status can replace the top rule, and its footer may include an
// extra status row from extensions.
func inspectPiEditor(lines []string) (start, end int, activity prPaneActivity) {
	for stats := len(lines) - 1; stats >= max(4, len(lines)-2); stats-- {
		bottom := stats - 2
		cwd := lines[stats-1]
		if !piContextUsage.MatchString(lines[stats]) || !prHorizontalRule.MatchString(lines[bottom]) ||
			!(strings.HasPrefix(cwd, "/") || strings.HasPrefix(cwd, "~")) {
			continue
		}
		top := lines[bottom-2]
		if strings.HasPrefix(top, "── ") {
			return bottom - 2, bottom + 1, prPaneWorking
		}
		if top == lines[bottom] && strings.TrimSpace(lines[bottom-1]) == "" {
			return bottom - 2, bottom + 1, prPanePrompt
		}
		return 0, 0, prPaneNeedsInput
	}
	return 0, 0, prPaneUnknown
}

// agy leaves the composer visible while working. Its shortcut footer can even
// return to the idle label while the panel above shows a subagent or timer.
func agyIsWorking(lines []string) bool {
	footer := len(lines) - 1
	if footer < 1 || !prHorizontalRule.MatchString(strings.TrimSpace(lines[footer-1])) {
		return false
	}
	label := strings.TrimSpace(lines[footer])
	if agyWorkingFooter.MatchString(label) {
		return true
	}
	if !strings.HasPrefix(label, "? for shortcuts") ||
		!(strings.HasSuffix(label, " subagent(s)") || strings.HasSuffix(label, " task(s) · /tasks")) {
		return false
	}
	for row := footer - 2; row >= 0; row-- {
		line := strings.TrimSpace(lines[row])
		if prHorizontalRule.MatchString(line) {
			break
		}
		if strings.HasPrefix(line, "● Agent(") || agyRunningTimer.MatchString(line) {
			return true
		}
	}
	return false
}

// Claude shows its input prompt while a background shell or monitor is running.
// Use the current footer next to its composer, not earlier turn summaries.
func claudeHasBackgroundTasks(lines []string) bool {
	footer := len(lines) - 1
	if footer < 3 || !claudeBackgroundTask.MatchString(strings.TrimSpace(lines[footer])) {
		return false
	}
	for row := max(1, footer-4); row+1 < footer; row++ {
		if strings.HasPrefix(strings.TrimSpace(lines[row]), "❯") &&
			prHorizontalRule.MatchString(strings.TrimSpace(lines[row-1])) &&
			prHorizontalRule.MatchString(strings.TrimSpace(lines[row+1])) {
			return true
		}
	}
	return false
}

// Inspect controls near the bottom of the visible screen so older transcript
// text is less likely to be mistaken for a current prompt. Compare output
// separately from recognizable control rows like the busy timer.
func inspectPRPaneScreen(screen string) (prPaneActivity, string) {
	activity, output, _ := inspectPRPaneRows(screen)
	return activity, output
}

// inspectPRPaneRows also returns every row as diagnosis evidence: the row as it
// is, except that a progress indicator found on it has its repainting parts
// normalized. See prPaneEvidenceKey.
func inspectPRPaneRows(screen string) (activity prPaneActivity, output string, evidence []string) {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	evidence = make([]string, len(lines))
	firstControlRow := max(0, len(lines)-16)
	firstPromptRow := max(0, len(lines)-6)
	composerStart, composerEnd, composerLeft, composerRight, openCode := inspectOpenCodeComposerSpan(lines)
	piStart, piEnd, pi := inspectPiEditor(lines)
	agyWorking := agyIsWorking(lines)
	working := openCode == prPaneWorking || pi == prPaneWorking || agyWorking || claudeHasBackgroundTasks(lines)
	needsInput := openCode == prPaneNeedsInput || pi == prPaneNeedsInput
	prompt := openCode == prPanePrompt || pi == prPanePrompt
	composer := composerRows(lines)
	kept := make([]string, 0, len(lines))
	for row, line := range lines {
		evidence[row] = strings.TrimRight(line, " \t\r")
		switch trimmed := strings.TrimSpace(line); {
		case trimmed == "":
		case openCodePalette.MatchString(trimmed):
			needsInput = true
		case row >= composerStart && row < composerEnd:
			if openCode == prPaneWorking {
				evidence[row] = openCodeFooterEvidence(line, composerLeft, composerRight)
			}
		case row >= piStart && row < piEnd:
			if pi == prPaneWorking && row == piStart {
				evidence[row] = piStatusEvidence(line)
			}
		case row >= firstControlRow && prInputLine.MatchString(trimmed):
			needsInput = true
		case row >= firstPromptRow && prNumberedSelection.MatchString(trimmed):
			needsInput = true
		case row == len(lines)-1 && agyWorking:
		case agyWorking && (agySpinner.MatchString(trimmed) || strings.HasPrefix(trimmed, "● Agent(")):
			progress := agyProgressAge.ReplaceAllString(agySpinner.ReplaceAllString(trimmed, ""), "")
			kept = append(kept, progress)
			evidence[row] = progress
		case row >= firstControlRow && prWorkingLine.MatchString(trimmed):
			working = true
			if !composer[row] {
				evidence[row] = workingLineEvidence(line)
			}
		case pi == prPaneUnknown && row >= firstPromptRow && prPromptLine.MatchString(trimmed):
			prompt = true
		default:
			kept = append(kept, line)
		}
	}
	activity = prPaneUnknown
	switch {
	case needsInput:
		activity = prPaneNeedsInput
	case working:
		activity = prPaneWorking
	case prompt:
		activity = prPanePrompt
	}
	return activity, strings.TrimSpace(strings.Join(kept, "\n")), evidence
}

var (
	prEvidenceDuration = regexp.MustCompile(`\b[0-9]+(?:\.[0-9]+)?[ ]?(?:ms|s|m|h)(?:[ ]?[0-9]+(?:\.[0-9]+)?[ ]?(?:ms|s|m|h))*\b`)
	prEvidenceTokens   = regexp.MustCompile(`([↑↓])[ ]?[0-9]+(?:[.,][0-9]+)*[kKmM]?`)
	prEvidenceSpinner  = regexp.MustCompile(`^(\s*)[⠀-⣿✢✳✶✻✽∗*·•]+(\s)`)
	prEvidenceBraille  = regexp.MustCompile(`[⠀-⣿]+`)
	prEvidenceBar      = regexp.MustCompile(`[■⬝]+`)
	prEvidenceRule     = regexp.MustCompile(`─{2,}`)
	prEvidenceSpace    = regexp.MustCompile(`[ \t]{2,}`)
	prInterruptHint    = regexp.MustCompile(`(?i)(?:esc|ctrl\+c) to interrupt`)
	// prIndicatorFields is the inside of a busy indicator's parenthesis up to
	// the interrupt hint: zero or more time or token fields, each followed by
	// a separator.
	prIndicatorFields = regexp.MustCompile(`^\((?:[ ]*(?:[0-9]+(?:\.[0-9]+)?[ ]?(?:ms|s|m|h)(?:[ ]?[0-9]+(?:\.[0-9]+)?[ ]?(?:ms|s|m|h))*|[↑↓][ ]?[0-9]+(?:[.,][0-9]+)*[kKmM]?(?: tokens)?)[ ]*[·•][ ]*)*$`)
)

// composerRows marks the rows that hold input rather than status, wherever
// the composer can be told apart by its place on the screen:
//
//   - the prompt row lowest on the screen and every row under it, across blank
//     rows, down to a horizontal rule or the end of the screen. Earlier prompt
//     rows are transcript, and an agent draws its busy indicator above the
//     prompt it is waiting at, not under it;
//   - the rows boxed between the last two horizontal rules;
//   - a row drawn inside OpenCode's composer border.
//
// Nothing on these rows is ever treated as a progress indicator, whatever the
// text looks like.
func composerRows(lines []string) []bool {
	composer := make([]bool, len(lines))
	rule := func(row int) bool { return prHorizontalRule.MatchString(strings.TrimSpace(lines[row])) }
	for row := len(lines) - 1; row >= 0; row-- {
		if !prPromptLine.MatchString(strings.TrimSpace(lines[row])) {
			continue
		}
		for under := row; under < len(lines) && !rule(under); under++ {
			composer[under] = true
		}
		break
	}
	bottom := -1
	for row := len(lines) - 1; row >= 0; row-- {
		if !rule(row) {
			continue
		}
		if bottom < 0 {
			bottom = row
			continue
		}
		for inside := row + 1; inside < bottom; inside++ {
			composer[inside] = true
		}
		break
	}
	for row, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "┃") {
			composer[row] = true
		}
	}
	return composer
}

// workingLineEvidence normalizes the busy indicator of a working line, which is
// recognized by its exact format and nothing looser: a parenthesis that ends in
// the interrupt hint and before it holds only elapsed time and token counters,
// separated by "·" or "•", as in "• Working (1m 05s • esc to interrupt)" and
// "✻ Thinking… (12s · ↓ 1.2k tokens · esc to interrupt)". The spinner frame the
// row starts with is dropped with it. A parenthesis holding anything else, such
// as "(wait 12s before retrying • esc to interrupt)", is text and the row is
// returned as it is. Rows of the composer never get here; see composerRows.
func workingLineEvidence(line string) string {
	line = strings.TrimRight(line, " \t\r")
	if prPromptLine.MatchString(strings.TrimSpace(line)) {
		return line
	}
	hint := prInterruptHint.FindAllStringIndex(line, -1)
	if hint == nil {
		return line
	}
	end := hint[len(hint)-1][0]
	open := strings.LastIndex(line[:end], "(")
	if open < 0 || !prIndicatorFields.MatchString(line[open:end]) {
		return line
	}
	indicator := prEvidenceDuration.ReplaceAllString(line[open:end], "<t>")
	indicator = prEvidenceTokens.ReplaceAllString(indicator, "$1<n>")
	return prEvidenceSpinner.ReplaceAllString(line[:open], "$1$2") + indicator + line[end:]
}

// openCodeFooterEvidence normalizes OpenCode's working footer, which is the
// part of the row inside the composer's columns: the progress bar and the
// retry countdown. A sidebar sharing the row is outside those columns.
func openCodeFooterEvidence(line string, left, right int) string {
	columns := []rune(line)
	left, right = min(left, len(columns)), min(right, len(columns))
	footer := prEvidenceBar.ReplaceAllString(string(columns[left:right]), "")
	footer = prEvidenceDuration.ReplaceAllString(footer, "<t>")
	footer = strings.TrimSpace(prEvidenceSpace.ReplaceAllString(footer, " "))
	return strings.TrimRight(string(columns[:left])+"\x00"+footer+"\x00"+string(columns[right:]), " \t\r")
}

// piStatusEvidence normalizes the status Pi draws in place of the editor's top
// rule while it works: the spinner, the elapsed time, and the rule that is
// redrawn shorter or longer around them.
func piStatusEvidence(line string) string {
	status := prEvidenceBraille.ReplaceAllString(line, "")
	status = prEvidenceDuration.ReplaceAllString(status, "<t>")
	status = prEvidenceRule.ReplaceAllString(status, "─")
	return strings.TrimSpace(prEvidenceSpace.ReplaceAllString(status, " "))
}

// prPaneEvidenceKey reduces the screen a diagnosis is asked about to what has
// to still be true for the answer to apply. It covers the rows the model is
// shown, each compared as it is: composer, prompt, sidebar and transcript text
// are never altered. Only an identified progress indicator is normalized, and
// only the part of the row it occupies; inspectPRPaneRows names the four kinds.
func prPaneEvidenceKey(screen string) string {
	_, _, evidence := inspectPRPaneRows(screen)
	const shown = 24 // boundedPRPaneScreen
	return strings.Join(evidence[max(0, len(evidence)-shown):], "\n")
}

type prPaneIdle struct {
	screen string
	since  time.Time
}

func (p *prPaneIdle) settled(screen string, now time.Time) bool {
	if !managedPRStartupReady(screen) {
		*p = prPaneIdle{}
		return false
	}
	if p.since.IsZero() || p.screen != screen {
		p.screen = screen
		p.since = now
	}
	return now.Sub(p.since) >= 10*time.Second
}

type prPaneWatch struct {
	executor tmux.Executor
	number   int
	out      io.Writer
	quiet    bool

	diagnoseAfter    time.Duration
	diagnose         func(context.Context, string) (prPaneDiagnosis, error)
	systemOne        prSystemOneDiagnoser
	systemOneContext context.Context // outlives an individual PR state poll

	phase        prPhase
	pane         string
	last         prPaneActivity
	lastActivity prPaneActivity
	lastOutput   string
	lastProgress time.Time
	haveCapture  bool
	sawActivity  bool
	diagnosed    bool
	// diagnosedKey is the prPaneEvidenceKey of the screen the diagnosis that
	// set diagnosed was asked about.
	diagnosedKey string
	unavailable  int

	lastMeta      paneState
	lastCaptureAt time.Time
	lastScreen    string
	wasInMode     bool

	systemOneFrame  string
	systemOneCancel context.CancelFunc
	systemOneResult <-chan prSystemOneResult
}

const prPaneResyncInterval = 60 * time.Second

// shouldCapture decides whether this poll may reuse the previous capture.
//
// Unchanged metadata does not prove an unchanged screen: tmux can edit the grid
// itself (send-keys -R, respawn-pane) without the pane writing a byte, and
// pane_output_generation only counts PTY output. So the cached screen is never
// evidence. It is reused only while it shows a state nobody acts on, and it is
// refreshed before a diagnosis reads it; the resync interval bounds how long
// such a quiet state can be out of date.
//
// Put differently: a poll may skip the capture only when it cannot print
// anything. Every line this watch prints comes from report (a changed state),
// from a diagnosis being started, or from a System One result being published,
// and each of those has a rule below that forces the capture first.
func (w *prPaneWatch) shouldCapture(state paneState, now time.Time) bool {
	if !w.haveCapture || !state.HasOutputGeneration {
		return true
	}
	// A state that asked the user to check the pane has to be re-read every
	// poll, or a cleared approval prompt would keep being reported.
	if w.lastActivity == prPaneNeedsInput || w.lastActivity == prPanePrompt && w.sawActivity {
		return true
	}
	if (w.diagnose != nil || w.systemOne != nil) && !w.diagnosed && now.Sub(w.lastProgress) >= w.diagnoseAfter {
		return true
	}
	// A System One request in flight will be published by one of the next
	// polls. Keep reading the screen until then, so a result for a screen that
	// has since changed is dropped instead of printed.
	if w.systemOneResult != nil {
		return true
	}
	// The last report did not come from the cached capture (a failed capture
	// reported the pane unavailable), so reporting the cache now would announce
	// a state nobody has just seen.
	if !w.quiet && w.last != w.lastActivity {
		return true
	}
	if state.OutputGeneration != w.lastMeta.OutputGeneration {
		return true
	}
	if state.HasDimensions && (!w.lastMeta.HasDimensions || state.Width != w.lastMeta.Width || state.Height != w.lastMeta.Height) {
		return true
	}
	if state.HasAlternateOn && (!w.lastMeta.HasAlternateOn || state.AlternateOn != w.lastMeta.AlternateOn) {
		return true
	}
	if w.wasInMode {
		return true
	}
	if w.lastCaptureAt.IsZero() || now.Sub(w.lastCaptureAt) >= prPaneResyncInterval {
		return true
	}
	return w.systemOne != nil && w.systemOneFrame == ""
}

func (w *prPaneWatch) poll(ctx context.Context, phase prPhase, paneID string, now time.Time) error {
	if w.phase != phase || w.pane != paneID {
		w.resetSystemOne()
		w.pane = paneID
		w.phase, w.last, w.lastActivity, w.lastOutput = phase, 0, 0, ""
		w.haveCapture, w.sawActivity, w.diagnosed = false, false, false
		w.unavailable = 0
		w.lastProgress = now
		w.lastMeta = paneState{}
		w.lastCaptureAt = time.Time{}
		w.lastScreen = ""
		w.wasInMode = false
	}
	state := readPaneStateContext(ctx, w.executor, paneID)
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.haveCapture && state.HasPID && w.lastMeta.HasPID && state.PID != w.lastMeta.PID {
		// respawn-pane replaced the process and cleared the grid under the
		// same pane ID; nothing observed from the old process still applies.
		w.resetSystemOne()
		w.lastActivity, w.lastOutput = 0, ""
		w.haveCapture, w.sawActivity, w.diagnosed = false, false, false
		w.lastProgress = now
		w.lastMeta = paneState{}
		w.lastCaptureAt = time.Time{}
		w.lastScreen = ""
		w.wasInMode = false
	}
	var unavailable prPaneActivity
	switch {
	case paneID == "" || !state.Known || state.Command == "" && !state.Dead:
		unavailable = prPaneUnavailable
	case state.Dead:
		unavailable = prPaneExited
	case isShellCommand(state.Command):
		unavailable = prPaneShell
	}
	if unavailable != 0 {
		w.resetSystemOne()
		w.lastCaptureAt = time.Time{}
		w.report(phase, paneID, unavailable)
		w.unavailable++
		// Recheck GitHub before treating an exit as fatal. A successful
		// command can exit as its final GitHub update becomes visible.
		if w.unavailable >= 2 {
			return fmt.Errorf("%s pane %s: %s before the PR state changed", w.label(phase), paneID, prPaneUnavailableReason(unavailable))
		}
		return nil
	}
	w.unavailable = 0
	if state.InMode {
		w.resetSystemOne()
		w.wasInMode = true
		w.report(phase, paneID, prPaneInMode)
		return nil
	}
	if w.quiet && w.diagnose == nil && w.systemOne == nil {
		return nil
	}
	screen := w.lastScreen
	activity := w.lastActivity
	if w.shouldCapture(state, now) {
		captured, err := w.executor.CaptureScreenCleanContext(ctx, paneID)
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		if err != nil {
			w.resetSystemOne()
			w.report(phase, paneID, prPaneUnavailable)
			return nil
		}
		screen = captured
		var output string
		activity, output = inspectPRPaneScreen(screen)
		changed := w.haveCapture && output != "" && output != w.lastOutput
		// A diagnosis answers for one screen. Once one has been requested, a
		// change it would have been told about (not just a repaint) makes it
		// out of date even when the tracked output is the same: a request in
		// flight is dropped, a published one no longer stands, and the wait
		// starts over so the new screen gets its own diagnosis.
		outdated := w.diagnosed && prPaneEvidenceKey(screen) != w.diagnosedKey
		if !w.haveCapture || output != w.lastOutput || activity != w.lastActivity || outdated || w.systemOne != nil && w.systemOneFrame == "" {
			w.lastProgress, w.diagnosed = now, false
			if w.systemOne != nil {
				w.resetSystemOne()
				w.systemOneFrame = boundedPRPaneScreen(screen)
			}
		}
		w.haveCapture, w.lastActivity, w.lastOutput = true, activity, output
		w.lastMeta, w.lastCaptureAt, w.lastScreen, w.wasInMode = state, now, screen, false
		if changed && !w.quiet {
			fmt.Fprintf(w.out, "%s pane %s: visible output changed.\n", w.label(phase), paneID)
		}
		w.sawActivity = w.sawActivity || changed || activity == prPaneWorking || activity == prPaneNeedsInput
	}
	if activity == prPanePrompt && w.sawActivity {
		activity = prPaneReturnedToPrompt
	}
	w.report(phase, paneID, activity)
	if w.systemOne != nil && activity != prPaneNeedsInput {
		w.pollSystemOne(ctx, state, screen, now)
	}
	if w.diagnose != nil && !w.diagnosed && strings.TrimSpace(screen) != "" &&
		now.Sub(w.lastProgress) >= w.diagnoseAfter && ctx.Err() == nil {
		w.diagnosed, w.diagnosedKey = true, prPaneEvidenceKey(screen)
		diagnosis, err := w.diagnose(ctx, screen)
		if err != nil {
			fmt.Fprintf(w.out, "PR #%d %s pane %s: Ollama diagnostic unavailable: %v\n", w.number, phase, paneID, err)
		} else {
			fmt.Fprintf(w.out, "PR #%d %s pane %s: Ollama diagnostic (%s): %s\n", w.number, phase, paneID, diagnosis.State, diagnosis.Summary)
		}
	}
	return nil
}

type prSystemOneResult struct {
	diagnosis prPaneDiagnosis
	err       error
}

func (w *prPaneWatch) resetSystemOne() {
	if w.systemOneCancel != nil {
		w.systemOneCancel()
	}
	w.systemOneCancel, w.systemOneResult, w.systemOneFrame = nil, nil, ""
}

func (w *prPaneWatch) pollSystemOne(ctx context.Context, state paneState, screen string, now time.Time) {
	select {
	case result := <-w.systemOneResult:
		w.systemOneCancel()
		w.systemOneCancel, w.systemOneResult = nil, nil
		if result.err != nil {
			fmt.Fprintf(w.out, "%s pane %s: Ollama System One diagnostic unavailable: %v\n", w.label(w.phase), w.pane, result.err)
		} else {
			fmt.Fprintf(w.out, "%s pane %s: Ollama System One diagnostic (%s): %s\n", w.label(w.phase), w.pane, result.diagnosis.State, result.diagnosis.Summary)
		}
	default:
	}
	if w.diagnosed || strings.TrimSpace(screen) == "" || now.Sub(w.lastProgress) < w.diagnoseAfter || ctx.Err() != nil {
		return
	}
	w.diagnosed, w.diagnosedKey = true, prPaneEvidenceKey(screen)
	var ptyIdleSeconds *int64
	if state.HasLastOutputTime {
		idle := int64(now.Sub(state.LastOutputTime) / time.Second)
		if idle < 0 {
			idle = 0
		}
		ptyIdleSeconds = &idle
	}
	input := prPaneEvidence{
		Agent:          state.Command,
		PTYIdleSeconds: ptyIdleSeconds,
		Observations: []prPaneObservation{
			{SecondsAgo: int64(now.Sub(w.lastProgress) / time.Second), Pane: w.systemOneFrame},
			{Pane: boundedPRPaneScreen(screen)},
		},
	}
	if w.systemOneContext != nil {
		ctx = w.systemOneContext
	}
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	result := make(chan prSystemOneResult, 1)
	w.systemOneCancel, w.systemOneResult = cancel, result
	classify := w.systemOne
	go func() {
		defer cancel()
		diagnosis, err := classify(requestCtx, input)
		result <- prSystemOneResult{diagnosis: diagnosis, err: err}
	}()
}

func prPaneUnavailableReason(activity prPaneActivity) string {
	switch activity {
	case prPaneExited:
		return "agent exited"
	case prPaneShell:
		return "agent returned to a shell"
	default:
		return "agent pane became unavailable"
	}
}

func (w *prPaneWatch) report(phase prPhase, paneID string, activity prPaneActivity) {
	if w.quiet || w.last == activity {
		return
	}
	w.last = activity
	var message string
	var alert bool
	switch activity {
	case prPaneWorking:
		message = "agent shows a running indicator"
	case prPaneNeedsInput:
		message, alert = "agent appears to be waiting for approval or input; check the pane", true
	case prPanePrompt:
		message = "input prompt visible; waiting for signs of activity"
	case prPaneReturnedToPrompt:
		message, alert = "agent returned to an input prompt while the PR is still in this phase; check the pane", true
	case prPaneExited:
		message, alert = "pane process exited; check the pane", true
	case prPaneShell:
		message, alert = "foreground process is a shell; check the pane", true
	case prPaneInMode:
		message = "pane monitoring paused while tmux is in copy-mode"
	case prPaneUnavailable:
		message, alert = "pane could not be resolved or read; check the tmux target", true
	default:
		message = "no recognized agent status on screen"
	}
	if alert {
		fmt.Fprint(w.out, "\a")
	}
	if paneID == "" {
		paneID = "(unresolved)"
	}
	fmt.Fprintf(w.out, "%s pane %s: %s.\n", w.label(phase), paneID, message)
}

func (w *prPaneWatch) label(phase prPhase) string {
	if phase == issueImplementation {
		return fmt.Sprintf("Issue #%d", w.number)
	}
	return fmt.Sprintf("PR #%d %s", w.number, phase)
}

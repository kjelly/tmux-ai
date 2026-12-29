package cmd

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/llmore/tmux-ai/internal/tmux"
)

type prPaneActivity int

const (
	prPaneUnknown prPaneActivity = iota + 1
	prPaneWorking
	prPaneNeedsInput
	prPanePrompt
	prPaneReturnedToPrompt
	prRunBusy
	prRunFinished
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
	agyRunningTimer      = regexp.MustCompile(`^● +\[[0-9]{2}:[0-9]{2}:[0-9]{2}\] (.+ timer running)$`)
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
	for row := len(lines) - 2; row >= 4; row-- {
		border := openCodeBorder.FindStringSubmatch(lines[row])
		if border == nil {
			continue
		}
		left := len(border[1])
		right := left + 1 + len([]rune(border[2]))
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
			return row + 1, row + 2, prPaneWorking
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
			return row - 4, row + 2, prPanePrompt
		}
		return 0, 0, prPaneNeedsInput
	}
	return 0, 0, prPaneUnknown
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
func inspectAgyPanel(lines []string) (start int, working bool) {
	footer := len(lines) - 1
	if footer < 1 || !prHorizontalRule.MatchString(strings.TrimSpace(lines[footer-1])) {
		return 0, false
	}
	label := strings.TrimSpace(lines[footer])
	working = agyWorkingFooter.MatchString(label)
	if !working && (!strings.HasPrefix(label, "? for shortcuts") ||
		!(strings.HasSuffix(label, " subagent(s)") || strings.HasSuffix(label, " task(s) · /tasks"))) {
		return 0, false
	}
	start = footer - 1
	for start > 0 {
		line := strings.TrimSpace(lines[start-1])
		if prHorizontalRule.MatchString(line) {
			break
		}
		start--
		if strings.HasPrefix(line, "● Agent(") || agyRunningTimer.MatchString(line) {
			working = true
		}
	}
	return start, working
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
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	firstControlRow := max(0, len(lines)-16)
	firstPromptRow := max(0, len(lines)-6)
	composerStart, composerEnd, openCode := inspectOpenCodeComposer(lines)
	piStart, piEnd, pi := inspectPiEditor(lines)
	agyPanelStart, agyWorking := inspectAgyPanel(lines)
	working := openCode == prPaneWorking || pi == prPaneWorking || agyWorking || claudeHasBackgroundTasks(lines)
	needsInput := openCode == prPaneNeedsInput || pi == prPaneNeedsInput
	prompt := openCode == prPanePrompt || pi == prPanePrompt
	output := make([]string, 0, len(lines))
	for row, line := range lines {
		switch trimmed := strings.TrimSpace(line); {
		case trimmed == "":
		case openCodePalette.MatchString(trimmed):
			needsInput = true
		case row >= composerStart && row < composerEnd:
		case row >= piStart && row < piEnd:
		case row >= firstControlRow && prInputLine.MatchString(trimmed):
			needsInput = true
		case row >= firstPromptRow && prNumberedSelection.MatchString(trimmed):
			needsInput = true
		case row == len(lines)-1 && agyWorking:
		case agyWorking && row >= agyPanelStart && agyRunningTimer.MatchString(trimmed):
			// Ignore the clock only for progress. Model evidence and result
			// verification still use the original capture.
			output = append(output, agyRunningTimer.ReplaceAllString(trimmed, "● $1"))
		case agyWorking && (agySpinner.MatchString(trimmed) || strings.HasPrefix(trimmed, "● Agent(")):
			output = append(output, agyProgressAge.ReplaceAllString(agySpinner.ReplaceAllString(trimmed, ""), ""))
		case row >= firstControlRow && prWorkingLine.MatchString(trimmed):
			working = true
		case pi == prPaneUnknown && row >= firstPromptRow && prPromptLine.MatchString(trimmed):
			prompt = true
		default:
			output = append(output, line)
		}
	}
	activity := prPaneUnknown
	switch {
	case needsInput:
		activity = prPaneNeedsInput
	case working:
		activity = prPaneWorking
	case prompt:
		activity = prPanePrompt
	}
	return activity, strings.TrimSpace(strings.Join(output, "\n"))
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
	// alertInput reports a pane that needs a person (a recognized prompt, or
	// one System One found and the current screen still shows) even when
	// quiet, and once per distinct prompt.
	alertInput bool

	diagnoseAfter    time.Duration
	diagnose         func(context.Context, string) (prPaneDiagnosis, error)
	systemOne        prSystemOneDiagnoser
	systemOneContext context.Context // outlives an individual PR state poll

	phase        prPhase
	pane         string
	panePID      int
	last         prPaneActivity
	lastActivity prPaneActivity
	lastOutput   string
	lastProgress time.Time
	haveCapture  bool
	sawActivity  bool
	diagnosed    bool
	unavailable  int

	proc            fs.FS
	tests           map[paneProcess]paneTestSample
	locks           map[lockWait]lockObservation
	lastEvidence    string
	waitingReported bool
	systemOneFrame  string
	systemOneCancel context.CancelFunc
	systemOneResult <-chan prSystemOneResult
	// systemOneAsked is the screen the running request judges, and
	// systemOneAskedAt when it was captured.
	systemOneAsked   string
	systemOneAskedAt time.Time

	// inputKey identifies the prompt already reported to the user. modelInput
	// is the screen on which System One's needs_input result was verified; it
	// holds only while the screen stays exactly the same.
	inputKey   string
	modelInput string
}

func (w *prPaneWatch) poll(ctx context.Context, phase prPhase, paneID string, now time.Time) error {
	if w.phase != phase || w.pane != paneID {
		w.panePID = 0
		w.resetSystemOne()
		w.pane = paneID
		w.phase, w.last, w.lastActivity, w.lastOutput = phase, 0, 0, ""
		w.haveCapture, w.sawActivity, w.diagnosed = false, false, false
		w.unavailable = 0
		w.lastProgress = now
		w.inputKey = ""
	}
	state := readPaneStateContext(ctx, w.executor, paneID)
	if err := ctx.Err(); err != nil {
		return err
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
	if unavailable == 0 && state.runSocket != "" {
		w.resetSystemOne()
		busy, err := state.runRequest(ctx, loopRunRequest{})
		if err != nil {
			return fmt.Errorf("pane %s: %w", paneID, err)
		}
		if busy {
			w.unavailable = 0
			w.report(phase, paneID, prRunBusy)
			return nil
		}
		// Query GitHub and reports once more after a successful exit.
		w.unavailable++
		w.report(phase, paneID, prRunFinished)
		if w.unavailable >= 2 {
			return fmt.Errorf("%s pane %s exited successfully without a verified handoff", w.label(phase), paneID)
		}
		return nil
	}
	if unavailable != 0 {
		w.resetSystemOne()
		w.report(phase, paneID, unavailable)
		w.unavailable++
		// Recheck GitHub before treating an exit as fatal. A successful
		// command can exit as its final GitHub update becomes visible.
		if w.unavailable >= 2 {
			if phase == prDraft && unavailable == prPaneUnavailable {
				return fmt.Errorf("%s pane %s: %w; check the original agent before retrying", w.label(phase), paneID, errDraftPaneUnverified)
			}
			return fmt.Errorf("%s pane %s: %s before the PR state changed", w.label(phase), paneID, prPaneUnavailableReason(unavailable))
		}
		return nil
	}
	w.unavailable = 0
	// A respawn can preserve both the pane ID and the visible text.
	if w.panePID != state.PID {
		w.resetSystemOne()
		w.inputKey = ""
		w.panePID = state.PID
	}
	if state.InMode {
		w.resetSystemOne()
		w.report(phase, paneID, prPaneInMode)
		return nil
	}
	local := runtime.GOOS == "linux" && w.diagnoseAfter > 0
	if !local && w.quiet && !w.alertInput && w.diagnose == nil && w.systemOne == nil && !stopRequested(ctx) {
		return nil
	}
	screen, err := w.executor.CaptureScreenCleanContext(ctx, paneID)
	if cancelErr := ctx.Err(); cancelErr != nil {
		return cancelErr
	}
	if err != nil {
		w.resetSystemOne()
		w.report(phase, paneID, prPaneUnavailable)
		return nil
	}
	activity, output := inspectPRPaneScreen(screen)
	if stopRequested(ctx) && activity == prPaneNeedsInput && phase != issueImplementation {
		return stopForInspection(ctx, fmt.Sprintf("%s: respond in pane %s and verify agent completion.", w.label(phase), paneID))
	}
	changed := w.haveCapture && output != "" && output != w.lastOutput
	if !w.haveCapture || output != w.lastOutput || activity != w.lastActivity || w.systemOne != nil && w.systemOneFrame == "" {
		w.lastProgress, w.diagnosed = now, false
		if activity != w.lastActivity {
			w.tests, w.lastEvidence = nil, ""
			w.waitingReported = false
		}
		if w.systemOne != nil {
			w.cancelSystemOneRequest()
			w.systemOneFrame = boundedPRPaneScreen(screen)
		}
	}
	w.haveCapture, w.lastActivity, w.lastOutput = true, activity, output
	if changed && !w.quiet {
		fmt.Fprintf(w.out, "%s pane %s: visible output changed.\n", w.label(phase), paneID)
	}
	w.sawActivity = w.sawActivity || changed || activity == prPaneWorking || activity == prPaneNeedsInput
	if activity == prPanePrompt && w.sawActivity {
		activity = prPaneReturnedToPrompt
	}
	w.report(phase, paneID, activity)
	if activity == prPaneNeedsInput {
		w.locks = nil
	} else if local || w.systemOne != nil {
		w.observeProcesses(ctx, state, screen, now)
	}
	if w.systemOne != nil && activity != prPaneNeedsInput {
		w.pollSystemOne(ctx, state, screen, now, activity)
	}
	if w.alertInput {
		w.updateHumanInput(phase, paneID, screen, activity)
	}
	if w.diagnose != nil && !w.diagnosed && strings.TrimSpace(screen) != "" &&
		now.Sub(w.lastProgress) >= w.diagnoseAfter && ctx.Err() == nil {
		w.diagnosed = true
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
	w.locks = nil
	w.tests, w.lastEvidence = nil, ""
	w.cancelSystemOneRequest()
	w.waitingReported = false
	w.modelInput = ""
}

func (w *prPaneWatch) cancelSystemOneRequest() {
	if w.systemOneCancel != nil {
		w.systemOneCancel()
	}
	w.systemOneCancel, w.systemOneResult, w.systemOneFrame, w.systemOneAsked = nil, nil, "", ""
}

func (w *prPaneWatch) pollSystemOne(ctx context.Context, state paneState, screen string, now time.Time, activity prPaneActivity) {
	select {
	case result := <-w.systemOneResult:
		w.systemOneCancel()
		w.systemOneCancel, w.systemOneResult = nil, nil
		w.reportSystemOne(result, screen, now, activity)
	default:
	}
	if w.diagnosed || strings.TrimSpace(screen) == "" || now.Sub(w.lastProgress) < w.diagnoseAfter || ctx.Err() != nil {
		return
	}
	w.diagnosed = true
	// The screen is captured on every poll: tmux can rewrite the grid itself
	// (send-keys -R, respawn-pane) without changing any pane metadata, so the
	// metadata only adds evidence and never stands in for a capture.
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
	w.systemOneAsked, w.systemOneAskedAt = boundedPRPaneScreen(screen), now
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

func (w *prPaneWatch) reportSystemOne(result prSystemOneResult, screen string, now time.Time, activity prPaneActivity) {
	if result.err != nil {
		w.waitingReported = false
		fmt.Fprintf(w.out, "%s pane %s: Ollama System One diagnostic unavailable: %v\n", w.label(w.phase), w.pane, result.err)
		return
	}
	d := result.diagnosis
	note := w.staleNote(screen, now)
	// Only the exact screen the model judged can raise an input request.
	if note == "" && w.alertInput && d.State == "needs_input" && activity != prPaneWorking {
		w.modelInput = w.systemOneAsked
	}
	// New output or activity cancels the request, so a changed screen here
	// differs only in rows that are not progress, such as a running timer.
	// It must not repeat the notice.
	if d.State == "waiting" && w.waitingReported {
		return
	}
	w.waitingReported = d.State == "waiting"
	if d.State == "waiting" {
		d.Summary += " (model inference, reason unknown)"
		if w.lastEvidence == "" {
			d.Summary += " — no verified background activity"
		}
	}
	fmt.Fprintf(w.out, "%s pane %s: Ollama System One diagnostic (%s): %s%s\n", w.label(w.phase), w.pane, d.State, d.Summary, note)
}

// updateHumanInput reports once when the pane starts needing a person, again
// when a different request replaces it, and when the request is gone. A System
// One needs_input counts only for the unchanged screen it judged and only when
// that screen visibly asks for a response.
func (w *prPaneWatch) updateHumanInput(phase prPhase, paneID, screen string, activity prPaneActivity) {
	if current := boundedPRPaneScreen(screen); w.modelInput != "" && (w.modelInput != current || activity == prPaneWorking) {
		w.modelInput = ""
	}
	var key, request string
	if explicit := activity == prPaneNeedsInput; explicit || w.modelInput != "" {
		key, request = activeInputRequest(screen, explicit, w.modelInput != "")
	}
	if key == "" {
		if w.inputKey != "" {
			w.inputKey = ""
			fmt.Fprintf(w.out, "%s pane %s: the prompt is gone; waiting for the Draft PR.\n", w.label(phase), paneID)
		}
		return
	}
	if key == w.inputKey {
		return
	}
	w.inputKey = key
	excerpt := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, request)
	if runes := []rune(excerpt); len(runes) > 120 {
		excerpt = string(runes[:120]) + "…"
	}
	fmt.Fprintf(w.out, "\a%s pane %s needs human input (%q); respond in the pane, the runner keeps waiting for the Draft PR.\n", w.label(phase), paneID, excerpt)
}

// staleNote marks a diagnosis whose screen changed while it ran (#79). The
// result is still printed: screen text alone cannot tell typed input from a
// timer or spinner redraw (PR #78 tried seven rules, each with a
// counterexample), and dropping it would leave a pane whose spinner redraws
// without any diagnosis. The diagnosis is advice; nothing acts on it.
func (w *prPaneWatch) staleNote(screen string, now time.Time) string {
	if boundedPRPaneScreen(screen) == w.systemOneAsked {
		return ""
	}
	return fmt.Sprintf(" [the screen changed during the diagnosis; it describes the screen from %ds ago]", int64(now.Sub(w.systemOneAskedAt)/time.Second))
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
	case prRunBusy:
		message = "non-interactive agent running"
	case prRunFinished:
		message = "agent exited successfully; checking the handoff again"
	case prPaneWorking:
		message = "agent shows a running indicator"
	case prPaneNeedsInput:
		if w.alertInput {
			return // updateHumanInput reports it, once per prompt
		}
		message, alert = "agent appears to be waiting for approval or input; check the pane", true
	case prPanePrompt:
		message = "input prompt visible; waiting for signs of activity"
	case prPaneReturnedToPrompt:
		// During issue implementation the request transition owns the bell.
		if w.alertInput {
			return
		}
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

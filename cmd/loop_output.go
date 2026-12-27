package cmd

import (
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/term"
)

// loopOutput makes runner messages easier to scan in a terminal. Only markers
// carry color, and milestones are bold, so text stays readable on light, dark
// and e-ink backgrounds. The words of a message never change.
type loopOutput struct {
	mu      sync.Mutex
	out     io.Writer
	started bool
	midLine bool
	// title mirrors the current state in the terminal title.
	title              bool
	progress, lastName string
}

// newLoopOutput returns out unchanged unless it is a terminal that accepts
// styling. Logs, pipes and background jobs keep plain text.
func newLoopOutput(out io.Writer) io.Writer {
	if !styledTerminal(out) {
		return out
	}
	return &loopOutput{out: out, title: true}
}

func styledTerminal(out io.Writer) bool {
	f, ok := out.(*os.File)
	return ok && stylingAllowed(os.Getenv) && term.IsTerminal(int(f.Fd()))
}

func stylingAllowed(getenv func(string) string) bool {
	return getenv("NO_COLOR") == "" && controlAllowed(getenv("TERM"))
}

func controlAllowed(name string) bool {
	return name != "" && name != "dumb"
}

type loopLineStyle struct {
	marker, color string
	bold          bool
}

var (
	loopHeading = loopLineStyle{"━━", "36", true}
	loopAction  = loopLineStyle{"▶", "36", false}
	loopSuccess = loopLineStyle{"✓", "32", true}
	loopWarning = loopLineStyle{"!", "33", true}
	loopFailure = loopLineStyle{"✗", "31", true}
	loopWaiting = loopLineStyle{"…", "34", false}
	loopInfo    = loopLineStyle{"·", "34", false}
)

// The first matching rule wins. Rules see the message without quoted text,
// which can hold branch names, labels or screen contents.
var loopLineRules = []struct {
	pattern *regexp.Regexp
	style   loopLineStyle
}{
	{regexp.MustCompile(`^\[\d+/\d+\] (Issue|PR) #\d+$`), loopHeading},
	{regexp.MustCompile(`^Warning: |needs human input|diagnostic unavailable|left to a person|recommend closing|carries label`), loopWarning},
	// The rest of these lines is text written by a model.
	{regexp.MustCompile(`System One|diagnostic \(|scope review at HEAD|non-blocking finding`), loopInfo},
	{regexp.MustCompile(`^Could not |^Session archive failed|criteria not met|review round \d+ aborted|^Unresolved dependency cycle`), loopFailure},
	{regexp.MustCompile(`retrying (in|while)|failed \(\d|could not |unavailable|deferred|deferring|^Session archive skipped|^Retained |marked with|agent exited`), loopWarning},
	{regexp.MustCompile(`; marked Ready\.$|: merged; stopped\.$|^Archived |^Verified Draft PR |^Issue #\d+ -> |verified and closed\.$|ready for manual merge\.$`), loopSuccess},
	{regexp.MustCompile(`^(Issue #\d+, Draft PR #\d+\. )?Waiting |^Admission: waiting|[;:] waiting for |: waiting for `), loopWaiting},
	{regexp.MustCompile(` started in pane |: (draft|ready) -> |^Tracking issue .* -> sub-issue `), loopAction},
}

var (
	loopQuoted    = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	loopHighlight = regexp.MustCompile(`https?://[^\s"]*[^\s".,;:)]|\bpane %\d+|[\w./-]*#\d+\b`)
)

func loopStyleFor(line string) loopLineStyle {
	line = loopQuoted.ReplaceAllString(line, `""`)
	for _, rule := range loopLineRules {
		if rule.pattern.MatchString(line) {
			return rule.style
		}
	}
	return loopInfo
}

func (o *loopOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var b strings.Builder
	rest, first := string(p), true
	for rest != "" {
		line, tail, complete := strings.Cut(rest, "\n")
		rest = tail
		switch {
		case !complete || o.midLine || line == "" || strings.Contains(line, "\x1b"):
			b.WriteString(line)
		case !first || strings.HasPrefix(line, " "):
			// Details and later lines of a message align under its text.
			b.WriteString("  " + highlightLoopLine(line, false))
		default:
			o.writeMessage(&b, line)
		}
		if complete {
			b.WriteByte('\n')
		}
		// A bell on its own does not start a visible line.
		o.midLine = !complete && strings.Trim(line, "\a") != ""
		o.started = o.started || complete
		first = false
	}
	if _, err := io.WriteString(o.out, b.String()); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (o *loopOutput) writeMessage(b *strings.Builder, line string) {
	text := strings.TrimLeft(line, "\a")
	b.WriteString(line[:len(line)-len(text)])
	style := loopStyleFor(text)
	if style == loopHeading && o.started {
		b.WriteByte('\n')
	}
	o.writeTitle(b, style, text)
	b.WriteString("\x1b[" + style.color + "m" + style.marker + "\x1b[0m ")
	if style.bold {
		b.WriteString("\x1b[1m" + highlightLoopLine(text, true) + "\x1b[0m")
	} else {
		b.WriteString(highlightLoopLine(text, false))
	}
}

// highlightLoopLine underlines URLs, and makes panes and issue or PR
// references bold unless the whole line already is.
func highlightLoopLine(line string, bold bool) string {
	return loopHighlight.ReplaceAllStringFunc(line, func(match string) string {
		if strings.HasPrefix(match, "http") {
			return "\x1b[4m" + match + "\x1b[24m"
		}
		if bold {
			return match
		}
		return "\x1b[1m" + match + "\x1b[22m"
	})
}

const loopTitleLimit = 100

var loopTitleProgress = regexp.MustCompile(`^\[\d+/(\d+)\]`)

// writeTitle sets the terminal title (the pane title inside tmux) to the
// latest state of the loop. General information keeps the previous title:
// it rarely changes what the user is waiting for, and some of it is text
// written by a model.
func (o *loopOutput) writeTitle(b *strings.Builder, style loopLineStyle, text string) {
	if !o.title || style == loopInfo {
		return
	}
	var name string
	if style == loopHeading {
		o.progress = ""
		if m := loopTitleProgress.FindStringSubmatch(text); m != nil && m[1] != "1" {
			o.progress = m[0] + " "
		}
		name = text
	} else {
		name = style.marker + " " + o.progress + text
	}
	if name = loopTitleText(name); name != o.lastName {
		o.lastName = name
		b.WriteString("\x1b]2;" + name + "\a")
	}
}

// loopTitleText drops control characters, which could end the title sequence
// early, and shortens long messages.
func loopTitleText(text string) string {
	runes := []rune(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, text))
	if len(runes) > loopTitleLimit {
		return string(runes[:loopTitleLimit-1]) + "…"
	}
	return string(runes)
}

// finishLoopTitle shows a failed run in the title. The error itself is
// printed by the root command, outside this writer, so without this the
// title would keep the last state before the failure. A successful run
// already ends on its own result.
func finishLoopTitle(out io.Writer, err error) {
	o, ok := out.(*loopOutput)
	if !ok || err == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var b strings.Builder
	line, _, _ := strings.Cut(err.Error(), "\n")
	o.writeTitle(&b, loopFailure, line)
	io.WriteString(o.out, b.String())
}

// Foreground events (including stop notices) and the transient timer share
// one lock. Write cursor movements directly to the terminal so they never
// change the line formatter's partial-line or title state.
type foregroundOutput struct {
	mu               sync.Mutex
	out              io.Writer
	terminal         io.Writer
	width            func() int
	status           string
	visible, partial bool
}

func newForegroundOutput(out io.Writer) *foregroundOutput {
	w := &foregroundOutput{out: out}
	if styled, ok := out.(*loopOutput); ok {
		out = styled.out
	}
	if f, ok := out.(*os.File); ok && controlAllowed(os.Getenv("TERM")) && term.IsTerminal(int(f.Fd())) {
		w.terminal = f
		w.width = func() int {
			width, _, _ := term.GetSize(int(f.Fd()))
			return width
		}
	}
	return w
}

func (w *foregroundOutput) clearTiming() {
	if w.visible {
		io.WriteString(w.terminal, "\r\x1b[2K")
		w.visible = false
	}
}

func (w *foregroundOutput) drawTiming() {
	if w.status == "" || w.partial {
		return
	}
	// The timer is ASCII. Leave the last column unused to avoid wrapping.
	if n := w.width() - 1; n > 0 {
		io.WriteString(w.terminal, w.status[:min(n, len(w.status))])
		w.visible = true
	}
}

func (w *foregroundOutput) showTiming(status string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clearTiming()
	w.status = status
	w.drawTiming()
}

func (w *foregroundOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clearTiming()
	n, err := w.out.Write(p)
	if n > 0 && !(n == 1 && p[0] == '\a') {
		w.partial = p[n-1] != '\n'
	}
	w.drawTiming()
	return n, err
}

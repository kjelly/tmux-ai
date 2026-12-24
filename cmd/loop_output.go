package cmd

import (
	"io"
	"os"
	"regexp"
	"strings"
	"sync"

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
}

// newLoopOutput returns out unchanged unless it is a terminal that accepts
// styling. Logs, pipes and background jobs keep plain text.
func newLoopOutput(out io.Writer) io.Writer {
	if !styledTerminal(out) {
		return out
	}
	return &loopOutput{out: out}
}

func styledTerminal(out io.Writer) bool {
	f, ok := out.(*os.File)
	return ok && stylingAllowed(os.Getenv) && term.IsTerminal(int(f.Fd()))
}

func stylingAllowed(getenv func(string) string) bool {
	name := getenv("TERM")
	return getenv("NO_COLOR") == "" && name != "" && name != "dumb"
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
	{regexp.MustCompile(`^Waiting |^Admission: waiting|[;:] waiting for |: waiting for `), loopWaiting},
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

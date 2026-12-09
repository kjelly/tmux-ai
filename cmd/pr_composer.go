package cmd

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/llmore/tmux-ai/internal/ansi"
)

// prStyledRune is one visible character from a capture taken with
// capture-pane -e, with the attributes that separate a placeholder from text.
type prStyledRune struct {
	r       rune
	faint   bool
	reverse bool
}

type prCellStyle struct {
	faint, reverse bool
}

// parsePRStyledScreen splits a styled capture into rows of visible runes.
// tmux carries attributes from one row to the next, so the style state spans
// the whole capture.
func parsePRStyledScreen(styled string) [][]prStyledRune {
	rows := [][]prStyledRune{nil}
	var style prCellStyle
	for i := 0; i < len(styled); {
		c := styled[i]
		switch {
		case c == 0x1b && i+1 < len(styled) && styled[i+1] == '[':
			end := i + 2
			for end < len(styled) && (styled[end] < 0x40 || styled[end] > 0x7e) {
				end++
			}
			if end < len(styled) && styled[end] == 'm' {
				applyPRSGR(&style, styled[i+2:end])
			}
			i = min(end+1, len(styled))
		case c == 0x1b && i+1 < len(styled) && styled[i+1] == ']':
			end := i + 2
			for end < len(styled) && styled[end] != 0x07 && !(styled[end] == 0x1b && end+1 < len(styled) && styled[end+1] == '\\') {
				end++
			}
			if end < len(styled) && styled[end] == 0x1b {
				end++
			}
			i = min(end+1, len(styled))
		case c == 0x1b:
			i = min(i+2, len(styled))
		case c == '\n':
			rows = append(rows, nil)
			i++
		case c < 0x20 && c != '\t' || c == 0x7f:
			i++
		default:
			r, size := utf8.DecodeRuneInString(styled[i:])
			rows[len(rows)-1] = append(rows[len(rows)-1], prStyledRune{r: r, faint: style.faint, reverse: style.reverse})
			i += size
		}
	}
	return rows
}

func applyPRSGR(style *prCellStyle, params string) {
	if params == "" {
		*style = prCellStyle{}
		return
	}
	if strings.ContainsAny(params[:1], "<=>?") {
		return
	}
	fields := strings.Split(params, ";")
	for i := 0; i < len(fields); i++ {
		code, _, subparams := strings.Cut(fields[i], ":")
		switch code {
		case "", "0":
			*style = prCellStyle{}
		case "2":
			style.faint = true
		case "22":
			style.faint = false
		case "7":
			style.reverse = true
		case "27":
			style.reverse = false
		case "38", "48", "58":
			// Skip the color's own arguments so they are not read as codes.
			if subparams || i+1 >= len(fields) {
				continue
			}
			switch fields[i+1] {
			case "5":
				i += 2
			case "2":
				i += 4
			}
		}
	}
}

// prStyledComposerEmpty reports whether the composer on a styled capture of an
// idle agent holds no user text. Claude and Codex draw their placeholder and
// prompt suggestions with the faint attribute, and typed text without it. A
// capture without styles cannot tell the two apart, so any text that is not
// faint counts as unsent input. The block cursor may cover the first
// placeholder character in reverse video.
func prStyledComposerEmpty(styled string) bool {
	rows := parsePRStyledScreen(styled)
	plain := make([]string, len(rows))
	for i, row := range rows {
		var b strings.Builder
		for _, cell := range row {
			b.WriteRune(cell.r)
		}
		plain[i] = b.String()
	}
	lines := strings.Split(strings.TrimRight(strings.Join(plain, "\n"), " \t\r\n"), "\n")
	// The OpenCode watcher accepts a placeholder prefix. A pasted draft
	// can have that same prefix, so it cannot authorize automatic input.
	if _, _, activity := inspectOpenCodeComposer(lines); activity != prPaneUnknown {
		return false
	}
	_, _, pi := inspectPiEditor(lines)
	if pi == prPanePrompt {
		return true
	}
	if pi != prPaneUnknown {
		return false
	}
	found := false
	for row := max(0, len(lines)-6); row < len(lines); row++ {
		if !prPromptLine.MatchString(strings.TrimSpace(lines[row])) {
			continue
		}
		found = true
		// A hard line break can leave the marker row empty while later
		// composer rows hold text. Only a framed, one-row composer is
		// eligible for automatic submission.
		if row == 0 || row+1 == len(lines) ||
			!prHorizontalRule.MatchString(strings.TrimSpace(lines[row-1])) ||
			!prHorizontalRule.MatchString(strings.TrimSpace(lines[row+1])) ||
			!prStyledPromptRowEmpty(rows[row]) {
			return false
		}
	}
	return found
}

func prStyledPromptRowEmpty(row []prStyledRune) bool {
	start := 0
	for start < len(row) && isPRBlank(row[start].r) {
		start++
	}
	cursor, faint := false, false
	for i := start + 1; i < len(row); i++ {
		cell := row[i]
		switch {
		case isPRBlank(cell.r):
		case cell.faint:
			faint = true
		case cell.reverse && !cursor && !faint:
			cursor = true
		default:
			return false
		}
	}
	// A lone character under the cursor is typed text, not a placeholder.
	return !cursor || faint
}

// Accept only the reminder in the current framed composer. Some agents
// render long pasted lines as multiple rows even when tmux joins soft wraps.
func prReminderEchoMatches(screen, reminder string) bool {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	for bottom := len(lines) - 2; bottom >= max(2, len(lines)-6); bottom-- {
		if !prHorizontalRule.MatchString(strings.TrimSpace(lines[bottom])) {
			continue
		}
		top := bottom - 2
		for top >= 0 && !prHorizontalRule.MatchString(strings.TrimSpace(lines[top])) {
			top--
		}
		if top < 0 {
			return false
		}
		for i, line := range lines[top+1 : bottom] {
			input := strings.TrimSpace(line)
			if i == 0 {
				if marker, n := utf8.DecodeRuneInString(input); strings.ContainsRune("›❯>", marker) {
					input = strings.TrimSpace(input[n:])
				}
			}
			rest, ok := strings.CutPrefix(reminder, input)
			if input == "" || !ok {
				return false
			}
			reminder = strings.TrimPrefix(rest, " ")
		}
		return reminder == ""
	}
	return false
}

func isPRBlank(r rune) bool {
	return unicode.IsSpace(r) || unicode.Is(unicode.Zs, r)
}

// plainPRCapture removes styles and trailing padding from a styled capture so
// it can be compared with CaptureScreenClean output.
func plainPRCapture(capture string) string {
	lines := strings.Split(strings.TrimRight(ansi.Strip(capture), "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.Join(lines, "\n")
}

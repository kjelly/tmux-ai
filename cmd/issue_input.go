package cmd

import (
	"regexp"
	"strings"
)

var (
	// A model verdict needs a visible control or an instruction to answer.
	// Match shortcuts as controls, not mentions inside quoted help text.
	prVisibleRequest = regexp.MustCompile(`(?i)(?:\((?:y/n|yes/no)\)|\[(?:y/n|yes/no)\]|` +
		`(?:^|[,.!?] |then )(?:please )?(?:press|hit) (?:enter|return|any key)\b|` +
		`^esc(?:ape)? to (?:cancel|exit|go back|dismiss)\b|^enter to (?:select|confirm|continue|submit)\b|` +
		`^(?:select|choose|pick) |^(?:please )?(?:log ?in|sign ?in|authenticate|authorize)\b|` +
		`\b(?:log ?in|sign ?in) (?:method|required|to continue)\b|` +
		`\b(?:enter|type|reply with) [0-9]+ for .+ or [0-9]+ for \S)`)
	prOptionRow    = regexp.MustCompile(`^[0-9]+[.)](?:` + prHorizontalSpace + `|$)`)
	prCompletedRow = regexp.MustCompile(`(?i)^(?:done|tests passed|completed|finished|success|ready for (?:the )?next task)[.!]?$`)
	prAnswerRow    = regexp.MustCompile(`(?i)^(?:y|n|yes|no|[0-9]+|approved|denied|cancelled|canceled|signed in(?: successfully)?|login successful|authentication successful)[.!]?$`)
)

// Keep the control and its surrounding action separate from the UI chrome.
// The composer can coexist with a request, even on an idle-looking screen.
type inputPanel struct {
	lines       []string
	question    int
	firstOption int
	lastOption  int
	composer    int
}

func parseInputPanel(screen string, model bool) inputPanel {
	p := inputPanel{question: -1, firstOption: -1, lastOption: -1, composer: -1}
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	for i, raw := range lines {
		line := strings.Trim(strings.TrimSpace(raw), "│ \t")
		palette := openCodePalette.MatchString(line)
		if !palette && i < len(lines)-16 {
			continue
		}
		label := strings.TrimSpace(strings.TrimLeft(line, "›❯>"))
		switch {
		case line == "" || prHorizontalRule.MatchString(line):
			continue
		case prOptionRow.MatchString(label):
			// Only the latest contiguous group is a menu.
			if p.firstOption < 0 || p.lastOption+1 != len(p.lines) {
				if p.question < p.lastOption || p.question >= 0 && p.answered() {
					p.question = -1
				}
				p.firstOption = len(p.lines)
			}
			p.lastOption = len(p.lines)
			line = label
		case palette || prInputLine.MatchString(line) || model && prVisibleRequest.MatchString(label):
			p.question = len(p.lines)
		case prPromptLine.MatchString(line):
			p.composer = len(p.lines)
			continue
		case prWorkingLine.MatchString(line) || agySpinner.MatchString(line) || agyWorkingFooter.MatchString(line):
			continue
		}
		p.lines = append(p.lines, line)
	}
	return p
}

// An answer or completed turn after the controls retires the request.
// Text between the question and its choices belongs to the request.
func (p inputPanel) answered() bool {
	end := max(p.question, p.lastOption) + 1
	for i, line := range p.lines[end:] {
		if prAnswerRow.MatchString(line) || end+i < p.composer && prCompletedRow.MatchString(line) {
			return true
		}
	}
	return false
}

func activeInputRequest(screen string, explicit, model bool) (key, row string) {
	p := parseInputPanel(screen, model)
	if !explicit && (!model || p.question < 0 && p.lastOption <= p.firstOption) {
		return "", ""
	}
	if p.question < 0 && p.lastOption < 0 {
		// OpenCode and Pi can identify an editor without a text control.
		if len(p.lines) == 0 {
			return "", ""
		}
		row = p.lines[len(p.lines)-1]
		return row, row
	}
	if p.answered() {
		return "", ""
	}

	// A menu can be the only visible part of a clipped request. Strip the
	// cursor but retain the labels so replacing a menu can alert again.
	if p.question < 0 {
		start := p.firstOption
		if start == 0 || start == p.composer || prAnswerRow.MatchString(p.lines[start-1]) {
			return strings.Join(p.lines[start:p.lastOption+1], "\n"), p.lines[start]
		}
		p.question = start - 1
	}
	row = p.lines[p.question]
	context := []string{row}
	// Claude places the action above its question. Codex places it below.
	// Never include the answer or subsequent output in the identity.
	for i := p.question - 1; i >= 0 && len(context) < 5; i-- {
		line := p.lines[i]
		if prOptionRow.MatchString(line) {
			if i < p.firstOption {
				break
			}
			continue
		}
		if prAnswerRow.MatchString(line) || prInputLine.MatchString(line) {
			break
		}
		context = append([]string{line}, context...)
	}
	if p.firstOption > p.question {
		context = append(context, p.lines[p.question+1:p.firstOption]...)
	} else if p.question+1 < len(p.lines) && strings.HasPrefix(p.lines[p.question+1], "$ ") {
		// The command can be visible before the menu has finished drawing.
		context = append(context, p.lines[p.question+1])
	}
	return strings.Join(context, "\n"), row
}

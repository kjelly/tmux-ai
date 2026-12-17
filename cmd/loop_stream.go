package cmd

import (
	"bytes"
	"strings"
	"unicode"
)

type jsonLineWriter struct {
	line     []byte
	skipping bool
	render   func([]byte)
}

// Always drain stdout. Large tool results and session snapshots can exceed
// the record limit. Discard through LF and resume at the next JSON event.
func (w *jsonLineWriter) Write(p []byte) (int, error) {
	const maxRecord = 8 << 20
	n := len(p)
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		if len(w.line)+len(part) > maxRecord {
			w.skipping = true
		}
		if !w.skipping {
			w.line = append(w.line, part...)
			if complete {
				w.render(w.line)
			}
		}
		if complete {
			w.line = w.line[:0]
			w.skipping = false
		}
		p = rest
	}
	return n, nil
}

func loopDisplayText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

package cmd

import (
	"strings"
	"testing"
)

func TestDraftDispute(t *testing.T) {
	long := strings.Repeat("x", maxDisputeRunes+5)
	for _, tc := range []struct {
		name, report, want string
	}{
		{name: "no field", report: `{"pr":1}`},
		{name: "blank", report: `{"disputed":"  "}`},
		{name: "rebuttal", report: `{"disputed":" cmd/a.go:3 does not hold "}`, want: "cmd/a.go:3 does not hold"},
		{name: "multi-line becomes one line", report: `{"disputed":"one\ntwo"}`, want: "one two"},
		{name: "long is bounded", report: `{"disputed":"` + long + `"}`, want: strings.Repeat("x", maxDisputeRunes) + "…"},
		{name: "invalid JSON", report: `{`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := draftDispute([]byte(tc.report)); got != tc.want {
				t.Fatalf("draftDispute = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReadyCandidateInstructionsOfferDispute(t *testing.T) {
	text := (&genericPRTask{dir: "/tmp/task", number: 7}).readyCandidateInstructions()
	if !strings.Contains(text, "--disputed '<single-line rebuttal") ||
		!strings.Contains(text, "draft-candidate begin") || !strings.Contains(text, "draft-candidate submit") ||
		!strings.Contains(text, "baseRef.target.oid") || strings.Contains(text, "head_sha") {
		t.Fatalf("instructions = %q", text)
	}
}

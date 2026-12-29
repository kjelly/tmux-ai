package cmd

import (
	"strings"
	"testing"
)

func TestRejectionComparison(t *testing.T) {
	first := reviewRound{Head: cachedTip, Base: liveTip, Outcome: reviewNeedsFix, ReviewerRejected: true, Reason: "[#250 case 2 HEAD=failed base=missing] cmd/a.go:1 private output"}
	second := reviewRound{Head: pushedHead, Base: cachedTip, Outcome: reviewNeedsFix, ReviewerRejected: true, Reason: "[#250 case 2 HEAD=failed base=failed] cmd/a.go:2 private different failure"}
	if got := rejectionComparison([]reviewRound{{Outcome: reviewPassed}}); got != "" {
		t.Fatalf("first pass: %q", got)
	}
	for _, tc := range []struct {
		name   string
		change func(*reviewRound)
	}{
		{"comparison", nil},
		{"different case", func(r *reviewRound) { r.Reason = strings.Replace(r.Reason, "case 2", "case 3", 1) }},
		{"different issue", func(r *reviewRound) { r.Reason = strings.Replace(r.Reason, "250", "251", 1) }},
		{"missing identity", func(r *reviewRound) { r.Reason = "cmd/a.go:1 private" }},
		{"missing revision", func(r *reviewRound) { r.Base = "" }},
		{"legacy", func(r *reviewRound) { r.ReviewerRejected = false }},
		{"revision", func(r *reviewRound) { r.Outcome = reviewRevisionChanged }},
		{"abort", func(r *reviewRound) { r.Outcome = reviewAborted }},
		{"pass", func(r *reviewRound) { r.Outcome = reviewPassed }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, _, _ := candidateFixture(t)
			last := second
			if tc.change != nil {
				tc.change(&last)
			}
			var out strings.Builder
			for _, r := range []reviewRound{first, last} {
				if err := gate.recordReviewRound(r, &out); err != nil {
					t.Fatal(err)
				}
			}
			hint, err := gate.repairHint()
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range []string{hint, out.String()} {
				if tc.change != nil {
					if strings.Contains(s, "Repeated acceptance") {
						t.Errorf("unexpected comparison %q", s)
					}
					continue
				}
				for _, want := range []string{"Repeated acceptance gap #250 case 2", "round 1 HEAD cccccccccccc, live base bbbbbbbbbbbb", "round 2 HEAD aaaaaaaaaaaa, live base cccccccccccc", "reviewer reported HEAD=failed base=missing", "reviewer reported HEAD=failed base=failed", "live base result added", "runner verified no checks", "still missing", "common cause"} {
					if !strings.Contains(s, want) {
						t.Errorf("missing %q in %q", want, s)
					}
				}
				if strings.Contains(s, "private") || len(hint) > 1024 {
					t.Errorf("unsafe comparison %q", s)
				}
			}
		})
	}
}

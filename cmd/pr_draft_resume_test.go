package cmd

import "testing"

func TestDraftPaneIdentityMatches(t *testing.T) {
	cases := []struct {
		name, saved, current string
		want                 bool
	}{
		{"same", "/s\n%1\n10", "/s\n%1\n10", true},
		{"different pid", "/s\n%1\n10", "/s\n%1\n11", false},
		{"different pane", "/s\n%1\n10", "/s\n%2\n10", false},
		{"different socket", "/s\n%1\n10", "/t\n%1\n10", false},
		{"legacy session id matches", "/s\n$1501\n10", "/s\n%1\n10", true},
		{"legacy pid differs", "/s\n$1501\n10", "/s\n%1\n11", false},
		{"legacy socket differs", "/s\n$1501\n10", "/t\n%1\n10", false},
		{"trailing newline", "/s\n%1\n10\n", "/s\n%1\n10", true},
	}
	for _, c := range cases {
		if got := draftPaneIdentityMatches(c.saved, c.current); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

package cmd

import (
	"strings"
	"testing"
)

func TestIssuePlanSelection(t *testing.T) {
	for _, tc := range []struct {
		mode, title, label string
		want               bool
	}{
		{"auto", "Fix a typo", "bug", false},
		{"auto", "修正跨模組交接", "", true},
		{"auto", "Fix a DATA RACE", "", true},
		{"auto", "Update docs", "High-Risk", true},
		{"auto", "Update docs", "sa-plan", true},
		{"off", "state machine", "sa-plan", false},
		{"always", "typo", "", true},
		{"", "state machine", "", false},
	} {
		var status issueLoopStatus
		status.Issue.Title = tc.title
		status.Issue.Labels.Nodes = []struct{ Name string }{{tc.label}}
		l := issueLoop{options: prLoopOptions{SAPlan: tc.mode}}
		if got := l.planReason(status); (got != "") != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}

func TestIssuePlanReport(t *testing.T) {
	const valid = `{"issue":7,"behavior":"recover","owner":"runner","invariants":"once","plan":"persist","validation":"restart","non_goals":"UI"}`
	plan, err := parseIssuePlan([]byte(valid), 7)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"recover", "runner", "once", "persist", "restart", "UI"} {
		if !strings.Contains(plan, part) {
			t.Errorf("missing %s in %s", part, plan)
		}
	}
	for _, bad := range []string{"bad", strings.Replace(valid, "7", "8", 1), strings.Replace(valid, "restart", " ", 1)} {
		if _, err := parseIssuePlan([]byte(bad), 7); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestIssuePlanConfig(t *testing.T) {
	cfg := userConfig{Agents: map[string]agentPreset{"planner": {Command: "direnv exec . pi", Mode: "pi"}}, Loop: loopDefaults{SA: "planner", SAPlan: "always"}}
	for _, override := range []bool{false, true} {
		o := prLoopOptions{SAPlan: "off"}
		if _, err := o.resolveAgents(cfg, "", "", true, func(flag string) bool { return flag == "sa-plan" && override }); err != nil {
			t.Fatal(err)
		}
		if (override && o.SAPlan != "off") || (!override && o.SAPlan != "always") || o.SA.Program != "direnv exec . pi" || o.SA.Mode != "pi" {
			t.Fatalf("planner: %v %v", o.SAPlan, o.SA)
		}
	}
}

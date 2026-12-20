package cmd

import (
	"testing"
	"time"
)

func TestParsePaneStateMetadata(t *testing.T) {
	t.Run("full tmux 3.8+ metadata", func(t *testing.T) {
		got := parsePaneState("0|0||claude\t42\t1765422000\t3\t12\t120\t40\t1\n")
		if !got.Known || got.InMode || got.Dead || got.Command != "claude" {
			t.Fatalf("base state = %+v", got)
		}
		if !got.HasOutputGeneration || got.OutputGeneration != 42 {
			t.Fatalf("output generation = (%v, %d)", got.HasOutputGeneration, got.OutputGeneration)
		}
		if !got.HasLastOutputTime || !got.LastOutputTime.Equal(time.Unix(1765422000, 0)) {
			t.Fatalf("last output time = (%v, %v)", got.HasLastOutputTime, got.LastOutputTime)
		}
		if !got.HasHistoryGeneration || got.HistoryGeneration != 3 {
			t.Fatalf("history generation = (%v, %d)", got.HasHistoryGeneration, got.HistoryGeneration)
		}
		if !got.HasHistoryCollected || got.HistoryCollected != 12 {
			t.Fatalf("history collected = (%v, %d)", got.HasHistoryCollected, got.HistoryCollected)
		}
		if !got.HasDimensions || got.Width != 120 || got.Height != 40 {
			t.Fatalf("dimensions = (%v, %dx%d)", got.HasDimensions, got.Width, got.Height)
		}
		if !got.HasAlternateOn || !got.AlternateOn {
			t.Fatalf("alternate_on = (%v, %v)", got.HasAlternateOn, got.AlternateOn)
		}
	})

	t.Run("pane pid is optional and fails closed", func(t *testing.T) {
		if got := parsePaneState("0|0||claude\t42\t1765422000\t3\t12\t120\t40\t1\t4321\n"); !got.HasPID || got.PID != 4321 || !got.HasOutputGeneration {
			t.Fatalf("pid = (%v, %d), state = %+v", got.HasPID, got.PID, got)
		}
		for _, raw := range []string{
			"0|0||claude\t42\t1765422000\t3\t12\t120\t40\t1",
			"0|0||claude\t42\t1765422000\t3\t12\t120\t40\t1\t",
			"0|0||claude\t42\t1765422000\t3\t12\t120\t40\t1\t0",
			"0|0||claude\t42\t1765422000\t3\t12\t120\t40\t1\tx",
		} {
			if got := parsePaneState(raw); got.HasPID || !got.HasOutputGeneration {
				t.Fatalf("raw %q state = %+v", raw, got)
			}
		}
	})

	t.Run("legacy tmux empty 3.8 fields never default to zero", func(t *testing.T) {
		for _, raw := range []string{
			"0|0||claude\t\t\t\t\t120\t40\t0\n",
			"0|0||claude\t\t\t\t\t\t\t\n",
		} {
			got := parsePaneState(raw)
			if !got.Known || got.Command != "claude" {
				t.Fatalf("raw %q base state = %+v", raw, got)
			}
			if got.HasOutputGeneration || got.HasLastOutputTime || got.HasHistoryGeneration || got.HasHistoryCollected {
				t.Fatalf("raw %q unexpectedly set 3.8 flags: %+v", raw, got)
			}
		}
	})

	t.Run("legacy 4-field test stub remains compatible", func(t *testing.T) {
		got := parsePaneState("0|0||claude")
		if !got.Known || got.Command != "claude" {
			t.Fatalf("base state = %+v", got)
		}
		if got.HasOutputGeneration || got.HasLastOutputTime || got.HasHistoryGeneration || got.HasHistoryCollected || got.HasDimensions || got.HasAlternateOn {
			t.Fatalf("legacy 4-field stub set metadata flags: %+v", got)
		}
	})

	t.Run("command containing pipe preserves metadata parsing", func(t *testing.T) {
		got := parsePaneState("0|0||foo|bar\t42\t1765422000\t3\t0\t120\t40\t1")
		if !got.Known || got.Command != "foo|bar" {
			t.Fatalf("command = %q, known = %v", got.Command, got.Known)
		}
		if !got.HasOutputGeneration || got.OutputGeneration != 42 || !got.HasHistoryCollected || got.HistoryCollected != 0 || !got.HasAlternateOn || !got.AlternateOn {
			t.Fatalf("metadata = %+v", got)
		}
	})

	t.Run("malformed numeric and non-positive timestamps fail closed per field", func(t *testing.T) {
		for _, raw := range []string{
			"0|0||claude\tabc\t0\t-1\tx\t0\t40\t2\n",
			"0|0||claude\t1\t-5\t2\t3\t80\t0\tmaybe\n",
		} {
			got := parsePaneState(raw)
			if !got.Known || got.Command != "claude" {
				t.Fatalf("raw %q base state = %+v", raw, got)
			}
			if got.HasLastOutputTime || got.HasDimensions || got.HasAlternateOn {
				t.Fatalf("raw %q accepted invalid fields: %+v", raw, got)
			}
		}
	})
}

package cmd

import "testing"

func TestPRStyledComposerEmpty(t *testing.T) {
	const rule = "────────────────────────────────"
	const claudeFooter = "\x1b[0m" + rule + "\n  Opus | effort:high\n  ⏵⏵ auto mode on"
	claude := func(row string) string { return "transcript\n" + rule + "\n" + row + "\n" + claudeFooter }
	const piFooter = "\n~/repo (draft)\n0.0%/272k (auto)"
	for _, tc := range []struct {
		name, screen string
		want         bool
	}{
		{"bare prompt", claude("❯"), true},
		{"faint placeholder", claude("❯ \x1b[2mTry \"fix lint\""), true},
		{"faint placeholder after non-breaking space", claude("❯ \x1b[2mTry \"fix lint\""), true},
		{"cursor on faint placeholder", claude("❯ \x1b[7mT\x1b[27;2mry \"fix lint\""), true},
		{"faint carried from the previous row", "\x1b[2m" + rule + "\n❯ Try \"fix lint\"\n" + claudeFooter, true},
		{"typed text", claude("❯ fix the bug"), false},
		{"Claude typed text after a hard line break", claude("❯\n  existing second line"), false},
		{"Codex typed text after a hard line break", rule + "\n›\n  existing second line\n" + rule + "\n  ? for shortcuts", false},
		{"typed text after a reset", claude("\x1b[2m\x1b[0m❯ fix the bug"), false},
		{"faint turned off by 22", claude("❯ \x1b[2mTry\x1b[22m it"), false},
		{"typed character under the cursor", claude("❯ \x1b[7mx\x1b[27m"), false},
		{"typed text before a suggestion", claude("❯ fix\x1b[2m the bug"), false},
		{"256-color argument is not faint", claude("❯ \x1b[38;5;2mfix"), false},
		{"truecolor arguments are not codes", claude("❯ \x1b[38;2;2;7;2mfix"), false},
		{"colon colors keep faint", claude("❯ \x1b[2;38:5:244mTry it"), true},
		{"hyperlink around placeholder", claude("❯ \x1b]8;;https://example.com\x1b\\\x1b[2mTry\x1b]8;;\x07"), true},
		{"codex placeholder", rule + "\n\x1b[1m\x1b[39m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m   \n" + rule + "\n  ? for shortcuts", true},
		{"codex typed", rule + "\n\x1b[1m\x1b[39m›\x1b[0m fix it   \n" + rule + "\n  ? for shortcuts", false},
		{"empty pi editor", rule + "\n\n" + rule + piFooter, true},
		{"pi editor with text", rule + "\nfix it\n" + rule + piFooter, false},
		{"no prompt", "working…", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := prStyledComposerEmpty(tc.screen); got != tc.want {
				t.Fatalf("prStyledComposerEmpty() = %v, want %v", got, tc.want)
			}
		})
	}
}

// capture-pane -e writes underline styles with colon subparameters. The plain
// form must still match CaptureScreenClean or the reminder never fires.
func TestPlainPRCaptureStripsColonSubparameters(t *testing.T) {
	styled := "\x1b[1m\x1b[39m›\x1b[0m \x1b[2mAsk Codex\n\x1b[0;4:3m\x1b[58;2;255;0;0mcurly\x1b[0m \x1b]8;;https://x.y\x1b\\link\x1b]8;;\x1b\\   \n"
	if got, want := plainPRCapture(styled), "› Ask Codex\ncurly link"; got != want {
		t.Fatalf("plainPRCapture() = %q, want %q", got, want)
	}
}

func TestPRReminderEchoMatches(t *testing.T) {
	const rule = "────────────────────────────────"
	const prompt = "Continue the task at /workspace/prompt.txt"
	for _, tc := range []struct {
		rows string
		want bool
	}{
		{"❯ " + prompt, true},
		{"❯ Continue the task\n  at /workspace/prompt.txt", true},
		{"› Continue the task at /work\n  space/prompt.txt", true},
		{"❯ " + prompt + "\n  typed user text", false},
		{"❯ typed user text " + prompt, false},
		{"❯ " + prompt + "\n", false},
	} {
		screen := rule + "\n" + tc.rows + "\n" + rule + "\n  Opus | effort:high"
		if got := prReminderEchoMatches(screen, prompt); got != tc.want {
			t.Errorf("match for %q = %v, want %v", tc.rows, got, tc.want)
		}
	}
}

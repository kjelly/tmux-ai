package cmd

import (
	"strings"
	"testing"
)

func TestPrintTmuxAIProcesses(t *testing.T) {
	const panes = "10\t%4\t2\tdev\twork space\n" +
		"20\t%8\t0\tother\tshell\n" +
		"10\t%4\t7\tlinked\twork space\n"
	const processes = `
10 pts/1 Ss bash
11 pts/1 Sl+ tmux-ai
12 pts/1 Sl /opt/My Tools/tmux-ai
13 pts/1 Sl+ tmux-ai
14 pts/1 Z tmux-ai
15 pts/1 S tmux-ai-helper
16 pts/9 Sl tmux-ai
17 ? Sl tmux-ai
20 pts/2 Ss bash
21 pts/2 Sl tmux-ai
`
	var out strings.Builder
	if err := printTmuxAIProcesses(&out, panes, processes, "13"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(strings.Fields(out.String()), " ")
	want := "SESSION WINDOW PANE PID " +
		"dev 2 (work space) %4 11 dev 2 (work space) %4 12 " +
		"other 0 (shell) %8 21 " +
		"linked 7 (work space) %4 11 linked 7 (work space) %4 12"
	if got != want {
		t.Errorf("unexpected process list:\n%s", out.String())
	}
}

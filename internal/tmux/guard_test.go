package tmux

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestGuardedExecutorChecksEachCommand(t *testing.T) {
	refused := errors.New("refused")
	for _, tc := range []struct {
		name string
		call func(Executor) error
		want error
	}{
		{name: "keys to a refused pane", call: func(e Executor) error { return e.SendKeysContext(context.Background(), "%1", "y") }, want: refused},
		{name: "text to a refused pane", call: func(e Executor) error { return e.SendTextContext(context.Background(), "%1", "task") }, want: refused},
		{name: "a capture of a refused pane", call: func(e Executor) error {
			_, err := e.CaptureScreenCleanContext(context.Background(), "%1")
			return err
		}, want: refused},
		{name: "keys to another pane", call: func(e Executor) error { return e.SendKeysContext(context.Background(), "%2", "y") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ran [][]string
			guard := func(_ context.Context, args []string) error {
				if i := slices.Index(args, "-t"); i >= 0 && i+1 < len(args) && args[i+1] == "%1" {
					return refused
				}
				return nil
			}
			e := NewGuardedExecutor(DefaultOptions(), guard).(*executorImpl)
			e.options.PasteChunkDelay = 0
			e.command = func(args ...string) (string, error) {
				ran = append(ran, args)
				return "", nil
			}
			err := tc.call(e)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for _, args := range ran {
				if slices.Contains(args, "%1") {
					t.Fatalf("ran a command for the refused pane: %q", args)
				}
			}
			if tc.want == nil && len(ran) == 0 {
				t.Fatal("no command ran")
			}
		})
	}
}

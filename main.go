package main

import (
	"os"

	"github.com/llmore/tmux-ai/cmd"
)

func main() {
	if err := cmd.Execute(); err != nil {
		os.Exit(1)
	}
}

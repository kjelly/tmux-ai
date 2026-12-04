//go:build !unix

package cmd

import "os/exec"

func setPRReviewCommandCancellation(_ *exec.Cmd) {}

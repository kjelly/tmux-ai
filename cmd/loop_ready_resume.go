package cmd

import "fmt"

// loopReadyTask records a delivered built-in Ready task in the job's progress.
type loopReadyTask struct {
	PR        int
	Dir, Pane string
}

// recordLoopReadyTask saves a Ready task before Enter and forgets the previous
// one when a Draft task replaces it.
func recordLoopReadyTask(options prLoopOptions, task *genericPRTask, pane string) error {
	p := options.jobProgress
	if p == nil || (task.phase != prReady && p.Ready == nil) {
		return nil
	}
	previous := p.Ready
	p.Ready = nil
	if task.phase == prReady {
		p.Ready = &loopReadyTask{PR: task.number, Dir: task.dir, Pane: pane}
	}
	if err := options.saveJobProgress(); err != nil {
		p.Ready = previous
		return err
	}
	return nil
}

// retainedReadyTaskError stops an observe resume of an item whose Ready task
// was delivered before the job stopped.
//
// A resumed job does not take over that task. The runner cannot tell from
// outside whether the agent that received it is still running: the pane, its
// foreground process group and a launcher all outlive an agent that exited or
// was replaced. The agent may also have written blocker, repair or merge
// reports that GitHub alone does not show. So the user checks the agent and
// its reports, and a confirmed retry continues from the GitHub state.
func retainedReadyTaskError(progress loopProgress) error {
	r := progress.Ready
	if r == nil || progress.Done {
		return nil
	}
	return fmt.Errorf("PR #%d: a Ready task was sent to pane %s before the job stopped, and a resumed job does not take it over; check that agent and its reports in %s, then use jobs resume --confirmed --retry to continue from the GitHub state", r.PR, r.Pane, r.Dir)
}

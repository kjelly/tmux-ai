package agentsession

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/llmore/tmux-ai/internal/procgroup"
)

const PromptPlaceholder = "{prompt}"

// RunCommand keeps the full invocation for each turn, but identifies the
// inner agent for session binding. Only argv after Ollama's -- belongs to it.
type RunCommand struct {
	Argv       []string
	Executable string
	StreamPi   bool
	AppServer  bool
}

type launchParts struct {
	direnv, ollama []string
	executable     string
	options        []string
}

// splitLaunch recognizes only the documented launcher prefixes. Keep option
// boundaries intact: e.g. an Ollama model name is never a Pi option.
func splitLaunch(args []string) launchParts {
	var parts launchParts
	if len(args) >= 4 && filepath.Base(args[0]) == "direnv" && args[1] == "exec" {
		parts.direnv, args = args[:3:3], args[3:]
	}
	if len(args) == 0 {
		return parts
	}
	parts.executable, parts.options = args[0], args[1:]
	if len(args) >= 3 && filepath.Base(args[0]) == "ollama" && args[1] == "launch" {
		parts.executable = args[2]
		if sep := slices.Index(args[3:], "--"); sep >= 0 {
			parts.ollama = args[: sep+4 : sep+4]
			parts.options = args[sep+4:]
		} else {
			parts.ollama = append(slices.Clone(args), "--")
			parts.options = nil
		}
	}
	return parts
}

// ParseRun returns nil for interactive commands. An explicit agent mode also
// works with private wrappers that already implement the one-shot invocation.
func ParseRun(program, mode string) (*RunCommand, error) {
	switch mode {
	case "interactive":
		return nil, nil
	case "", "auto", "codex", "pi", "omp", "opencode":
	default:
		return nil, fmt.Errorf("unknown agent mode %q (choose auto, interactive, codex, pi, omp or opencode)", mode)
	}
	args := strings.Fields(program)
	parts := splitLaunch(args)
	name := filepath.Base(parts.executable)
	options := parts.options
	run := &RunCommand{Argv: args, Executable: parts.executable}
	if len(args) == 0 {
		return nil, nil
	}
	if mode != "" && mode != "auto" && name != mode {
		if name == "agy" || name == "pi" || name == "omp" || name == "opencode" || name == "claude" || name == "codex" || parts.ollama != nil {
			return nil, fmt.Errorf("agent mode %q does not match %q", mode, name)
		}
		// Session maintenance uses the native CLI, never an opaque wrapper.
		name, run.Executable = mode, mode
	} else {
		var flag string
		switch name {
		case "agy":
			print, err := agyPrintMode(options)
			if err != nil || !print {
				return nil, err
			}
		case "pi", "omp":
			// Preserve explicit output modes and opaque wrappers' own protocols.
			run.StreamPi = !slices.ContainsFunc(options, func(arg string) bool {
				return arg == "--mode" || strings.HasPrefix(arg, "--mode=")
			})
			if !slices.Contains(options, "-p") && !slices.Contains(options, "--print") {
				flag = "-p"
			}
		case "codex":
			if len(options) > 0 && options[0] == "app-server" {
				run.AppServer = true
				options = options[1:]
			} else if len(options) == 0 || (options[0] != "exec" && options[0] != "e") {
				flag = "exec"
			} else {
				options = options[1:]
			}
		case "opencode":
			if len(options) == 0 || options[0] != "run" {
				flag = "run"
			}
		default:
			return nil, nil
		}
		if flag != "" {
			if mode != name {
				return nil, nil
			}
			prefix := args[:len(args)-len(options)]
			if parts.ollama != nil {
				prefix = append(parts.direnv, parts.ollama...)
			}
			run.Argv = append(slices.Clone(prefix), flag)
			run.Argv = append(run.Argv, options...)
		}
	}
	// Only a non-interactive invocation has a prompt slot. Interactive
	// commands keep their original text for the shell.
	if slots := strings.Count(program, PromptPlaceholder); slots > 0 && (slots != 1 || !slices.Contains(options, PromptPlaceholder)) {
		return nil, fmt.Errorf("use {prompt} exactly once as a separate agent argument")
	}
	if strings.ContainsAny(strings.Replace(program, PromptPlaceholder, "", 1), "'\"\\;|&<>()`$*?[]{}#~\n") {
		return nil, fmt.Errorf("use plain arguments for %s non-interactive mode", name)
	}
	if run.AppServer {
		return run, validateAppServer(options)
	}
	if name == "codex" {
		return run, validateCodexExec(options, filepath.Base(parts.executable) == "codex")
	}
	for _, arg := range options {
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "--session", "--session-id", "--session-dir", "--no-session", "--continue", "-c", "--resume", "-r", "--fork", "--", "--worktree", "-w":
			return nil, fmt.Errorf("%s: the loop manages the session and checkout; omit %s", name, key)
		case "--cwd", "--restore", "--from-claude", "--from-codex", "--from-agy", "--goal":
			if name == "omp" {
				return nil, fmt.Errorf("omp: %s conflicts with loop-managed print mode, session or checkout", key)
			}
		case "-s":
			if name == "opencode" {
				return nil, fmt.Errorf("the loop manages OpenCode sessions; omit -s")
			}
		}
	}
	return run, nil
}

// Unlike Pi, AGY treats the value immediately after the print flag as
// the prompt. Keep interactive invocations outside the loop's JSON protocol.
func agyPrintMode(options []string) (bool, error) {
	printIndex := -1
	var conflict string
	for i, arg := range options {
		key, _, attached := strings.Cut(arg, "=")
		if !strings.HasPrefix(key, "-") {
			continue
		}
		switch strings.TrimLeft(key, "-") {
		case "p", "print", "prompt":
			if attached || printIndex >= 0 {
				return false, fmt.Errorf("agy: use a single print flag with a separate prompt")
			}
			printIndex = i
		case "conversation", "continue", "c", "resume", "r", "input-format", "output-format", "prompt-interactive", "i":
			conflict = key
		}
	}
	if printIndex < 0 {
		return false, nil
	}
	if conflict != "" {
		return false, fmt.Errorf("agy: the loop manages print mode and conversation selection; omit %s", conflict)
	}
	slot := slices.Index(options, PromptPlaceholder)
	if slot < 0 {
		slot = len(options)
	}
	if slot != printIndex+1 {
		return false, fmt.Errorf("agy: put {prompt} immediately after the print flag, or put the flag last")
	}
	return true, nil
}

// Version probes and export/import use the native CLI inside the same
// direnv environment. Only reopening the agent needs Ollama's model launcher.
func (rec *Record) sessionArgs(reopen bool, argv ...string) []string {
	run := splitLaunch(strings.Fields(rec.Program))
	if reopen && run.ollama != nil {
		argv = append(run.ollama, argv[1:]...)
	}
	return append(run.direnv, argv...)
}

func (rec *Record) nativeCommand(ctx context.Context, argv ...string) *exec.Cmd {
	args := rec.sessionArgs(false, argv...)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	procgroup.Isolate(cmd)
	if filepath.Base(args[0]) == "direnv" {
		cmd.Dir = rec.WorkDir
	}
	return cmd
}

// A positional argument could select an existing thread (resume) or
// replace the loop prompt. Only wrappers have their own argument grammar.
func validateCodexExec(options []string, native bool) error {
	for i := 0; i < len(options); i++ {
		arg := options[i]
		key, _, attached := strings.Cut(arg, "=")
		switch key {
		case "resume", "review", "--last", "--ephemeral", "--worktree", "--cd", "--", "-", "--session", "--session-id", "--resume":
			return fmt.Errorf("codex: the loop manages the session, prompt and checkout; omit %s", key)
		case "-c", "--config", "-m", "--model", "-s", "--sandbox", "-p", "--profile", "-i", "--image", "-o", "--output-last-message",
			"--enable", "--disable", "--local-provider", "--add-dir", "--thread-source", "--cyber-access-program", "--output-schema", "--color", "--remote", "--remote-auth-token-env", "--env":
			if !attached {
				i++
				if i == len(options) || options[i] == PromptPlaceholder || strings.HasPrefix(options[i], "-") {
					return fmt.Errorf("codex: missing value for %s", key)
				}
			}
		default:
			if strings.HasPrefix(key, "-C") || (native && !strings.HasPrefix(arg, "-") && arg != PromptPlaceholder) {
				return fmt.Errorf("codex: unexpected argument %q; the loop supplies the checkout and prompt", arg)
			}
		}
	}
	return nil
}

// Keep the transport private to the pane. Subcommands, other listeners and
// startup authentication modes do not implement our stdio conversation.
func validateAppServer(args []string) error {
	for i := 0; i < len(args); i++ {
		key, value, attached := strings.Cut(args[i], "=")
		switch key {
		case PromptPlaceholder:
			if !attached {
				continue
			}
		case "-c", "--config", "--enable", "--disable":
			if !attached {
				i++
				if i < len(args) {
					value = args[i]
				}
			}
			if value != "" && value != PromptPlaceholder && !strings.HasPrefix(value, "-") {
				continue
			}
		}
		return fmt.Errorf("codex app-server: unsupported or incomplete option %q; the loop manages stdio and prompts", key)
	}
	return nil
}

// ConfiguredModel reports an explicit launch choice, never a runtime inference.
// Ignore opaque wrappers, shell syntax and ambiguous overrides. Do not persist
// argv, which can contain credentials or prompts.
func ConfiguredModel(program string) string {
	if strings.ContainsAny(program, "'\"\\;|&<>()`$*?[]#~\n") {
		return ""
	}
	parts := splitLaunch(strings.Fields(program))
	name := filepath.Base(parts.executable)
	switch name {
	case "codex", "pi", "omp", "opencode", "agy", "claude":
	default:
		return ""
	}
	flags := parts.options
	if len(parts.ollama) != 0 {
		flags = append(slices.Clone(parts.ollama[3:len(parts.ollama)-1]), flags...)
	}
	var model string
	for i := 0; i < len(flags); i++ {
		key, value, attached := strings.Cut(flags[i], "=")
		if key == "--" || key == PromptPlaceholder {
			break
		}
		if key != "--model" && !(key == "-m" && (name == "codex" || name == "opencode")) {
			continue
		}
		if !attached {
			i++
			if i == len(flags) {
				return ""
			}
			value = flags[i]
		}
		if model != "" || !modelID.MatchString(value) {
			return ""
		}
		model = value
	}
	return model
}

var modelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/+-]{0,127}$`)

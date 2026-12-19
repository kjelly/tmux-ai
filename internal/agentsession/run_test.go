package agentsession

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRunLaunchers(t *testing.T) {
	for _, tc := range []struct{ mode, program, agent, want string }{
		{"auto", "codex", "", ""},
		{"interactive", "codex exec", "", ""},
		{"auto", "direnv exec . /bin/codex exec -c model_reasoning_effort=high {prompt}", "/bin/codex", "direnv exec . /bin/codex exec -c model_reasoning_effort=high {prompt}"},
		{"codex", "codex --model demo", "codex", "codex exec --model demo"},
		{"codex", "ollama launch codex -m demo", "codex", "ollama launch codex -m demo -- exec"},
		{"pi", "pi {prompt}", "pi", "pi -p {prompt}"},
		{"opencode", "opencode {prompt}", "opencode", "opencode run {prompt}"},
		{"auto", "direnv exec . pi -p {prompt} --model demo", "pi", "direnv exec . pi -p {prompt} --model demo"},
		{"auto", "ollama launch opencode --model test -- run {prompt}", "opencode", "ollama launch opencode --model test -- run {prompt}"},
		{"auto", "omp", "", ""},
		{"auto", "omp -p", "omp", "omp -p"},
		{"auto", "direnv exec . /bin/omp --print {prompt}", "/bin/omp", "direnv exec . /bin/omp --print {prompt}"},
		{"auto", "ollama launch omp --model glm-5.4:cloud -- -p {prompt}", "omp", "ollama launch omp --model glm-5.4:cloud -- -p {prompt}"},
		{"omp", "omp --model demo", "omp", "omp -p --model demo"},
		{"omp", "ollama launch omp --model glm-5.4:cloud", "omp", "ollama launch omp --model glm-5.4:cloud -- -p"},
		{"auto", "agy", "", ""},
		{"auto", "agy --mode plan", "", ""},
		{"interactive", "agy -p", "", ""},
		{"auto", "agy -p", "agy", "agy -p"},
		{"auto", "direnv exec . /bin/agy --model demo --print {prompt}", "/bin/agy", "direnv exec . /bin/agy --model demo --print {prompt}"},
		{"auto", "agy --prompt {prompt} --mode auto", "agy", "agy --prompt {prompt} --mode auto"},
		{"auto", "direnv exec . pi -p", "pi", "direnv exec . pi -p"},
		{"auto", "/bin/direnv exec /env /bin/opencode run", "/bin/opencode", "/bin/direnv exec /env /bin/opencode run"},
		{"auto", "ollama launch pi --model foo -- --print", "pi", "ollama launch pi --model foo -- --print"},
		{"auto", "direnv exec . ollama launch opencode -m foo -- run --standalone", "opencode", "direnv exec . ollama launch opencode -m foo -- run --standalone"},
		{"auto", "ollama launch pi --model foo", "", ""},
		{"auto", "direnv exec . ollama launch claude -- -p", "", ""},
		{"auto", "direnv exec . pi", "", ""},
		{"interactive", "direnv exec . pi -p", "", ""},
		{"pi", "direnv exec . pi --provider foo", "pi", "direnv exec . pi -p --provider foo"},
		{"pi", "ollama launch pi -m foo", "pi", "ollama launch pi -m foo -- -p"},
		{"opencode", "direnv exec /env ollama launch opencode --model foo -- --standalone", "opencode", "direnv exec /env ollama launch opencode --model foo -- run --standalone"},
		{"opencode", "opencode run", "opencode", "opencode run"},
		{"pi", "my-wrapper --fast", "pi", "my-wrapper --fast"},
	} {
		run, err := ParseRun(tc.program, tc.mode)
		if err != nil || tc.want == "" && run != nil || tc.want != "" && (run == nil || run.Executable != tc.agent || !slices.Equal(run.Argv, strings.Fields(tc.want))) {
			t.Errorf("%s %q: %+v, %v", tc.mode, tc.program, run, err)
		}
	}
	for _, program := range []string{"ollama launch pi -- --session old -p", "direnv exec . pi -p --no-session", "direnv exec . ollama launch opencode -- run -c", "direnv exec . pi -p ; echo bad"} {
		if _, err := ParseRun(program, "auto"); err == nil {
			t.Errorf("accepted %s", program)
		}
	}
}

func TestInteractivePromptText(t *testing.T) {
	for _, tc := range []struct{ mode, program string }{
		{"auto", `claude --append-system-prompt "${prompt}"`},
		{"auto", `claude --append-system-prompt 'Leave the {prompt} placeholder unchanged'`},
		{"auto", "pi {prompt}"},
		{"auto", "opencode {prompt}"},
		{"interactive", "pi -p {prompt}"},
	} {
		if run, err := ParseRun(tc.program, tc.mode); err != nil || run != nil {
			t.Errorf("%s %q: ParseRun = %v, %v; want interactive command", tc.mode, tc.program, run, err)
		}
	}
}

func TestInvalidPromptTemplate(t *testing.T) {
	for _, program := range []string{
		"codex app-server --listen ws://localhost:8080", "codex app-server --startup-oauth", "codex app-server daemon", "codex app-server -c {prompt}", "codex app-server --config", "codex app-server --stdio",
		"codex exec resume --last", "codex exec --ephemeral", "codex exec -C/tmp", "codex exec --cd=dir", "codex exec --worktree", "codex exec fixed", "codex exec --model {prompt}", "codex exec {prompt} {prompt}",
		"omp -p --session-id=old", "omp -p --no-session", "omp --print --restore", "omp -p --cwd=/elsewhere",
		"omp -p --from-claude", "omp -p {prompt} {prompt}",
		"agy -p fixed", "agy -p=hello", "agy {prompt} -p", "agy -p {prompt} --print",
		"agy --continue -p", "agy -r latest -p", "agy --conversation=other -p",
		"agy --input-format stream-json -p", "agy --output-format text -p",
		"agy -i hello -p", "agy -p {prompt} {prompt}", "direnv exec . agy -p {prompt} ; exit",
		"pi -p {prompt} {prompt}", "pi -p prefix{prompt}", "pi -p '{prompt}'",
		"direnv exec {prompt} pi -p", "ollama launch pi --model {prompt} -- -p",
		"opencode run {prompt} --session old", "pi -p {prompt} ; echo bad",
		"pi -p {prompt} {other}",
		`pi -p "${prompt}"`, `opencode run {prompt} --model "${prompt}"`,
	} {
		if _, err := ParseRun(program, "auto"); err == nil {
			t.Errorf("accepted %q", program)
		}
	}
}

func TestRunSessionEnvironment(t *testing.T) {
	setupState(t)
	work := t.TempDir()
	bin := t.TempDir()
	writeExecutable(t, bin, "direnv", `set -eu
[ "$PWD" = "$EXPECTED_WORK" ] && [ "$1 $2" = "exec ." ] || exit 2
export TEST_ENV=loaded
shift 2
exec "$@"`)
	writeExecutable(t, bin, "opencode", `set -eu
[ "$TEST_ENV" = loaded ] || exit 3
if [ "$1" = --version ]; then echo test-version; exit; fi
[ "$1 $2" = "session export" ] || exit 4
printf '{"info":{"id":"%s"}}' "$3"`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EXPECTED_WORK", work)
	rec, err := Create("direnv exec . ollama launch opencode --model test -- run", work, "PR test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := Prepare(ctx, rec, opencodeAdapter{}, "opencode", nil); err != nil || rec.AgentVersion != "test-version" {
		t.Fatalf("prepare: %q %v", rec.AgentVersion, err)
	}
	if err := ArchiveAll(ctx, rec); err != nil {
		t.Fatal(err)
	}
	cmds := opencodeAdapter{}.Resume(rec, rec.Sessions[0], work)
	if !slices.Equal(cmds[0], []string{"direnv", "exec", ".", "opencode", "session", "import", "--directory", work, rec.Sessions[0].Archive.Location}) || !slices.Equal(cmds[1], []string{"direnv", "exec", ".", "ollama", "launch", "opencode", "--model", "test", "--", "--session", rec.ExpectedID}) {
		t.Fatalf("resume: %q", cmds)
	}
	rec.Program = "direnv exec /fixed pi --print"
	rec.Executable = "pi"
	path := filepath.Join(work, "session.jsonl")
	pi := piAdapter{}.Resume(rec, Session{Archive: &Archive{Location: path}}, work)
	if !slices.Equal(pi[0], []string{"direnv", "exec", "/fixed", "pi", "--session", path}) {
		t.Fatalf("pi resume: %q", pi)
	}
}

func TestCodexAppServerMode(t *testing.T) {
	for _, program := range []string{"codex app-server", "direnv exec . /bin/codex app-server -c model=demo {prompt}", "codex app-server --config=sandbox_mode=workspace-write"} {
		for _, mode := range []string{"auto", "codex"} {
			run, err := ParseRun(program, mode)
			if err != nil || run == nil || !run.AppServer || !slices.Equal(run.Argv, strings.Fields(program)) {
				t.Fatalf("%q: %+v %v", program, run, err)
			}
		}
	}
}

func TestConfiguredModel(t *testing.T) {
	for program, want := range map[string]string{
		"codex exec -m gpt-6.3-astra {prompt}":              "gpt-6.3-astra",
		"direnv exec . /bin/codex exec --model=gpt-6.2-sol": "gpt-6.2-sol",
		"ollama launch pi --model qwen:32b -- -p {prompt}":  "qwen:32b",
		"opencode run -m vendor/name":                       "vendor/name",
		"pi --model a --model b":                            "",
		"codex exec -m":                                     "",
		"codex exec -m $TOKEN":                              "",
		"codex exec -m good && echo --model secret":         "",
		"codex exec -- --model fake":                        "",
		"codex exec":                                        "",
		"wrapper -m opaque":                                 "",
	} {
		if got := ConfiguredModel(program); got != want {
			t.Errorf("%q: got %q, want %q", program, got, want)
		}
	}
}

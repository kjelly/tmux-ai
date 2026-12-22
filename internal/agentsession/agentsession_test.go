package agentsession

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func setupState(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

func writeExecutable(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDetect(t *testing.T) {
	bin := t.TempDir()
	codexPath := writeExecutable(t, bin, "codex", "exit 0\n")
	writeExecutable(t, bin, "claude", "exit 0\n")
	writeExecutable(t, bin, "agy", "exit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		program, agent, executable string
		reason                     string
	}{
		{program: "claude", agent: "claude", executable: filepath.Join(bin, "claude")},
		{program: "claude --dangerously-skip-permissions", agent: "claude", executable: "claude"},
		{program: "FOO=1 env codex --yolo", agent: "codex", executable: "codex"},
		{program: codexPath, agent: "codex", executable: codexPath},
		{program: "agy --dangerously-skip-permissions", reason: `no session adapter for "agy"`},
		{program: "claude; echo done", reason: "shell syntax"},
		{program: "codex --model \"$MODEL\"", reason: "shell syntax"},
	} {
		adapter, executable, reason := Detect(tc.program)
		if tc.reason != "" {
			if adapter != nil || !strings.Contains(reason, tc.reason) {
				t.Errorf("Detect(%q) = %v, %q; want reason %q", tc.program, adapter, reason, tc.reason)
			}
			continue
		}
		if adapter == nil || adapter.Name() != tc.agent || executable != tc.executable {
			t.Errorf("Detect(%q) = %v, %q, %q; want %s, %q", tc.program, adapter, executable, reason, tc.agent, tc.executable)
		}
	}
}

func TestRecordEventKeepsOnlyIdentifiers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "binding.jsonl")
	if err := RecordEvent(path, []byte(`{"thread-id":"x"}`)); err == nil {
		t.Fatal("RecordEvent created a binding file the runner did not make")
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	notify := `{"type":"agent-turn-complete","thread-id":"t1","turn-id":"u1","cwd":"/w","input-messages":["secret prompt"],"last-assistant-message":"secret reply"}`
	hook := `{"session_id":"s1","transcript_path":"/p/s1.jsonl","cwd":"/w","hook_event_name":"SessionStart","source":"startup"}` + "\n"
	for _, payload := range []string{notify, hook} {
		if err := RecordEvent(path, []byte(payload)); err != nil {
			t.Fatal(err)
		}
	}
	if err := RecordEvent(path, []byte(`{"type":"x"}`)); err == nil {
		t.Fatal("RecordEvent accepted a payload without a session ID")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret") {
		t.Fatalf("binding file kept conversation content: %s", data)
	}
	events, err := ReadEvents(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].SessionID != "t1" || events[0].TurnID != "u1" || events[0].Event != "agent-turn-complete" ||
		events[1].SessionID != "s1" || events[1].Source != "startup" || events[1].Transcript != "/p/s1.jsonl" {
		t.Fatalf("events = %+v", events)
	}
}

func newRecord(t *testing.T, workdir string) *Record {
	t.Helper()
	rec, err := Create("agent", workdir, "Issue #1 issue agent")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec.BindingPath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return rec
}

func hook(t *testing.T, rec *Record, payload map[string]string) {
	t.Helper()
	data, _ := json.Marshal(payload)
	if err := RecordEvent(rec.BindingPath(), data); err != nil {
		t.Fatal(err)
	}
}

func writeClaudeTranscript(t *testing.T, config, id string, prompt, reply string) string {
	t.Helper()
	dir := filepath.Join(config, "projects", "-work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".jsonl")
	lines := []string{
		fmt.Sprintf(`{"type":"mode","sessionId":%q}`, id),
		fmt.Sprintf(`{"type":"user","sessionId":%q,"message":{"role":"user","content":%q}}`, id, prompt),
		fmt.Sprintf(`{"type":"assistant","sessionId":%q,"message":{"content":[{"type":"text","text":%q},{"type":"tool_use","name":"x"}]}}`, id, reply),
		fmt.Sprintf(`{"type":"user","sessionId":%q,"message":{"content":"<command-name>/exit</command-name>"}}`, id),
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudeArchivesOnlySessionsCreatedByTheLaunch(t *testing.T) {
	setupState(t)
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	rec := newRecord(t, "/work")
	rec.Agent = "claude"
	args, err := claudeAdapter{}.LaunchArgs(rec, []string{"/bin/tmux-ai", "agent-sessions", "record", rec.BindingPath()})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 4 || args[0] != "--session-id" || args[1] != rec.ExpectedID || args[2] != "--settings" {
		t.Fatalf("args = %q", args)
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct{ Type, Command string }
		}
	}
	if err := json.Unmarshal([]byte(args[3]), &settings); err != nil || len(settings.Hooks["SessionStart"]) != 1 ||
		!strings.Contains(settings.Hooks["SessionStart"][0].Hooks[0].Command, "'agent-sessions' 'record'") {
		t.Fatalf("settings = %s (%v)", args[3], err)
	}

	main := writeClaudeTranscript(t, config, rec.ExpectedID, "first", "done")
	cleared := writeClaudeTranscript(t, config, "22222222-2222-4222-8222-222222222222", "second", "ok")
	hook(t, rec, map[string]string{"session_id": rec.ExpectedID, "transcript_path": main, "source": "startup"})
	hook(t, rec, map[string]string{"session_id": "22222222-2222-4222-8222-222222222222", "transcript_path": cleared, "source": "clear"})
	hook(t, rec, map[string]string{"session_id": rec.ExpectedID, "transcript_path": main, "source": "compact"})
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if rec.Status != StatusArchived || len(rec.Sessions) != 2 {
		t.Fatalf("record = %+v", rec)
	}
	for _, s := range rec.Sessions {
		if s.Archive == nil || s.Archive.Kind != KindExport || filepath.Dir(s.Archive.Location) != filepath.Join(rec.Dir(), "claude") {
			t.Fatalf("session = %+v", s)
		}
	}
	turn, err := LastTurn("claude", rec.Sessions[0].Archive.Location)
	if err != nil || turn.User != "first" || turn.Assistant != "done" {
		t.Fatalf("LastTurn = %+v, %v", turn, err)
	}
	resume := claudeAdapter{}.Resume(rec, rec.Sessions[0], "/elsewhere")
	if len(resume) != 1 || strings.Join(resume[0], " ") != "agent --resume "+rec.Sessions[0].Archive.Location && strings.Join(resume[0], " ") != "claude --resume "+rec.Sessions[0].Archive.Location {
		t.Fatalf("resume = %q", resume)
	}

	// A conversation opened with /resume was not created by the launch.
	hook(t, rec, map[string]string{"session_id": "33333333-3333-4333-8333-333333333333", "source": "resume"})
	if _, err := (claudeAdapter{}).Sessions(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "did not create") {
		t.Fatalf("Sessions after /resume = %v", err)
	}
}

func TestClaudeFindsTranscriptWithoutHook(t *testing.T) {
	setupState(t)
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	rec := newRecord(t, "/work")
	rec.Agent, rec.ExpectedID = "claude", "44444444-4444-4444-8444-444444444444"
	if _, err := (claudeAdapter{}).Sessions(context.Background(), rec); err == nil {
		t.Fatal("Sessions succeeded without a transcript")
	}
	writeClaudeTranscript(t, config, rec.ExpectedID, "p", "r")
	sessions, err := claudeAdapter{}.Sessions(context.Background(), rec)
	if err != nil || len(sessions) != 1 || sessions[0].ID != rec.ExpectedID {
		t.Fatalf("Sessions = %+v, %v", sessions, err)
	}
	// A transcript that names another session is not copied.
	if err := os.WriteFile(sessions[0].Source, []byte(`{"sessionId":"other"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (claudeAdapter{}).Archive(context.Background(), rec, sessions[0]); err == nil {
		t.Fatal("Archive copied a transcript of another session")
	}
}

type fakeCodex struct {
	home, calls string
	path        string
}

// newFakeCodex installs a codex executable that archives like Codex does, by
// moving the rollout into archived_sessions, and logs each call.
func newFakeCodex(t *testing.T) fakeCodex {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	calls := filepath.Join(t.TempDir(), "calls")
	if err := os.MkdirAll(filepath.Join(home, "archived_sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := writeExecutable(t, t.TempDir(), "codex", fmt.Sprintf(`echo "$*" >> %q
[ -n "$FAKE_CODEX_FAIL" ] && [ -z "$FAKE_CODEX_FAIL_ID" -o "$FAKE_CODEX_FAIL_ID" = "$2" ] && { echo "$FAKE_CODEX_FAIL" >&2; exit 1; }
for f in %q/sessions/*/*/*/rollout-*-"$2".jsonl; do mv "$f" %q/archived_sessions/; done
`, calls, home, home))
	return fakeCodex{home: home, calls: calls, path: path}
}

func (f fakeCodex) rollout(t *testing.T, id, cwd string, created time.Time, prompt string) {
	t.Helper()
	dir := filepath.Join(f.home, "sessions", "2026", "12", "09")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":%q,"timestamp":%q,"cwd":%q}}`, id, created.UTC().Format(time.RFC3339Nano), cwd),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":%q}}`, created.UTC().Format(time.RFC3339Nano), "turn-"+id),
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>x</environment_context>"}]}}`,
		fmt.Sprintf(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}`, prompt),
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"PONG"}]}}`,
	}
	name := fmt.Sprintf("rollout-2026-12-09T11-17-50-%s.jsonl", id)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// childRollout saves a thread whose session_meta carries extra fields, such as
// forked_from_id. Like a real forked rollout, it begins with the parent's
// copied history, whose turn has no parent_turn_id, followed by the thread's
// own first turn, spawned by parentTurn.
func (f fakeCodex) childRollout(t *testing.T, id, cwd string, created time.Time, extra, turn, parentTurn string, inherited ...string) {
	t.Helper()
	dir := filepath.Join(f.home, "sessions", "2026", "12", "09")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"timestamp":%q,"cwd":%q,%s}}`, id, created.UTC().Format(time.RFC3339Nano), cwd, extra),
		`{"type":"session_meta","payload":{"id":"copied-parent","source":"vscode"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-copied","turn_attribution":{"turn_id":"turn-copied","parent_turn_id":null}}}`,
	}
	// Copied history of a nested sub-agent holds its ancestors' creation turns,
	// attributed to turns of the ancestors' own parents.
	for _, ancestorTurn := range inherited {
		lines = append(lines, fmt.Sprintf(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"copied-%s","turn_attribution":{"turn_id":"copied-%s","parent_turn_id":%q}}}`, ancestorTurn, ancestorTurn, ancestorTurn))
	}
	lines = append(lines, fmt.Sprintf(`{"type":"event_msg","payload":{"type":"task_started","turn_id":%q,"turn_attribution":{"turn_id":%q,"parent_turn_id":%q}}}`, turn, turn, parentTurn))
	name := fmt.Sprintf("rollout-2026-12-09T11-17-50-%s.jsonl", id)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// appendTurn adds a turn the thread ran itself, started at the given time.
func (f fakeCodex) appendTurn(t *testing.T, id, turn string, at time.Time) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(f.home, "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl"))
	if len(matches) != 1 {
		t.Fatalf("rollout of %s: %v", id, matches)
	}
	file, err := os.OpenFile(matches[0], os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := fmt.Fprintf(file, `{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":%q}}`+"\n", at.UTC().Format(time.RFC3339Nano), turn); err != nil {
		t.Fatal(err)
	}
}

func (f fakeCodex) callCount(t *testing.T) int {
	data, err := os.ReadFile(f.calls)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func TestCodexArchivesBoundThreadsOnce(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	args, err := codexAdapter{}.LaunchArgs(rec, []string{"/bin/tmux ai", "record", `a"b\c`})
	if err != nil || len(args) != 2 || args[0] != "-c" || args[1] != `notify=["/bin/tmux ai","record","a\"b\\c"]` {
		t.Fatalf("LaunchArgs = %q, %v", args, err)
	}

	own := "019b0000-0000-7000-8000-000000000001"
	user := "019b0000-0000-7000-8000-000000000002"
	codex.rollout(t, own, work, rec.StartedAt.Add(time.Second), "task")
	// A session the user opened in the same directory is never reported by
	// this launch's notifier, so it is left alone.
	codex.rollout(t, user, work, rec.StartedAt.Add(time.Second), "mine")
	hook(t, rec, map[string]string{"thread-id": own, "turn-id": "turn-" + own, "type": "agent-turn-complete"})
	// Title generation threads are reported but never saved.
	hook(t, rec, map[string]string{"thread-id": "019b0000-0000-7000-8000-00000000000f", "type": "agent-turn-complete"})
	hook(t, rec, map[string]string{"thread-id": own, "turn-id": "turn-" + own, "type": "agent-turn-complete"})

	t.Setenv("FAKE_CODEX_FAIL", "failed to archive session")
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "failed to archive session") {
		t.Fatalf("ArchiveAll with failing codex = %v", err)
	}
	t.Setenv("FAKE_CODEX_FAIL", "")
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if rec.Status != StatusArchived || len(rec.Sessions) != 1 || rec.Sessions[0].ID != own || rec.Sessions[0].Archive.Kind != KindNative {
		t.Fatalf("record = %+v", rec)
	}
	if active, archived, _ := codexRollouts(user); active == "" || archived != "" {
		t.Fatalf("user session moved: active %q archived %q", active, archived)
	}
	calls := codex.callCount(t)
	if err := ArchiveAll(context.Background(), rec); err != nil || codex.callCount(t) != calls {
		t.Fatalf("second ArchiveAll = %v, calls %d -> %d", err, calls, codex.callCount(t))
	}

	// A retry after the archive succeeded but before the record was saved
	// reuses the native archive instead of archiving again.
	reloaded, err := Load(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.Sessions, reloaded.Status = nil, StatusFailed
	if err := ArchiveAll(context.Background(), reloaded); err != nil || codex.callCount(t) != calls || reloaded.Sessions[0].Archive == nil {
		t.Fatalf("ArchiveAll after lost save = %v, calls %d -> %d", err, calls, codex.callCount(t))
	}

	turn, err := LastTurn("codex", rec.Sessions[0].Archive.Location)
	if err != nil || turn.User != "task" || turn.Assistant != "PONG" {
		t.Fatalf("LastTurn = %+v, %v", turn, err)
	}
	resume := codexAdapter{}.Resume(rec, rec.Sessions[0], "/elsewhere")
	if len(resume) != 2 || resume[0][1] != "unarchive" || strings.Join(resume[1][1:], " ") != "resume "+own+" -C /elsewhere" {
		t.Fatalf("resume = %q", resume)
	}
}

func TestCodexArchivesSubagentThreadsOfTheLaunch(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	main := "019b0000-0000-7000-8000-000000000001"
	fork := "019b0000-0000-7000-8000-000000000002"
	sub := "019b0000-0000-7000-8000-000000000003"
	temp := "019b0000-0000-7000-8000-000000000004"
	at := rec.StartedAt.Add(time.Second)
	codex.rollout(t, main, work, at, "task")
	// A sub-agent is reported before its own sub-agent's parent is known to
	// be owned, so ownership must follow the chain, not the report order.
	codex.childRollout(t, sub, work, at, `"source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+fork+`","agent_path":"/root/review"}}}`, "turn-sub-first", "turn-fork", "turn-"+main)
	codex.childRollout(t, fork, work, at, `"forked_from_id":"`+main+`"`, "turn-fork-first", "turn-"+main)
	codex.appendTurn(t, fork, "turn-fork", at)
	hook(t, rec, map[string]string{"thread-id": sub, "turn-id": "turn-sub"})
	hook(t, rec, map[string]string{"thread-id": fork, "turn-id": "turn-fork"})
	hook(t, rec, map[string]string{"thread-id": main, "turn-id": "turn-" + main})
	// A temporary auto-review session is reported but has no rollout.
	hook(t, rec, map[string]string{"thread-id": temp, "turn-id": "turn-temp"})
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if rec.Status != StatusArchived || len(rec.Sessions) != 3 {
		t.Fatalf("record = %+v", rec)
	}
	for _, id := range []string{main, fork, sub} {
		if active, archived, _ := codexRollouts(id); active != "" || archived == "" {
			t.Fatalf("thread %s: active %q archived %q", id, active, archived)
		}
	}
}

func TestCodexRejectsForksOfThreadsTheLaunchDoesNotOwn(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	own := "019b0000-0000-7000-8000-000000000001"
	user := "019b0000-0000-7000-8000-000000000002"
	forked := "019b0000-0000-7000-8000-000000000003"
	at := rec.StartedAt.Add(time.Second)
	codex.rollout(t, own, work, at, "task")
	codex.rollout(t, user, work, at, "mine")
	codex.childRollout(t, forked, work, at, `"forked_from_id":"`+user+`"`, "turn-"+user, "")
	hook(t, rec, map[string]string{"thread-id": own, "turn-id": "turn-" + own})
	hook(t, rec, map[string]string{"thread-id": forked, "turn-id": "turn-forked"})
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "first turn was not run by this launch") {
		t.Fatalf("ArchiveAll = %v", err)
	}
	if codex.callCount(t) != 0 {
		t.Fatal("codex archive ran although a reported thread is not the launch's")
	}
	// A fork in another directory is rejected even when its parent is owned.
	rec = newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	other := "019b0000-0000-7000-8000-000000000004"
	codex.childRollout(t, other, t.TempDir(), at, `"forked_from_id":"`+own+`"`, "turn-other-first", "turn-"+own)
	hook(t, rec, map[string]string{"thread-id": own, "turn-id": "turn-" + own})
	hook(t, rec, map[string]string{"thread-id": other, "turn-id": "turn-other"})
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "not in the launch directory") {
		t.Fatalf("ArchiveAll of a fork elsewhere = %v", err)
	}
}

// A thread forked from an owned thread by another Codex process, then resumed
// in the launch, names no launch turn as its spawner, even if it was created
// while an owned turn was running.
func TestCodexRejectsForksNotSpawnedByLaunchTurns(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	own := "019b0000-0000-7000-8000-000000000001"
	forked := "019b0000-0000-7000-8000-000000000002"
	at := rec.StartedAt.Add(time.Second)
	codex.rollout(t, own, work, at, "task")
	// No spawning turn, and a spawning turn the launch never reported.
	for _, parentTurn := range []string{"", "turn-unreported"} {
		codex.childRollout(t, forked, work, at, `"forked_from_id":"`+own+`"`, "turn-"+own, parentTurn)
		hook(t, rec, map[string]string{"thread-id": own, "turn-id": "turn-" + own})
		hook(t, rec, map[string]string{"thread-id": forked, "turn-id": "turn-forked"})
		if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "first turn was not run by this launch") {
			t.Fatalf("parent turn %q: ArchiveAll = %v", parentTurn, err)
		}
		if codex.callCount(t) != 0 {
			t.Fatal("codex archive ran for a fork the launch did not spawn")
		}
	}
}

// A fork that names a launch turn but was created after that turn ended was
// not created during it.
func TestCodexRejectsForksCreatedOutsideTheNamedTurn(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	own := "019b0000-0000-7000-8000-000000000001"
	forked := "019b0000-0000-7000-8000-000000000002"
	codex.rollout(t, own, work, rec.StartedAt.Add(time.Second), "task")
	codex.childRollout(t, forked, work, time.Now().Add(time.Hour), `"forked_from_id":"`+own+`"`, "turn-forked-first", "turn-"+own)
	hook(t, rec, map[string]string{"thread-id": own, "turn-id": "turn-" + own})
	hook(t, rec, map[string]string{"thread-id": forked, "turn-id": "turn-forked"})
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "first turn was not run by this launch") {
		t.Fatalf("ArchiveAll = %v", err)
	}
	if codex.callCount(t) != 0 {
		t.Fatal("codex archive ran for a fork created after its named turn ended")
	}
}

func TestCodexRejectsThreadsCreatedElsewhere(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	for _, tc := range []struct {
		name    string
		cwd     string
		created time.Duration
		want    string
	}{
		{name: "resumed older thread", cwd: work, created: -time.Hour, want: "before this launch"},
		{name: "other directory", cwd: t.TempDir(), created: time.Second, want: "not in the launch directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newRecord(t, work)
			rec.Agent, rec.Executable = "codex", codex.path
			id := fmt.Sprintf("019b0000-0000-7000-8000-%012d", len(tc.name))
			codex.rollout(t, id, tc.cwd, rec.StartedAt.Add(tc.created), "p")
			hook(t, rec, map[string]string{"thread-id": id, "turn-id": "turn-" + id})
			err := ArchiveAll(context.Background(), rec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ArchiveAll = %v, want %q", err, tc.want)
			}
			if codex.callCount(t) != 0 {
				t.Fatal("codex archive ran for a thread the launch did not create")
			}
		})
	}
	// The user opens another Codex session in the same directory after the
	// launch, and the agent resumes it. The launch reports only its own turn
	// in that thread, so the thread is left to the user.
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	user := "019b0000-0000-7000-8000-0000000000aa"
	codex.rollout(t, user, work, rec.StartedAt.Add(time.Second), "mine")
	hook(t, rec, map[string]string{"thread-id": user, "turn-id": "turn-resumed-here", "type": "agent-turn-complete"})
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "first turn was not run by this launch") {
		t.Fatalf("ArchiveAll of a resumed user thread = %v", err)
	}
	if codex.callCount(t) != 0 {
		t.Fatal("codex archive ran for the user's thread")
	}
	// A notifier that reports no turn IDs cannot show ownership either.
	rec = newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	hook(t, rec, map[string]string{"thread-id": user, "type": "agent-turn-complete"})
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "first turn was not run by this launch") {
		t.Fatalf("ArchiveAll without turn IDs = %v", err)
	}

	rec = newRecord(t, work)
	rec.Agent = "codex"
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "no saved session") {
		t.Fatalf("ArchiveAll without a reported thread = %v", err)
	}
}

func TestRecordsListNewestFirst(t *testing.T) {
	setupState(t)
	first := newRecord(t, "/a")
	time.Sleep(1100 * time.Millisecond)
	second := newRecord(t, "/b")
	records, err := List()
	if err != nil || len(records) != 2 || records[0].ID != second.ID || records[1].ID != first.ID {
		t.Fatalf("List = %v, %v", records, err)
	}
	if _, err := Load("../x"); err == nil {
		t.Fatal("Load accepted a path")
	}
}

// List skips launch directories without a readable record; ListAll reports
// them, so a caller deciding for every launch never misses one.
func TestListAllReportsUnreadableRecords(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, dir string)
	}{
		{name: "damaged record", damage: func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "record.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "record not written yet", damage: func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "record.json")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			good, err := Create("codex", t.TempDir(), "PR #1 draft agent")
			if err != nil {
				t.Fatal(err)
			}
			bad, err := Create("codex", t.TempDir(), "PR #2 draft agent")
			if err != nil {
				t.Fatal(err)
			}
			tc.damage(t, bad.Dir())
			records, err := List()
			if err != nil || len(records) != 1 || records[0].ID != good.ID {
				t.Fatalf("List = %v, %v", records, err)
			}
			if records, err := ListAll(); err == nil || !strings.Contains(err.Error(), bad.ID) {
				t.Fatalf("ListAll = %v, %v", records, err)
			}
		})
	}
}

// fakeOpencode installs an opencode executable backed by a directory of
// exported sessions. It logs every call; FAKE_OPENCODE_FAIL makes export fail.
func fakeOpencode(t *testing.T) (store, calls string) {
	t.Helper()
	store, calls = t.TempDir(), filepath.Join(t.TempDir(), "calls")
	bin := t.TempDir()
	writeExecutable(t, bin, "opencode", fmt.Sprintf(`[ "$1" = --version ] && { echo "opencode v0.0.0-test"; exit 0; }
echo "$*" >> %[2]q
if [ "$1 $2" = "session export" ]; then
  [ -n "$FAKE_OPENCODE_FAIL" ] && { echo "$FAKE_OPENCODE_FAIL" >&2; exit 1; }
  [ -f %[1]q/"$3".json ] || { echo "Session not found: $3" >&2; exit 1; }
  if [ -p /dev/stdout ] && [ -n "$FAKE_OPENCODE_PIPE_TRUNCATES" ]; then head -c 100 %[1]q/"$3".json; exit 0; fi
  cat %[1]q/"$3".json
elif [ "$1 $2" = "session import" ]; then
  id=$(basename "$5" .json)
  [ -f %[1]q/"$id".json ] && { echo "Session already exists"; exit 0; }
  cp "$5" %[1]q/"$id".json
fi
`, store, calls))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_OPENCODE_FAIL", "")
	return store, calls
}

func writeOpencodeSession(t *testing.T, store, id, prompt, reply string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"info": map[string]any{"id": id},
		"messages": []any{
			map[string]any{"type": "user", "text": "old prompt"},
			map[string]any{"type": "assistant", "content": []any{map[string]any{"type": "text", "text": "old reply"}}},
			map[string]any{"type": "user", "text": prompt},
			map[string]any{"type": "assistant", "content": []any{
				map[string]any{"type": "reasoning", "text": "hidden"},
				map[string]any{"type": "text", "text": reply}}},
			map[string]any{"type": "idle"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOpencodeBindsArchivesAndResumesItsOwnSession(t *testing.T) {
	setupState(t)
	store, calls := fakeOpencode(t)
	adapter, executable, reason := Detect("opencode --auto")
	if adapter == nil || adapter.Name() != "opencode" || reason != "" {
		t.Fatalf("Detect = %v, %q, %q", adapter, executable, reason)
	}
	rec, err := Create("opencode --auto", "/work", "Issue #1 issue agent")
	if err != nil {
		t.Fatal(err)
	}
	args, err := Prepare(context.Background(), rec, adapter, executable, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 || args[0] != "--session" || args[1] != rec.ExpectedID || !strings.HasPrefix(rec.ExpectedID, "ses_") ||
		rec.AgentVersion != "opencode v0.0.0-test" {
		t.Fatalf("args = %q, record = %+v", args, rec)
	}
	other, err := newOpencodeSessionID()
	if err != nil || other == rec.ExpectedID {
		t.Fatalf("session IDs repeat: %q %q (%v)", other, rec.ExpectedID, err)
	}

	// Nothing was saved yet, for example because the user never sent a prompt.
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "saved no session") {
		t.Fatalf("ArchiveAll without a session = %v", err)
	}
	// Another OpenCode session in the same directory is never taken.
	writeOpencodeSession(t, store, "ses_someoneelse", "theirs", "theirs")
	writeOpencodeSession(t, store, rec.ExpectedID, "last prompt", "last reply")

	t.Setenv("FAKE_OPENCODE_FAIL", "export broke")
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "export broke") || rec.Status == StatusArchived {
		t.Fatalf("ArchiveAll with failing export = %v, status %s", err, rec.Status)
	}
	t.Setenv("FAKE_OPENCODE_FAIL", "")
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if rec.Status != StatusArchived || len(rec.Sessions) != 1 || rec.Sessions[0].ID != rec.ExpectedID {
		t.Fatalf("record = %+v", rec)
	}
	archive := rec.Sessions[0].Archive
	if archive == nil || archive.Kind != KindExport || archive.Location != filepath.Join(rec.Dir(), "opencode", rec.ExpectedID+".json") {
		t.Fatalf("archive = %+v", archive)
	}
	log, _ := os.ReadFile(calls)
	if strings.Contains(string(log), "ses_someoneelse") {
		t.Fatalf("touched another session:\n%s", log)
	}
	turn, err := LastTurn("opencode", archive.Location)
	if err != nil || turn.User != "last prompt" || turn.Assistant != "last reply" {
		t.Fatalf("LastTurn = %+v, %v", turn, err)
	}

	// Archiving again reuses the archive even after OpenCode forgot the session.
	if err := os.Remove(filepath.Join(store, rec.ExpectedID+".json")); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatalf("second ArchiveAll = %v", err)
	}

	// Resume imports the session again, then opens it by ID.
	dir := t.TempDir()
	resume := adapter.Resume(rec, rec.Sessions[0], dir)
	want := [][]string{
		{executable, "session", "import", "--directory", dir, archive.Location},
		{executable, "--session", rec.ExpectedID},
	}
	if fmt.Sprint(resume) != fmt.Sprint(want) {
		t.Fatalf("resume = %q, want %q", resume, want)
	}
	for _, argv := range resume[:1] {
		if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%q: %v\n%s", argv, err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(store, rec.ExpectedID+".json")); err != nil {
		t.Fatalf("session was not imported: %v", err)
	}
}

// OpenCode truncates a large export written to a pipe (anomalyco/opencode#57266),
// so the export must be captured through a file.
func TestOpencodeArchivesALargeExportThatTruncatesOnAPipe(t *testing.T) {
	setupState(t)
	store, _ := fakeOpencode(t)
	t.Setenv("FAKE_OPENCODE_PIPE_TRUNCATES", "1")
	rec := newRecord(t, "/work")
	rec.Agent, rec.ExpectedID = "opencode", "ses_big"
	writeOpencodeSession(t, store, "ses_big", "p", strings.Repeat("long reply ", 5000))
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatalf("ArchiveAll = %v", err)
	}
	want, _ := os.ReadFile(filepath.Join(store, "ses_big.json"))
	got, err := os.ReadFile(filepath.Join(rec.Dir(), "opencode", "ses_big.json"))
	if err != nil || string(got) != string(want) {
		t.Fatalf("archive incomplete: %v (%d of %d bytes)", err, len(got), len(want))
	}
}

func TestOpencodeRearchivesWhenTheArchiveFileWasDeleted(t *testing.T) {
	setupState(t)
	store, _ := fakeOpencode(t)
	rec := newRecord(t, "/work")
	rec.Agent, rec.ExpectedID = "opencode", "ses_gone"
	writeOpencodeSession(t, store, "ses_gone", "p", "r")
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	path := rec.Session("ses_gone").Archive.Location
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	rec.Status = StatusFailed
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatalf("retry = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("archive was not rewritten: %v", err)
	}
	if rec.Status != StatusArchived {
		t.Fatalf("status = %v", rec.Status)
	}
}

func TestOpencodeRefusesAnExportOfAnotherSession(t *testing.T) {
	setupState(t)
	store, _ := fakeOpencode(t)
	rec := newRecord(t, "/work")
	rec.Agent, rec.ExpectedID = "opencode", "ses_mine"
	writeOpencodeSession(t, store, "ses_mine", "p", "r")
	writeOpencodeSession(t, store, "ses_wrong", "p", "r")
	if err := os.Rename(filepath.Join(store, "ses_wrong.json"), filepath.Join(store, "ses_mine.json")); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "expected ses_mine") {
		t.Fatalf("ArchiveAll = %v", err)
	}
}

// fakePi installs a pi executable that only answers --version; tests write the
// session files Pi would have saved in the launch's session directory.
func fakePi(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	writeExecutable(t, bin, "pi", `[ "$1" = --version ] && { echo "1.2.3-test"; exit 0; }
exit 0
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func writePiSession(t *testing.T, dir, id, prompt, reply string) string {
	t.Helper()
	lines := []string{
		fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-01-01T00:00:00.000Z","cwd":"/work"}`, id),
		`{"type":"message","id":"a","message":{"role":"system","content":""}}`,
		fmt.Sprintf(`{"type":"message","id":"b","message":{"role":"user","content":[{"type":"text","text":%q}]}}`, prompt),
		fmt.Sprintf(`{"type":"message","id":"c","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, reply),
	}
	path := filepath.Join(dir, "2026-01-01T00-00-00-000Z_"+id+".jsonl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPiBindsArchivesAndResumesItsOwnSession(t *testing.T) {
	setupState(t)
	fakePi(t)
	adapter, executable, reason := Detect("pi --offline")
	if adapter == nil || adapter.Name() != "pi" || reason != "" {
		t.Fatalf("Detect = %v, %q, %q", adapter, executable, reason)
	}
	rec, err := Create("pi --offline", "/work", "Issue #1 issue agent")
	if err != nil {
		t.Fatal(err)
	}
	args, err := Prepare(context.Background(), rec, adapter, executable, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(rec.Dir(), "pi-sessions")
	if fmt.Sprint(args) != fmt.Sprint([]string{"--session-dir", dir, "--session-id", rec.ExpectedID}) ||
		rec.ExpectedID == "" || rec.AgentVersion != "1.2.3-test" {
		t.Fatalf("args = %q, record = %+v", args, rec)
	}
	if adapter.ExitCommand() != "/quit" {
		t.Fatalf("exit command = %q", adapter.ExitCommand())
	}

	// Pi saved nothing yet, for example because the user never sent a prompt.
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "saved no session") {
		t.Fatalf("ArchiveAll without a session = %v", err)
	}
	// A session started by /new in the same pane is not this launch's session.
	writePiSession(t, dir, "other-session", "theirs", "theirs")
	if err := ArchiveAll(context.Background(), rec); err == nil || rec.Status == StatusArchived {
		t.Fatalf("ArchiveAll took another session: %v", err)
	}
	// A file named for the launch whose header names another session is refused.
	bad := writePiSession(t, dir, "other-session", "p", "r")
	if err := os.Rename(bad, filepath.Join(dir, "2026-01-02T00-00-00-000Z_"+rec.ExpectedID+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveAll(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "expected "+rec.ExpectedID) {
		t.Fatalf("ArchiveAll with a mismatched header = %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "2026-01-02T00-00-00-000Z_"+rec.ExpectedID+".jsonl")); err != nil {
		t.Fatal(err)
	}

	source := writePiSession(t, dir, rec.ExpectedID, "last prompt", "last reply")
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if rec.Status != StatusArchived || len(rec.Sessions) != 1 || rec.Sessions[0].ID != rec.ExpectedID {
		t.Fatalf("record = %+v", rec)
	}
	archive := rec.Sessions[0].Archive
	if archive == nil || archive.Kind != KindExport || archive.Location != filepath.Join(rec.Dir(), "pi", rec.ExpectedID+".jsonl") {
		t.Fatalf("archive = %+v", archive)
	}
	want, _ := os.ReadFile(source)
	if got, err := os.ReadFile(archive.Location); err != nil || string(got) != string(want) {
		t.Fatalf("archive differs from the session file: %v", err)
	}
	turn, err := LastTurn("pi", archive.Location)
	if err != nil || turn.User != "last prompt" || turn.Assistant != "last reply" {
		t.Fatalf("LastTurn = %+v, %v", turn, err)
	}

	// The native session may disappear; the archive still resumes it.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatalf("repeated ArchiveAll after the session file vanished = %v", err)
	}
	resume := adapter.Resume(rec, rec.Sessions[0], t.TempDir())
	if fmt.Sprint(resume) != fmt.Sprint([][]string{{executable, "--session", archive.Location}}) {
		t.Fatalf("resume = %q", resume)
	}
}

// After /tree moves back to an earlier turn, the abandoned branch's later
// messages stay in the file but are not the conversation being resumed.
func TestPiLastTurnFollowsTheActiveBranch(t *testing.T) {
	msg := func(id, parent, role, text string) string {
		return fmt.Sprintf(`{"type":"message","id":%q,"parentId":%q,"message":{"role":%q,"content":[{"type":"text","text":%q}]}}`, id, parent, role, text)
	}
	lines := []string{
		`{"type":"session","version":3,"id":"s","cwd":"/work"}`,
		msg("u1", "", "user", "first"),
		msg("a1", "u1", "assistant", "first reply"),
		msg("u2", "a1", "user", "abandoned prompt"),
		msg("a2", "u2", "assistant", "abandoned reply"),
		`{"type":"branch_summary","id":"bs","parentId":"a1","summary":"x"}`,
		msg("u3", "bs", "user", "resumed prompt"),
		msg("a3", "u3", "assistant", "resumed reply"),
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn, err := LastTurn("pi", path)
	if err != nil || turn.User != "resumed prompt" || turn.Assistant != "resumed reply" {
		t.Fatalf("LastTurn = %+v, %v", turn, err)
	}
	// Leaf moved back to an earlier turn with nothing after it.
	lines = lines[:5]
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if turn, err = LastTurn("pi", path); err != nil || turn.User != "abandoned prompt" {
		t.Fatalf("LastTurn = %+v, %v", turn, err)
	}
}

// Codex notifies only when a turn completes. When the agent exits before its
// root turn does, the launch holds a sub-agent's report but none for the root
// thread or for the turn that spawned the sub-agent (issue #113).
func TestCodexArchivesRootThreadWhoseTurnWasNeverReported(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	main := "019b0000-0000-7000-8000-000000000001"
	sub := "019b0000-0000-7000-8000-000000000002"
	at := rec.StartedAt.Add(time.Second)
	codex.rollout(t, main, work, at, "task")
	codex.childRollout(t, sub, work, at.Add(40*time.Second), `"forked_from_id":"`+main+`","source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+main+`","agent_path":"/root/review"}}}`, "turn-sub-first", "turn-"+main)
	hook(t, rec, map[string]string{"thread-id": sub, "turn-id": "turn-sub"})
	if err := ArchiveAll(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if rec.Status != StatusArchived || len(rec.Sessions) != 2 {
		t.Fatalf("record = %+v", rec)
	}
	for _, id := range []string{main, sub} {
		if active, archived, _ := codexRollouts(id); active != "" || archived == "" {
			t.Fatalf("thread %s: active %q archived %q", id, active, archived)
		}
	}
}

// A failed archive of the root is retried: the child archived by the first
// attempt must still lead the retry to the root it left behind.
func TestCodexRetryArchivesRootAfterChildWasArchived(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	main := "019b0000-0000-7000-8000-000000000001"
	sub := "019b0000-0000-7000-8000-000000000002"
	at := rec.StartedAt.Add(time.Second)
	codex.rollout(t, main, work, at, "task")
	codex.childRollout(t, sub, work, at.Add(40*time.Second), `"forked_from_id":"`+main+`","source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+main+`","agent_path":"/root/review"}}}`, "turn-sub-first", "turn-"+main)
	hook(t, rec, map[string]string{"thread-id": sub, "turn-id": "turn-sub"})
	t.Setenv("FAKE_CODEX_FAIL", "failed to archive session")
	t.Setenv("FAKE_CODEX_FAIL_ID", main)
	if err := ArchiveAll(context.Background(), rec); err == nil {
		t.Fatal("ArchiveAll succeeded although the root failed to archive")
	}
	t.Setenv("FAKE_CODEX_FAIL", "")
	reloaded, err := Load(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := ArchiveAll(context.Background(), reloaded); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{main, sub} {
		if active, archived, _ := codexRollouts(id); active != "" || archived == "" {
			t.Fatalf("thread %s: active %q archived %q", id, active, archived)
		}
	}
}

// The ownership of an unreported parent must still be proven: a thread that
// predates the launch, runs elsewhere, was not the child's spawning turn, or is
// itself a fork stays with the user.
func TestCodexRejectsChildrenOfUnreportedThreadsNotProvenToBeTheLaunchs(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	for _, tc := range []struct {
		name       string
		cwd        string
		created    time.Duration
		parentTurn string
	}{
		{name: "resumed older thread", cwd: work, created: -time.Hour, parentTurn: "turn-%s"},
		{name: "other directory", cwd: t.TempDir(), created: time.Second, parentTurn: "turn-%s"},
		{name: "unknown spawning turn", cwd: work, created: time.Second, parentTurn: "turn-elsewhere"},
		{name: "no spawning turn", cwd: work, created: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newRecord(t, work)
			rec.Agent, rec.Executable = "codex", codex.path
			n := len(tc.name)
			main := fmt.Sprintf("019b0000-0000-7000-8000-%012d", n)
			sub := fmt.Sprintf("019b0000-0000-7000-8000-%012d", n+100)
			codex.rollout(t, main, tc.cwd, rec.StartedAt.Add(tc.created), "mine")
			parentTurn := tc.parentTurn
			if strings.Contains(parentTurn, "%s") {
				parentTurn = fmt.Sprintf(parentTurn, main)
			}
			codex.childRollout(t, sub, work, rec.StartedAt.Add(time.Minute), `"forked_from_id":"`+main+`"`, "turn-sub-first", parentTurn)
			hook(t, rec, map[string]string{"thread-id": sub, "turn-id": "turn-sub"})
			if err := ArchiveAll(context.Background(), rec); err == nil {
				t.Fatal("ArchiveAll accepted a child of a thread the launch did not create")
			}
			if codex.callCount(t) != 0 {
				t.Fatal("codex archive ran for threads the launch did not create")
			}
		})
	}
}

// The first attempt confirms the root and archives only the child. If the
// child's archive is then compressed or unreadable, the retry finishes the
// root from the saved thread list instead of rereading that archive.
func TestCodexRetryArchivesRootAfterChildArchiveBecameUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(t *testing.T, archived string) string
		// legacy simulates a record saved before the thread list was kept.
		legacy  bool
		wantErr string
	}{
		{name: "compressed", break_: func(t *testing.T, p string) string {
			if err := os.Rename(p, p+".zst"); err != nil {
				t.Fatal(err)
			}
			return p + ".zst"
		}},
		{name: "truncated", break_: func(t *testing.T, p string) string {
			if err := os.Truncate(p, 0); err != nil {
				t.Fatal(err)
			}
			return p
		}},
		{name: "legacy compressed", legacy: true, wantErr: "did not save its full thread list", break_: func(t *testing.T, p string) string {
			if err := os.Rename(p, p+".zst"); err != nil {
				t.Fatal(err)
			}
			return p + ".zst"
		}},
		{name: "legacy truncated", legacy: true, wantErr: "did not save its full thread list", break_: func(t *testing.T, p string) string {
			if err := os.Truncate(p, 0); err != nil {
				t.Fatal(err)
			}
			return p
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupState(t)
			codex := newFakeCodex(t)
			work := t.TempDir()
			rec := newRecord(t, work)
			rec.Agent, rec.Executable = "codex", codex.path
			main := "019b0000-0000-7000-8000-000000000001"
			sub := "019b0000-0000-7000-8000-000000000002"
			at := rec.StartedAt.Add(time.Second)
			codex.rollout(t, main, work, at, "task")
			codex.childRollout(t, sub, work, at.Add(40*time.Second), `"forked_from_id":"`+main+`","source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+main+`","agent_path":"/root/review"}}}`, "turn-sub-first", "turn-"+main)
			hook(t, rec, map[string]string{"thread-id": sub, "turn-id": "turn-sub"})
			t.Setenv("FAKE_CODEX_FAIL", "failed to archive session")
			t.Setenv("FAKE_CODEX_FAIL_ID", main)
			if err := ArchiveAll(context.Background(), rec); err == nil {
				t.Fatal("ArchiveAll succeeded although the root failed to archive")
			}
			t.Setenv("FAKE_CODEX_FAIL", "")
			_, archived, _ := codexRollouts(sub)
			tc.break_(t, archived)
			reloaded, err := Load(rec.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.legacy {
				reloaded.SessionsComplete = false
				reloaded.Sessions = reloaded.Sessions[:0:0]
				reloaded.Sessions = append(reloaded.Sessions, Session{ID: sub, Archive: &Archive{Kind: KindNative, Location: archived}})
			}
			err = ArchiveAll(context.Background(), reloaded)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if active, _, _ := codexRollouts(main); active == "" {
					t.Fatal("root was archived without evidence")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if active, archived, _ := codexRollouts(main); active != "" || archived == "" {
				t.Fatalf("root: active %q archived %q", active, archived)
			}
			if reloaded.Status != StatusArchived {
				t.Fatalf("status = %s", reloaded.Status)
			}
		})
	}
}

// A legacy launch whose child archive is compressed still archives a root the
// notifier reported, since that root needs no parent evidence from the child.
func TestCodexLegacyRetryArchivesReportedRootButStaysIncomplete(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	main := "019b0000-0000-7000-8000-000000000001"
	sub := "019b0000-0000-7000-8000-000000000002"
	rec.StartedAt = time.Now().Add(-time.Hour)
	at := rec.StartedAt.Add(time.Second)
	codex.rollout(t, main, work, at, "task")
	codex.childRollout(t, sub, work, at.Add(time.Minute), `"forked_from_id":"`+main+`","source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+main+`","agent_path":"/root/review"}}}`, "turn-sub-first", "turn-"+main)
	hook(t, rec, map[string]string{"thread-id": sub, "turn-id": "turn-sub"})
	hook(t, rec, map[string]string{"thread-id": main, "turn-id": "turn-" + main})
	t.Setenv("FAKE_CODEX_FAIL", "failed to archive session")
	t.Setenv("FAKE_CODEX_FAIL_ID", main)
	if err := ArchiveAll(context.Background(), rec); err == nil {
		t.Fatal("ArchiveAll succeeded although the root failed to archive")
	} else {
		t.Log(err)
	}
	t.Setenv("FAKE_CODEX_FAIL", "")
	_, archived, _ := codexRollouts(sub)
	if err := os.Rename(archived, archived+".zst"); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.SessionsComplete = false
	reloaded.Sessions = []Session{{ID: sub, Archive: &Archive{Kind: KindNative, Location: archived + ".zst"}}}
	err = ArchiveAll(context.Background(), reloaded)
	if err == nil || !strings.Contains(err.Error(), "did not save its full thread list") {
		t.Fatalf("err = %v, want the unresolved-parent error", err)
	}
	if active, _, _ := codexRollouts(main); active != "" {
		t.Fatal("reported root stayed active")
	}
	if reloaded.Status == StatusArchived {
		t.Fatal("launch marked archived although the child's parent is unknown")
	}
}

// A legacy launch whose child archive is compressed still archives a root the
// notifier reported, since that root needs no parent evidence from the child.
func TestCodexLegacyRetryFinishesAfterChildArchiveZstd(t *testing.T) {
	setupState(t)
	codex := newFakeCodex(t)
	work := t.TempDir()
	rec := newRecord(t, work)
	rec.Agent, rec.Executable = "codex", codex.path
	main := "019b0000-0000-7000-8000-000000000001"
	sub := "019b0000-0000-7000-8000-000000000002"
	rec.StartedAt = time.Now().Add(-time.Hour)
	at := rec.StartedAt.Add(time.Second)
	codex.rollout(t, main, work, at, "task")
	codex.childRollout(t, sub, work, at.Add(time.Minute), `"forked_from_id":"`+main+`","source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+main+`","agent_path":"/root/review"}}}`, "turn-sub-first", "turn-"+main)
	hook(t, rec, map[string]string{"thread-id": sub, "turn-id": "turn-sub"})
	hook(t, rec, map[string]string{"thread-id": main, "turn-id": "turn-" + main})
	t.Setenv("FAKE_CODEX_FAIL", "failed to archive session")
	t.Setenv("FAKE_CODEX_FAIL_ID", main)
	if err := ArchiveAll(context.Background(), rec); err == nil {
		t.Fatal("ArchiveAll succeeded although the root failed to archive")
	} else {
		t.Log(err)
	}
	t.Setenv("FAKE_CODEX_FAIL", "")
	_, archived, _ := codexRollouts(sub)
	raw, err := os.ReadFile(archived)
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := zstd.NewWriter(nil)
	if err := os.WriteFile(archived+".zst", enc.EncodeAll(raw, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(archived); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.SessionsComplete = false
	reloaded.Sessions = []Session{{ID: sub, Archive: &Archive{Kind: KindNative, Location: archived + ".zst"}}}
	if err := ArchiveAll(context.Background(), reloaded); err != nil {
		t.Fatal(err)
	}
	if active, _, _ := codexRollouts(main); active != "" {
		t.Fatal("reported root stayed active")
	}
	if reloaded.Status != StatusArchived {
		t.Fatalf("status = %s", reloaded.Status)
	}
}

func TestCodexTurnCompleteRequiresCurrentRoot(t *testing.T) {
	setupState(t)
	f := newFakeCodex(t)
	rec := newRecord(t, t.TempDir())
	notify := func(id, turn string) {
		hook(t, rec, map[string]string{"type": "agent-turn-complete", "thread-id": id, "turn-id": turn})
	}
	check := func(want bool) {
		t.Helper()
		if got, err := CodexTurnComplete(rec); err != nil || got != want {
			t.Fatalf("complete = %t, %v; want %t", got, err, want)
		}
	}
	f.rollout(t, "root", rec.WorkDir, time.Now(), "hello")
	notify("root", "turn-root")
	check(true)
	rec.DispatchedAt = time.Now().Add(3 * time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	notify("root", "turn-root")
	check(false)
	f.appendTurn(t, "root", "next", time.Now())
	f.childRollout(t, "child", rec.WorkDir, time.Now(), `"source":{"subagent":{"thread_spawn":{"parent_thread_id":"root"}}}`, "child-turn", "next")
	notify("child", "child-turn")
	check(false)
	notify("root", "next")
	check(true)
	f.appendTurn(t, "root", "pending", time.Now())
	check(false)
}

func TestPiTaskArchiveRetry(t *testing.T) {
	setupState(t)
	fakePi(t)
	rec, err := Create("pi -p", "/work", "Draft")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(t.Context(), rec, piAdapter{}, "pi", nil); err != nil {
		t.Fatal(err)
	}
	dir := piSessionDir(rec)
	first := writePiSession(t, dir, rec.ExpectedID, "first", "done")
	next, err := NextPiSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	writePiSession(t, dir, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "unrelated", "ignore")
	if err := ArchiveAll(t.Context(), rec); err == nil || !strings.Contains(err.Error(), next) {
		t.Fatalf("missing second session: %v", err)
	}
	if len(rec.Sessions) != 1 || rec.Sessions[0].Archive == nil || rec.SessionsComplete {
		t.Fatalf("partial archive: %+v", rec)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	// Retry from disk with only the second native session available.
	rec, err = Load(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	path := writePiSession(t, dir, next, "second", "done")
	if err := os.WriteFile(path, []byte(`{"type":"session","id":"wrong"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveAll(t.Context(), rec); err == nil || !strings.Contains(err.Error(), "expected "+next) {
		t.Fatalf("mismatched second header: %v", err)
	}
	writePiSession(t, dir, next, "second", "done")
	if err := ArchiveAll(t.Context(), rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.Sessions) != 2 || rec.Sessions[1].ID != next || rec.Sessions[1].Archive == nil {
		t.Fatalf("retry: %+v", rec)
	}
}

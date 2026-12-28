package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestDraftReadyGate(t *testing.T) {
	fakePRPaneForegroundGroup(t)
	const (
		prURL = "https://github.com/owner/repo/pull/104"
		head  = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		base  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	bin := t.TempDir()
	const gh = `#!/bin/sh
case "$1 $2" in
  "api --hostname")
    [ "$TMUXAI_GATE_QUERY_FAIL" != true ] || exit 1
    if [ -n "$TMUXAI_GATE_OUTAGE" ] && mkdir "$TMUXAI_GATE_OUTAGE" 2>/dev/null; then
      echo 'api: connection reset by peer' >&2
      exit 1
    fi
    [ "$7 $8" = '-f url=https://github.com/owner/repo/pull/104' ] || exit 43
    event="$TMUXAI_GATE_QUEUE_EVENT"
    nodes="$TMUXAI_GATE_TIMELINE_NODES"
    queued="$TMUXAI_GATE_QUEUED"
    entry="$TMUXAI_GATE_QUEUE_ENTRY"
    labels="$TMUXAI_GATE_LABELS"
    previous_page="${TMUXAI_GATE_PREVIOUS_PAGE:-false}"
    case "$#" in
      8) ;;
      10)
        [ "$9 ${10}" = '-f queueBefore=previous-page' ] || exit 43
        event="$TMUXAI_GATE_PREVIOUS_EVENT"
        nodes="$TMUXAI_GATE_PREVIOUS_TIMELINE_NODES"
        queued="${TMUXAI_GATE_PREVIOUS_QUEUED:-$queued}"
        entry="${TMUXAI_GATE_PREVIOUS_ENTRY:-$entry}"
        labels="${TMUXAI_GATE_PREVIOUS_LABELS:-$labels}"
        previous_page=false ;;
      *) exit 43 ;;
    esac
    case "$6" in
      *'$label'*|*'applyLabel'*) exit 44;;
      *refUpdateRule*) printf '%s' "$TMUXAI_GATE_RULES"; exit;;
      *'baseRef { target { oid } }'*) ;;
      *) exit 45;;
    esac
    if [ -n "$TMUXAI_GATE_REVISION_DELAY" ]; then
      sleep "$TMUXAI_GATE_REVISION_DELAY"
    fi
    if [ -n "$TMUXAI_GATE_REVISION_MARKER" ]; then
      : > "$TMUXAI_GATE_REVISION_MARKER"
    fi
    if [ "$TMUXAI_GATE_QUERY_PARTIAL" = true ]; then
      printf '%s' '{"data":{"resource":{"number":104,"state":"OPEN"}}}'
      exit 0
    fi
    if [ -z "$nodes" ]; then
      if [ -n "$event" ]; then
        nodes=$(printf '[{"__typename":"%s","id":"%s","label":{"name":"merge-queue"}}]' "$TMUXAI_GATE_QUEUE_EVENT_KIND" "$event")
      else
        nodes='[]'
      fi
    fi
    draft="$TMUXAI_GATE_DRAFT"
    head="$TMUXAI_GATE_HEAD"
    draft_event="$TMUXAI_GATE_DRAFT_EVENT"
    if [ -e "$TMUXAI_GATE_MUTATIONS.ready" ]; then
      draft_event="${TMUXAI_GATE_DRAFT_EVENT_AFTER_READY:-$draft_event}"
      if [ "$TMUXAI_GATE_FAIL_FIRST_READY_READ" != false ] && [ ! -e "$TMUXAI_GATE_MUTATIONS.lost" ]; then
        touch "$TMUXAI_GATE_MUTATIONS.lost"
        if [ "$TMUXAI_GATE_FAIL_FIRST_READY_READ" = partial ]; then
          printf '%s' '{"data":{"resource":{"number":104,"state":"OPEN"}}}'
          exit 0
        fi
        if [ "$TMUXAI_GATE_FAIL_FIRST_READY_READ" = malformed ]; then
          printf '%s' '{"data":'
          exit 0
        fi
        if [ "$TMUXAI_GATE_FAIL_FIRST_READY_READ" = cursor ]; then
          printf '{"data":{"resource":{"number":104,"state":"OPEN","isDraft":false,"isInMergeQueue":false,"headRefOid":"%s","baseRef":{"target":{"oid":"%s"}},"timelineItems":{"nodes":[],"pageInfo":{"hasPreviousPage":true}}}}}' "${TMUXAI_GATE_HEAD_AFTER_READY:-$head}" "$TMUXAI_GATE_BASE"
          exit 0
        fi
        exit 1
      fi
      if [ "$TMUXAI_GATE_DELAY_READY" = true ] && [ ! -e "$TMUXAI_GATE_MUTATIONS.delayed" ]; then
        touch "$TMUXAI_GATE_MUTATIONS.delayed"
      else
        rm "$TMUXAI_GATE_MUTATIONS.ready"
        draft=false
        head="${TMUXAI_GATE_HEAD_AFTER_READY:-$head}"
        TMUXAI_GATE_BASE="${TMUXAI_GATE_BASE_AFTER_READY:-$TMUXAI_GATE_BASE}"
      fi
    fi
    timeline=null
    if [ "$TMUXAI_GATE_MISSING_TIMELINE" != true ]; then
      timeline=$(printf '{"nodes":%s,"pageInfo":{"hasPreviousPage":%s,"startCursor":"previous-page"}}' "$nodes" "$previous_page")
    fi
    draft_transitions=null
    if [ "$TMUXAI_GATE_MISSING_DRAFT_HISTORY" != true ]; then
      if [ "$TMUXAI_GATE_MISSING_DRAFT_ID" = true ]; then
        draft_transitions='{"nodes":[{}]}'
      elif [ -z "$draft_event" ]; then
        draft_transitions='{"nodes":[]}'
      else
        draft_transitions=$(printf '{"nodes":[{"id":"%s"}]}' "$draft_event")
      fi
    fi
    printf '{"data":{"resource":{"number":104,"state":"%s","isDraft":%s,"isInMergeQueue":%s,"mergeQueueEntry":{"id":"%s"},"headRefOid":"%s","baseRef":{"target":{"oid":"%s"}},"labels":{"nodes":%s},"draftTransitions":%s,"timelineItems":%s}}}' "$TMUXAI_GATE_STATE" "$draft" "${queued:-false}" "$entry" "$head" "$TMUXAI_GATE_BASE" "$labels" "$draft_transitions" "$timeline";;
  "pr checks")
    case "$*" in
      *--required*)
        if [ -n "$TMUXAI_GATE_CHECKS_ERROR" ]; then
          printf '%s\n' "$TMUXAI_GATE_CHECKS_ERROR" >&2
          exit 1
        fi
        printf '%s' "$TMUXAI_GATE_REQUIRED";;
      *) printf '%s' "$TMUXAI_GATE_CHECKS";;
    esac;;
  "pr view")
    case "$*" in
      *'--json number,url,headRefName') printf '%s' '{"number":104,"url":"https://github.com/owner/repo/pull/104","headRefName":"fix"}';;
      *'--json number,state,isDraft,labels') printf '%s' '{"number":104,"state":"OPEN","isDraft":true,"labels":[]}';;
      *'--json labels'*) printf '{"labels":%s}' "${TMUXAI_GATE_PR_LABELS:-[]}";;
      *) exit 42;;
    esac;;
  "pr comment")
    [ "$TMUXAI_GATE_COMMENT_FAIL" != true ] || exit 1
    printf '%s\n' "$*" >> "$TMUXAI_GATE_MUTATIONS.comment";;
  "pr ready")
    if [ "$4" = --undo ]; then
      printf '%s\n' "$3" >> "$TMUXAI_GATE_MUTATIONS.undo"
    else
      [ "$TMUXAI_GATE_READY_FAIL" != true ] || exit 1
      printf '%s\n' "$3" >> "$TMUXAI_GATE_MUTATIONS"
      touch "$TMUXAI_GATE_MUTATIONS.ready"
      if [ "$TMUXAI_GATE_CANCEL_READY" = true ]; then
        exec sleep 15
      fi
      [ "$TMUXAI_GATE_LOST_READY_RESPONSE" != true ] || exit 1
    fi;;
  *) exit 42;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Pane PID 401 is a fixture: its exec image lives under a private proc root.
	procRoot := t.TempDir()
	setPIDImage := func(pid, image string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(procRoot, pid), 0o700); err != nil {
			t.Fatal(err)
		}
		fields := make([]string, 50)
		for i := range fields {
			fields[i] = "0"
		}
		fields[25] = image
		stat := pid + " (claude) S " + strings.Join(fields, " ")
		for name, content := range map[string]string{"auxv": "auxv-" + image, "stat": stat} {
			if err := os.WriteFile(filepath.Join(procRoot, pid, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	setExecImage := func(image string) { setPIDImage("401", image) }
	setExecImage("1000")
	setPIDImage("403", "1000")
	previousProcRoot := draftProcRoot
	draftProcRoot = procRoot
	t.Cleanup(func() { draftProcRoot = previousProcRoot })
	ctx := context.Background()
	candidate := draftReadyCandidate{PR: 104, Head: head, Base: base}
	seed := func(t *testing.T) (*draftReadyGate, *genericPRTask, string) {
		t.Helper()
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("TMUXAI_GATE_STATE", "OPEN")
		t.Setenv("TMUXAI_GATE_QUERY_FAIL", "false")
		t.Setenv("TMUXAI_GATE_QUERY_PARTIAL", "false")
		t.Setenv("TMUXAI_GATE_READY_FAIL", "false")
		t.Setenv("TMUXAI_GATE_HEAD_AFTER_READY", "")
		t.Setenv("TMUXAI_GATE_FAIL_FIRST_READY_READ", "false")
		t.Setenv("TMUXAI_GATE_CANCEL_READY", "false")
		t.Setenv("TMUXAI_GATE_DELAY_READY", "false")
		t.Setenv("TMUXAI_GATE_LOST_READY_RESPONSE", "false")
		t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "")
		t.Setenv("TMUXAI_GATE_DRAFT_EVENT_AFTER_READY", "")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "default-native-entry")
		t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "false")
		t.Setenv("TMUXAI_GATE_PREVIOUS_QUEUED", "")
		t.Setenv("TMUXAI_GATE_PREVIOUS_ENTRY", "")
		t.Setenv("TMUXAI_GATE_PREVIOUS_LABELS", "")
		t.Setenv("TMUXAI_GATE_MISSING_TIMELINE", "false")
		t.Setenv("TMUXAI_GATE_MISSING_DRAFT_HISTORY", "false")
		t.Setenv("TMUXAI_GATE_MISSING_DRAFT_ID", "false")
		t.Setenv("TMUXAI_GATE_PREVIOUS_EVENT", "")
		t.Setenv("TMUXAI_GATE_PREVIOUS_TIMELINE_NODES", "")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", "")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT_KIND", "AddedToMergeQueueEvent")
		t.Setenv("TMUXAI_GATE_LABELS", "[]")
		t.Setenv("TMUXAI_GATE_DRAFT", "true")
		t.Setenv("TMUXAI_GATE_HEAD", head)
		t.Setenv("TMUXAI_GATE_BASE", base)
		t.Setenv("TMUXAI_GATE_QUEUED", "false")
		t.Setenv("TMUXAI_GATE_REQUIRED", `[{"Name":"test","Bucket":"pass"}]`)
		t.Setenv("TMUXAI_GATE_CHECKS_ERROR", "")
		t.Setenv("TMUXAI_GATE_RULES", `{"data":{"resource":{"baseRef":{"rules":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`)
		t.Setenv("TMUXAI_GATE_CHECKS", `[{"Name":"repo verification","Workflow":"CI","Bucket":"pass"}]`)
		log := filepath.Join(t.TempDir(), "ready-mutations")
		t.Setenv("TMUXAI_GATE_MUTATIONS", log)
		gate, err := newDraftReadyGate(prURL, 104)
		if err != nil {
			t.Fatal(err)
		}
		task := &genericPRTask{dir: t.TempDir(), phase: prDraft, number: 104, pane: "%33"}
		if err := os.WriteFile(filepath.Join(task.dir, readyCandidateFile),
			[]byte(fmt.Sprintf(`{"pr":104,"head_sha":%q,"base_sha":%q}`, head, base)), 0o600); err != nil {
			t.Fatal(err)
		}
		return gate, task, log
	}
	t.Run("a Draft task without CI delivery needs no procfs", func(t *testing.T) {
		gate, task, _ := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(procRoot); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { setPIDImage("401", "1000"); setPIDImage("403", "1000") })
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n$42\n401"
		save, _, err := gate.prepareDraftTaskReceipt(ctx, ex, task, &managedPRAgents{executor: ex}, nil)
		if err != nil {
			t.Fatalf("a task with no CI handoff was refused without procfs: %v", err)
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(task.resumeReceipt)
		if err != nil || strings.Contains(string(data), "auxv") || !strings.Contains(string(data), `"Process":""`) {
			t.Fatalf("receipt without CI must carry no process identity: %s, %v", data, err)
		}
		// Leave space for the original receipt but not the new metadata.
		var receipt draftTaskReceipt
		if err := json.Unmarshal(data, &receipt); err != nil {
			t.Fatal(err)
		}
		receipt.Dispatch = nil
		plain, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		longPath := strings.Repeat("x", maxReportSize-len(plain)-10)
		save, _, err = gate.prepareDraftTaskReceipt(ctx, ex, task, &managedPRAgents{checkout: longPath, draftModel: "test-model"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		if data, err := readGenericPRReport(task.resumeReceipt); err != nil || !bytes.Contains(data, []byte(longPath)) || task.dispatch.Model != "test-model" {
			t.Fatalf("optional metadata broke a long receipt: %v", err)
		}
		// Automatic CI delivery still needs the identity, so it must refuse.
		if _, _, err := gate.prepareDraftTaskReceipt(ctx, ex, task, &managedPRAgents{executor: ex, draftCI: &prDraftCI{dir: t.TempDir()}}, nil); err == nil {
			t.Fatal("a CI handoff was accepted without an agent process identity")
		}
	})
	t.Run("a Draft observation requires approval before dispatch", func(t *testing.T) {
		seed(t)
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_DRAFT", "false")
		options := prLoopOptions{GenericPrompts: true, StablePolls: 2, PollInterval: time.Millisecond}
		var out bytes.Buffer
		err := runPRBatch(ctx, options, []int{104}, nil, &out)
		if err == nil || !strings.Contains(err.Error(), "without an accepted Draft candidate") || strings.Contains(out.String(), "merged; stopped") {
			t.Fatalf("unreviewed merge was not rejected: %v\n%s", err, &out)
		}
	})
	acceptTask := func(t *testing.T, gate *draftReadyGate, task *genericPRTask) {
		t.Helper()
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		ok, err := gate.accept(ctx, task, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			approved := true
			return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: "approved"}, nil
		}, &bytes.Buffer{})
		if !ok || err != nil {
			t.Fatalf("accept = %v, err = %v", ok, err)
		}
		task.readyAccepted = true
		t.Setenv("TMUXAI_GATE_DRAFT", "false")
	}
	accepted := func(t *testing.T) *draftReadyGate {
		t.Helper()
		gate, task, _ := seed(t)
		acceptTask(t, gate, task)
		return gate
	}
	t.Run("prestarted observe bounds pane target resolution", func(t *testing.T) {
		gate, _, _ := seed(t)
		bin := t.TempDir()
		marker := filepath.Join(bin, "probe")
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("TMUXAI_TEST_PROBE", marker)
		const shim = `#!/bin/sh
printf '%s\n' "$5" > "$TMUXAI_TEST_PROBE"
exec sleep 3
`
		if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(shim), 0o700); err != nil {
			t.Fatal(err)
		}
		options := testPRLoopOptions()
		options.GenericPrompts = true
		options.Observe = true
		options.StablePolls = 1
		options.TaskReceiptTimeout = 250 * time.Millisecond
		options.DraftPane, options.ReadyPane = "%137", "%138"
		started := time.Now()
		err := runPRBatch(ctx, options, []int{gate.number}, nil, io.Discard)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
			t.Fatalf("observe deadline did not stop target resolution after %s: %v", time.Since(started), err)
		}
		if data, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(data)) != "#{pane_id}" {
			t.Fatalf("expected a pane lookup without sending input: %q, %v", data, err)
		}
	})
	t.Run("observe bounds its pane identity probes before and after a receipt", func(t *testing.T) {
		for _, phase := range []string{"before", "after"} {
			t.Run(phase, func(t *testing.T) {
				gate, _, _ := seed(t)
				t.Setenv("TMPDIR", t.TempDir())
				if err := gate.beginDraft(); err != nil {
					t.Fatal(err)
				}
				task, err := newGenericPRTask(gate.number, prDraft, prURL)
				if err != nil {
					t.Fatal(err)
				}
				task.pane = "%33"
				ex := tmux.NewFakeExecutor()
				ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n$42\n401\n"
				save, _, err := gate.prepareDraftTaskReceipt(ctx, ex, task, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := save(); err != nil {
					t.Fatal(err)
				}
				publishTestDraftTask(t, task)
				bin := t.TempDir()
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("TMUXAI_TEST_PHASE", phase)
				t.Setenv("TMUXAI_TEST_TASK", task.dir)
				const shim = `#!/bin/sh
case "$5" in
  *socket_path*)
    if [ "$TMUXAI_TEST_PHASE" = after ] && [ ! -e "$TMUXAI_TEST_TASK/received" ]; then
      printf '/tmp/tmux/socket\n$42\n401\n'; exit 0
    fi
    : > "$TMUXAI_TEST_TASK/stalled"
    exec sleep 3 ;;
  *pane_current_command*)
    mkdir "$TMUXAI_TEST_TASK/received"
    printf '0|0||claude\n' ;;
  *) exit 1 ;;
esac
`
				if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(shim), 0o700); err != nil {
					t.Fatal(err)
				}
				options := testPRLoopOptions()
				options.PollInterval = time.Millisecond
				options.TaskReceiptTimeout = 350 * time.Millisecond
				started := time.Now()
				if _, err := gate.resumeDraftTask(ctx, tmux.NewExecutor(), task.pane, nil, options, io.Discard); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
					t.Fatalf("observe deadline did not stop the stalled probe after %s: %v", time.Since(started), err)
				}
				if _, err := os.Stat(filepath.Join(task.dir, "stalled")); err != nil {
					t.Fatalf("target identity probe did not run: %v", err)
				}
				if _, err := os.Stat(task.resumeReceipt); err != nil {
					t.Fatalf("observe dropped the handoff after a timeout: %v", err)
				}
			})
		}
	})
	t.Run("observe cannot resume a rejected first Draft submission", func(t *testing.T) {
		gate, _, _ := seed(t)
		t.Setenv("TMPDIR", t.TempDir())
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		task, err := newGenericPRTask(gate.number, prDraft, prURL)
		if err != nil {
			t.Fatal(err)
		}
		task.pane = "%33"
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n$42\n401"
		save, rollback, err := gate.prepareDraftTaskReceipt(ctx, ex, task, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
		rejected := exec.Command("sh", "-c", "exit 1").Run()
		enterRejected := false
		ex.ExecHook = func(args []string) (string, bool, error) {
			if enterRejected {
				t.Fatalf("queried tmux after definitive rejection and before rollback: %v", args)
			}
			if args[0] == "if-shell" {
				enterRejected = true
				return "", true, rejected
			}
			return "", false, nil
		}
		if err := task.send(ctx, ex, task.pane, "draft", testPRLoopOptions(), io.Discard, save); !errors.Is(err, errPRSubmitRejected) {
			t.Fatalf("tmux did not reject the submission: %v", err)
		}
		ex.ExecHook = nil
		if restored, err := rollback(nil); err != nil || restored {
			t.Fatalf("roll back the first unsent task: restored=%v, err=%v", restored, err)
		}
		if task.canResumeDraftAfter(ctx, errPRPromptDelivery) {
			t.Fatal("unsent task can still be resumed")
		}
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, nil, testPRLoopOptions(), io.Discard); err == nil || !strings.Contains(err.Error(), "no resumable Draft task") {
			t.Fatalf("observe tried to resume the rejected task: %v", err)
		}
	})
	t.Run("a rejected replacement preserves a previous task with a pending receipt", func(t *testing.T) {
		gate, _, _ := seed(t)
		t.Setenv("TMPDIR", t.TempDir())
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n$42\n401"
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
		newDraftTask := func() *genericPRTask {
			t.Helper()
			task, err := newGenericPRTask(gate.number, prDraft, prURL)
			if err != nil {
				t.Fatal(err)
			}
			task.pane = "%33"
			return task
		}
		previous := newDraftTask()
		save, _, err := gate.prepareDraftTaskReceipt(ctx, ex, previous, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		publishTestDraftTask(t, previous)
		next := newDraftTask()
		save, rollback, err := gate.prepareDraftTaskReceipt(ctx, ex, next, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rejected := exec.Command("sh", "-c", "exit 1").Run()
		ex.ExecHook = func(args []string) (string, bool, error) {
			if args[0] == "if-shell" {
				return "", true, rejected
			}
			return "", false, nil
		}
		if err := next.send(ctx, ex, next.pane, "replacement", testPRLoopOptions(), io.Discard, save); !errors.Is(err, errPRSubmitRejected) {
			t.Fatalf("tmux did not reject the replacement: %v", err)
		}
		if restored, err := rollback(previous); err != nil || !restored {
			t.Fatalf("roll back to the previous pending task: restored=%v, err=%v", restored, err)
		}
		if err := os.Mkdir(filepath.Join(previous.dir, "received"), 0o700); err != nil {
			t.Fatal(err)
		}
		resumed, err := gate.resumeDraftTask(ctx, ex, previous.pane, nil, testPRLoopOptions(), io.Discard)
		if err != nil || resumed.dir != previous.dir {
			t.Fatalf("observe lost the previous task after its receipt arrived: %v", err)
		}
	})
	t.Run("a rejected replacement for a new Draft assignment does not offer the superseded task", func(t *testing.T) {
		gate, _, _ := seed(t)
		t.Setenv("TMPDIR", t.TempDir())
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n$42\n401"
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
		newDraftTask := func() *genericPRTask {
			t.Helper()
			task, err := newGenericPRTask(gate.number, prDraft, prURL)
			if err != nil {
				t.Fatal(err)
			}
			task.pane = "%33"
			return task
		}
		previous := newDraftTask()
		save, _, err := gate.prepareDraftTaskReceipt(ctx, ex, previous, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		publishTestDraftTask(t, previous)
		if err := os.Mkdir(filepath.Join(previous.dir, "received"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "different-draft-assignment")
		next := newDraftTask()
		save, rollback, err := gate.prepareDraftTaskReceipt(ctx, ex, next, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rejected := exec.Command("sh", "-c", "exit 1").Run()
		ex.ExecHook = func(args []string) (string, bool, error) {
			if args[0] == "if-shell" {
				return "", true, rejected
			}
			return "", false, nil
		}
		if err := next.send(ctx, ex, next.pane, "new assignment", testPRLoopOptions(), io.Discard, save); !errors.Is(err, errPRSubmitRejected) {
			t.Fatalf("tmux did not reject the replacement: %v", err)
		}
		if kept, err := rollback(previous); err != nil || kept {
			t.Fatalf("roll back the new assignment: kept=%v, err=%v", kept, err)
		}
		if previous.canResumeDraftAfter(ctx, errPRPromptDelivery) || next.canResumeDraftAfter(ctx, errPRPromptDelivery) {
			t.Fatal("rejected replacement still offers a Draft task for --observe")
		}
		if _, err := gate.resumeDraftTask(ctx, ex, previous.pane, nil, testPRLoopOptions(), io.Discard); err == nil || !strings.Contains(err.Error(), "no resumable Draft task") {
			t.Fatalf("observe found a Draft handoff after rollback: %v", err)
		}
	})
	t.Run("observe retires a pending Draft task whose agent exited before restarting in the same pane", func(t *testing.T) {
		gate, _, _ := seed(t)
		t.Setenv("TMPDIR", t.TempDir())
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		task, err := newGenericPRTask(gate.number, prDraft, prURL)
		if err != nil {
			t.Fatal(err)
		}
		task.pane = "%33"
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n$42\n401"
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
		ciDir, err := os.MkdirTemp("", "tmux-ai-pr-ci-")
		if err != nil {
			t.Fatal(err)
		}
		agents := &managedPRAgents{executor: ex, options: prLoopOptions{WaitDraftCI: true}, out: io.Discard,
			checkout: t.TempDir(), session: "$42", panes: map[prPhase]string{prDraft: task.pane},
			draftCI: &prDraftCI{dir: ciDir}}
		save, _, err := gate.prepareDraftTaskReceipt(ctx, ex, task, agents, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		publishTestDraftTask(t, task)
		options := testPRLoopOptions()
		options.PollInterval = time.Millisecond
		options.TaskReceiptTimeout = 20 * time.Millisecond
		observed := &managedPRAgents{options: agents.options}
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, options, io.Discard); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("observe did not time out waiting for the receipt: %v", err)
		}
		// The agent exits to its shell; the pane and its shell PID stay the same.
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||bash"
		options.TaskReceiptTimeout = 5 * time.Second
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, options, io.Discard); !errors.Is(err, errTaskAgentExited) ||
			!strings.Contains(err.Error(), "handoff was retired") {
			t.Fatalf("observe did not report the agent exit: %v", err)
		}
		if observed.draftCI != nil || observed.activePane != "" {
			t.Fatal("observe adopted the managed state of an unreceived task")
		}
		for _, path := range []string{filepath.Join(gate.dir, "active-draft.json"), task.dir, ciDir} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("unreceived Draft task left %s: %v", path, err)
			}
		}
		// A replacement agent in the same shell never read the retired task.
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, options, io.Discard); err == nil || !strings.Contains(err.Error(), "no resumable Draft task") {
			t.Fatalf("observe waited on a task the restarted agent never received: %v", err)
		}
	})
	t.Run("observe retires a pending Draft task that was never published", func(t *testing.T) {
		gate, _, _ := seed(t)
		t.Setenv("TMPDIR", t.TempDir())
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		task, err := newGenericPRTask(gate.number, prDraft, prURL)
		if err != nil {
			t.Fatal(err)
		}
		task.pane = "%33"
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n$42\n401"
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
		save, _, err := gate.prepareDraftTaskReceipt(ctx, ex, task, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		// The runner stopped after Enter but before the foreground sample that
		// publishes the task, so only the staged task exists.
		if err := os.WriteFile(filepath.Join(task.dir, draftTaskStagedPrompt), []byte("Draft task\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		observed := &managedPRAgents{}
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, testPRLoopOptions(), io.Discard); err == nil ||
			!strings.Contains(err.Error(), "never published") {
			t.Fatalf("observe waited for an unpublished task: %v", err)
		}
		if observed.activePane != "" {
			t.Fatal("observe adopted the managed state of an unpublished task")
		}
		for _, path := range []string{filepath.Join(gate.dir, "active-draft.json"), task.dir} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("unpublished Draft task left %s: %v", path, err)
			}
		}
	})
	t.Run("observe resumes the delivered Draft handoff from its saved pane", func(t *testing.T) {
		gate, source, _ := seed(t)
		t.Setenv("TMPDIR", t.TempDir())
		task, err := newGenericPRTask(gate.number, prDraft, prURL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { task.cleanup(io.Discard) })
		task.pane = "%33"
		// Recreate a receipt issued before runner-owned candidates.
		task.boundCandidate = false
		data, err := os.ReadFile(filepath.Join(source.dir, readyCandidateFile))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(task.dir, readyCandidateFile), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
		const identityCommand = "display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"
		ex.ExecResult[identityCommand] = "/tmp/tmux/socket\n$42\n401"
		sessionTarget, err := prSessionIdentity(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		ex.ExecResult["list-sessions -F "+prSessionFormat] = "$42\t" + sessionTarget.name + "\t" + sessionTarget.hash
		ex.ExecResult["list-panes -s -t $42 -F #{session_id} #{pane_id}"] = "$42 %33"
		ciDir, err := os.MkdirTemp("", "tmux-ai-pr-ci-")
		if err != nil {
			t.Fatal(err)
		}
		ciFile := filepath.Join(ciDir, "handoff.json")
		if err := os.WriteFile(ciFile, []byte("saved CI handoff"), 0o600); err != nil {
			t.Fatal(err)
		}
		// The pane PID is 401. A fake ps reports the foreground group from a file.
		psDir := t.TempDir()
		groupFile := filepath.Join(psDir, "group")
		setForeground := func(group string) {
			if err := os.WriteFile(groupFile, []byte(group), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		setForeground("401")
		processFile := filepath.Join(psDir, "process")
		setProcess := func(process string) {
			if err := os.WriteFile(processFile, []byte(process), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		setProcess("Mon Dec 9 10:00:00 2026 claude --resume")
		fakePS := "#!/bin/sh\ncase \"$*\" in *tpgid*) cat \"" + groupFile + "\" || exit 1;; *) cat \"" + processFile + "\" || exit 1;; esac\n"
		if err := os.WriteFile(filepath.Join(psDir, "ps"), []byte(fakePS), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", psDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		agents := &managedPRAgents{executor: ex, options: prLoopOptions{WaitDraftCI: true}, out: io.Discard,
			draftModel: "original", issueDispatch: &issueDispatch{Number: 12, Model: "author", Skills: reportSkills(t, t.TempDir(), `["issue-test"]`)},
			checkout: t.TempDir(), session: "$42", panes: map[prPhase]string{prDraft: task.pane}, checkoutSequence: 3,
			draftCI: &prDraftCI{dir: ciDir}}
		t.Cleanup(agents.clearDraftCI)
		saveReceipt, _, err := gate.prepareDraftTaskReceipt(ctx, ex, task, agents, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := saveReceipt(); err != nil {
			t.Fatal(err)
		}
		publishTestDraftTask(t, task)
		t.Run("acknowledged task survives network loss and cancellation", func(t *testing.T) {
			path := filepath.Join(task.dir, "received")
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(path)
			observed := &managedPRAgents{executor: ex, options: agents.options}
			opts := testPRLoopOptions()
			var out bytes.Buffer
			t.Setenv("TMUXAI_GATE_OUTAGE", filepath.Join(t.TempDir(), "once"))
			wait, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			if _, err := gate.resumeDraftTask(wait, ex, task.pane, observed, opts, &out); !errors.Is(err, context.DeadlineExceeded) || observed.activePane != "" || !strings.Contains(out.String(), "retrying") {
				t.Fatalf("canceled recovery: %v %s", err, &out)
			}
			t.Setenv("TMUXAI_GATE_OUTAGE", filepath.Join(t.TempDir(), "once"))
			opts.PollInterval = time.Millisecond
			resumed, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, opts, &out)
			if err != nil || resumed.dir != task.dir || strings.Count(out.String(), "retrying") != 2 || len(ex.SendKeysCalls)+len(ex.SendLinesCalls)+len(ex.NewWindowCalls) != 0 {
				t.Fatalf("recovery after outage: %v %s", err, &out)
			}
		})
		t.Run("acknowledged task with a replacement under the same PID", func(t *testing.T) {
			path := filepath.Join(task.dir, "received")
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(path)
			setProcess("Mon Dec 9 10:05:00 2026 other-agent")
			defer setProcess("Mon Dec 9 10:00:00 2026 claude --resume")
			observed := &managedPRAgents{executor: ex, options: agents.options}
			_, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, testPRLoopOptions(), io.Discard)
			if err == nil || !strings.Contains(err.Error(), "different process") || observed.activePane != "" || observed.draftCI != nil {
				t.Fatalf("adopted replacement agent: %v", err)
			}
		})
		t.Run("acknowledgment survives a slower GitHub revision check", func(t *testing.T) {
			receiptPath := filepath.Join(task.dir, "received")
			if err := os.Mkdir(receiptPath, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Remove(receiptPath); err != nil {
					t.Error(err)
				}
			})
			t.Setenv("TMUXAI_GATE_REVISION_DELAY", "0.5")
			opts := testPRLoopOptions()
			opts.TaskReceiptTimeout = 200 * time.Millisecond
			checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			observed := &managedPRAgents{executor: ex, options: agents.options}
			resumed, err := gate.resumeDraftTask(checkCtx, ex, task.pane, observed, opts, io.Discard)
			if err != nil || resumed.dir != task.dir || observed.draftCI == nil || observed.draftCI.dir != ciDir {
				t.Fatalf("could not resume acknowledged Draft after GitHub verification: %v", err)
			}
			if d := resumed.dispatch; d == nil || d.Head != head || d.Base != base || d.Started == "" || d.Model != "original" || d.Issue == nil || d.Issue.Model != "author" || observed.draftModel != d.Model {
				t.Fatalf("lost dispatch on resume: %+v", d)
			}
		})
		t.Run("acknowledged handoff replaced during verification", func(t *testing.T) {
			receiptPath := filepath.Join(task.dir, "received")
			if err := os.Mkdir(receiptPath, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Remove(receiptPath); err != nil {
					t.Error(err)
				}
			})
			replacement, err := newGenericPRTask(gate.number, prDraft, prURL)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { replacement.cleanup(io.Discard) })
			replacement.pane = task.pane
			saveReplacement, _, err := gate.prepareDraftTaskReceipt(ctx, ex, replacement, agents, nil)
			if err != nil {
				t.Fatal(err)
			}
			ex.ExecHook = func(args []string) (string, bool, error) {
				if strings.Join(args, " ") == identityCommand {
					ex.ExecHook = nil
					return ex.ExecResult[identityCommand], true, saveReplacement()
				}
				return "", false, nil
			}
			defer func() { ex.ExecHook = nil }()
			observed := &managedPRAgents{options: agents.options}
			if _, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, testPRLoopOptions(), io.Discard); err == nil ||
				!strings.Contains(err.Error(), "saved Draft handoff changed during verification") {
				t.Fatalf("observe accepted a superseded acknowledgment: %v", err)
			}
			if observed.draftCI != nil || observed.activePane != "" {
				t.Fatal("observe adopted superseded managed state")
			}
		})
		if err := saveReceipt(); err != nil {
			t.Fatal(err)
		}
		publishTestDraftTask(t, task)
		// A runner stopped while the agent had not yet read the task. --observe
		// keeps waiting on the original pane instead of resending it.
		pendingOptions := testPRLoopOptions()
		pendingOptions.PollInterval = time.Millisecond
		pendingOptions.TaskReceiptTimeout = 150 * time.Millisecond
		pendingAgents := &managedPRAgents{options: agents.options}
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "1|0|copy-mode|claude"
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, pendingAgents, pendingOptions, io.Discard); err == nil ||
			!errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "rerun with --observe to keep waiting") {
			t.Fatalf("observe did not wait for a pending receipt in copy mode: %v", err)
		}
		if pendingAgents.draftCI != nil || pendingAgents.activePane != "" {
			t.Fatal("an unconfirmed resume adopted the saved managed state")
		}
		if _, err := os.Stat(filepath.Join(gate.dir, "active-draft.json")); err != nil {
			t.Fatalf("an unconfirmed resume dropped the saved Draft task: %v", err)
		}
		if _, err := os.Stat(ciFile); err != nil {
			t.Fatalf("an unconfirmed resume dropped the CI handoff: %v", err)
		}
		pendingOptions.TaskReceiptTimeout = 5 * time.Second
		t.Run("pane respawned during final GitHub verification", func(t *testing.T) {
			receiptPath := filepath.Join(task.dir, "received")
			t.Cleanup(func() {
				if err := os.Remove(receiptPath); err != nil {
					t.Error(err)
				}
			})
			marker := filepath.Join(t.TempDir(), "github-read")
			paneChecks := 0
			ex.ExecHook = func(args []string) (string, bool, error) {
				switch strings.Join(args, " ") {
				case "display-message -p -t %33 " + paneStateFormat:
					if err := os.Mkdir(receiptPath, 0o700); err != nil {
						t.Fatal(err)
					}
				case identityCommand:
					paneChecks++
					if paneChecks == 2 {
						t.Setenv("TMUXAI_GATE_REVISION_MARKER", marker)
					}
					if _, err := os.Stat(marker); err == nil {
						return "/tmp/tmux/socket\n$42\n402", true, nil
					}
				}
				return "", false, nil
			}
			defer func() { ex.ExecHook = nil }()
			observed := &managedPRAgents{options: agents.options}
			if _, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, pendingOptions, io.Discard); err == nil ||
				!strings.Contains(err.Error(), "Draft pane %33 changed") {
				t.Fatalf("observe adopted a handoff after the pane respawned: %v", err)
			}
			if observed.draftCI != nil || observed.activePane != "" {
				t.Fatal("observe adopted CI state from the original pane")
			}
		})
		for _, changeDuring := range []string{"receipt", "identity"} {
			paneChecks := 0
			ex.ExecHook = func(args []string) (string, bool, error) {
				switch strings.Join(args, " ") {
				case "display-message -p -t %33 " + paneStateFormat:
					if changeDuring == "receipt" {
						t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "different-draft-assignment")
					}
					if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
						t.Fatal(err)
					}
				case identityCommand:
					if paneChecks++; paneChecks == 2 && changeDuring == "identity" {
						t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "different-draft-assignment")
					}
				}
				return "", false, nil
			}
			if _, err := gate.resumeDraftTask(ctx, ex, task.pane, pendingAgents, pendingOptions, io.Discard); err == nil || !strings.Contains(err.Error(), "new Draft assignment") {
				t.Fatalf("observe accepted a receipt for a Draft superseded during %s: %v", changeDuring, err)
			}
			if pendingAgents.draftCI != nil || pendingAgents.activePane != "" {
				t.Fatal("late receipt from a superseded Draft adopted the old CI state")
			}
			if err := os.Remove(filepath.Join(task.dir, "received")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "")
		}
		t.Run("assignment changed after the final pane check is refused at Ready", func(t *testing.T) {
			// The last pane check passes after GitHub confirmed the assignment, so
			// both held together. A later change is caught before Ready.
			receiptPath := filepath.Join(task.dir, "received")
			t.Cleanup(func() {
				if err := os.Remove(receiptPath); err != nil {
					t.Error(err)
				}
			})
			paneChecks := 0
			ex.ExecHook = func(args []string) (string, bool, error) {
				switch strings.Join(args, " ") {
				case "display-message -p -t %33 " + paneStateFormat:
					if err := os.Mkdir(receiptPath, 0o700); err != nil {
						t.Fatal(err)
					}
				case identityCommand:
					if paneChecks++; paneChecks == 3 {
						t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "different-draft-assignment")
					}
				}
				return "", false, nil
			}
			defer func() { ex.ExecHook = nil }()
			observed := &managedPRAgents{executor: ex, options: agents.options}
			resumed, err := gate.resumeDraftTask(ctx, ex, task.pane, observed, pendingOptions, io.Discard)
			if err != nil || paneChecks != 3 {
				t.Fatalf("resume did not finish its final pane check: checks=%d, err=%v", paneChecks, err)
			}
			review := func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
				t.Fatal("a report from an earlier assignment reached independent review")
				return draftReadyReview{}, nil
			}
			if accepted, err := gate.accept(ctx, resumed, review, io.Discard); accepted || err == nil || !strings.Contains(err.Error(), "earlier assignment") {
				t.Fatalf("Ready accepted a report from an earlier assignment: accepted=%v, err=%v", accepted, err)
			}
		})
		polls := 0
		ex.ExecHook = func(args []string) (string, bool, error) {
			if strings.Join(args, " ") == "display-message -p -t %33 "+paneStateFormat {
				if polls++; polls == 3 {
					if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
						t.Fatal(err)
					}
				}
			}
			return "", false, nil
		}
		var resumeOut bytes.Buffer
		lateAgents := &managedPRAgents{executor: ex, options: agents.options}
		late, err := gate.resumeDraftTask(ctx, ex, task.pane, lateAgents, pendingOptions, &resumeOut)
		ex.ExecHook = nil
		ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
		if err != nil || late.dir != task.dir || lateAgents.draftCI == nil || lateAgents.draftCI.dir != ciDir || lateAgents.checkoutSequence != 3 ||
			!strings.Contains(resumeOut.String(), "has no receipt yet") || len(ex.SendLinesCalls) != 0 {
			t.Fatalf("observe did not accept the late receipt: %v\n%s", err, &resumeOut)
		}
		next, err := newGenericPRTask(gate.number, prDraft, prURL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { next.cleanup(io.Discard) })
		result := &prDraftCIHandoff{Head: head, Base: base}
		t.Setenv("TMUXAI_GATE_QUERY_FAIL", "true")
		if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, pendingOptions.receiptTimeout()); err == nil || !task.canResumeDraftAfter(ctx, err) {
			t.Fatalf("transient CI verification failure must preserve the active task: %v", err)
		}
		t.Setenv("TMUXAI_GATE_QUERY_FAIL", "false")
		if _, err := os.Stat(ciFile); err != nil {
			t.Fatalf("CI handoff was lost after a verification failure: %v", err)
		}
		if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, pendingOptions.receiptTimeout()); err != nil {
			t.Fatalf("could not verify the same CI task after recovery: %v", err)
		}
		if err := gate.verifyDraftCIResult(ctx, ex, late, filepath.Join(ciDir, "replacement"), result, pendingOptions.receiptTimeout()); err == nil {
			t.Fatal("accepted a CI result from a different task directory")
		}
		t.Run("CI result needs the recorded agent in its pane", func(t *testing.T) {
			defer func() { ex.ExecHook = nil }()
			timeout := pendingOptions.receiptTimeout()
			ex.ExecHook = func(args []string) (string, bool, error) {
				if strings.Join(args, " ") == identityCommand {
					return "", true, errors.New("tmux is temporarily unreachable")
				}
				return "", false, nil
			}
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); err == nil || !late.canResumeDraftAfter(ctx, err) {
				t.Fatalf("a tmux query failure must keep the Draft handoff resumable: %v", err)
			}
			ex.ExecHook = func(args []string) (string, bool, error) {
				if strings.Join(args, " ") == identityCommand {
					return "/tmp/tmux/socket\n$42\n999", true, nil
				}
				return "", false, nil
			}
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); err == nil || late.canResumeDraftAfter(ctx, err) {
				t.Fatalf("published a CI result into a replaced pane, or kept it resumable: %v", err)
			}
			ex.ExecHook = func(args []string) (string, bool, error) {
				if strings.Join(args, " ") == "display-message -p -t %33 "+paneStateFormat {
					return "", true, errors.New("tmux is temporarily unreachable")
				}
				return "", false, nil
			}
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); err == nil || !errors.Is(err, errDraftPaneUnverified) || !late.canResumeDraftAfter(ctx, err) {
				t.Fatalf("a foreground query failure must keep the Draft handoff resumable: %v", err)
			}
			// A launch shell keeps the pane PID but runs a replacement process in
			// its own foreground group; it must not receive this task's result.
			ex.ExecHook = nil
			setForeground("777")
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); !errors.Is(err, errPRCIIndirectAgent) || late.canResumeDraftAfter(ctx, err) {
				t.Fatalf("published a CI result to a replacement under the launch shell, or kept it resumable: %v", err)
			}
			if err := os.Remove(groupFile); err != nil {
				t.Fatal(err)
			}
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); !errors.Is(err, errDraftPaneUnverified) || !late.canResumeDraftAfter(ctx, err) {
				t.Fatalf("a ps failure must keep the Draft handoff resumable: %v", err)
			}
			setForeground("401")
			// A replacement that appears while GitHub is being read is caught by
			// the agent check that follows the read.
			identityCalls := 0
			ex.ExecHook = func(args []string) (string, bool, error) {
				if strings.Join(args, " ") == identityCommand {
					// The first check passes; the replacement appears before the
					// second one, which follows the GitHub read.
					if identityCalls++; identityCalls == 2 {
						setExecImage("3000")
					}
				}
				return "", false, nil
			}
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); err == nil || !strings.Contains(err.Error(), "different process") || identityCalls < 2 {
				t.Fatalf("published a CI result to an agent replaced during the GitHub read: calls=%d, %v", identityCalls, err)
			}
			setExecImage("1000")
			ex.ExecHook = nil
			// Same PID, group, start time and arguments, but a new program image.
			setExecImage("2000")
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); err == nil || late.canResumeDraftAfter(ctx, err) || !strings.Contains(err.Error(), "different process") {
				t.Fatalf("published a CI result to a same-command exec replacement: %v", err)
			}
			// Without /proc the image cannot be checked: fail closed, stay resumable.
			if err := os.RemoveAll(filepath.Join(procRoot, "401")); err != nil {
				t.Fatal(err)
			}
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); !errors.Is(err, errDraftPaneUnverified) || !late.canResumeDraftAfter(ctx, err) {
				t.Fatalf("an unreadable exec image must not publish the CI result: %v", err)
			}
			setExecImage("1000")
			// The pane PID and foreground group survive an exec; the process does not.
			setProcess("Mon Dec 9 10:05:00 2026 other-agent")
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); err == nil || late.canResumeDraftAfter(ctx, err) || !strings.Contains(err.Error(), "different process") {
				t.Fatalf("published a CI result to a process that replaced the agent under the same PID: %v", err)
			}
			setProcess("Mon Dec 9 10:00:00 2026 claude --resume")
			ex.ExecHook = func(args []string) (string, bool, error) {
				if strings.Join(args, " ") == identityCommand {
					t.Setenv("TMUXAI_GATE_HEAD", strings.Repeat("f", 40))
				}
				return "", false, nil
			}
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); !errors.Is(err, errDraftCIRevisionChanged) {
				t.Fatalf("published CI results after HEAD moved during the pane check: %v", err)
			}
			t.Setenv("TMUXAI_GATE_HEAD", head)
			ex.ExecHook = nil
			ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||bash"
			defer func() { ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude" }()
			if err := gate.verifyDraftCIResult(ctx, ex, late, ciDir, result, timeout); err == nil || late.canResumeDraftAfter(ctx, err) {
				t.Fatalf("published a CI result after the agent left the foreground: %v", err)
			}
		})
		// A fresh runner may have launched a different pane before it tries to
		// replace the saved task. The old receipt is still the rollback target.
		next.pane = "%34"
		ex.ExecResult["display-message -p -t %34 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "/tmp/tmux/socket\n$43\n403"
		ex.ExecHook = func(args []string) (string, bool, error) {
			if strings.Join(args, " ") == identityCommand {
				return "", true, errors.New("old Draft pane is temporarily unreachable")
			}
			return "", false, nil
		}
		saveReplacement, restorePrevious, err := gate.prepareDraftTaskReceipt(ctx, ex, next, nil, nil)
		if err != nil || restorePrevious == nil {
			t.Fatalf("prepare replacement after restart: %v", err)
		}
		if err := saveReplacement(); err != nil {
			t.Fatal(err)
		}
		publishTestDraftTask(t, next)
		if restored, err := restorePrevious(nil); err != nil || !restored {
			t.Fatalf("restore previous handoff: restored=%v, err=%v", restored, err)
		}
		if _, err := gate.resumeDraftTask(ctx, ex, "%33", nil, testPRLoopOptions(), io.Discard); err == nil {
			t.Fatal("observe resumed a pane whose identity could not be verified")
		}
		ex.ExecHook = nil
		if restored, err := gate.resumeDraftTask(ctx, ex, "%33", nil, testPRLoopOptions(), io.Discard); err != nil || restored.dir != task.dir {
			t.Fatalf("previous Draft handoff was lost after restart: %v", err)
		}
		if interrupted := exec.Command("sh", "-c", "kill -TERM $$").Run(); interrupted == nil || tmuxSubmitRejected(interrupted) {
			t.Fatalf("interrupted tmux client must leave submission uncertain: %v", interrupted)
		}
		t.Setenv("TMUXAI_GATE_QUERY_FAIL", "true")
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, nil, testPRLoopOptions(), io.Discard); err == nil {
			t.Fatal("observe did not report the transient GitHub query failure")
		}
		_, err = gate.accept(ctx, task, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			t.Fatal("review started without verifying the candidate revision")
			return draftReadyReview{}, nil
		}, io.Discard)
		if err == nil || !task.canResumeDraftAfter(ctx, fmt.Errorf("Draft acceptance: %w", err)) {
			t.Fatalf("transient acceptance failure must preserve the Draft handoff: %v", err)
		}
		t.Setenv("TMUXAI_GATE_QUERY_FAIL", "false")
		t.Setenv("TMUXAI_GATE_QUERY_PARTIAL", "true")
		_, err = gate.accept(ctx, task, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			t.Fatal("review started from an incomplete GitHub revision")
			return draftReadyReview{}, nil
		}, io.Discard)
		if err == nil || !task.canResumeDraftAfter(ctx, err) {
			t.Fatalf("an incomplete GitHub snapshot must preserve the handoff: %v", err)
		}
		t.Setenv("TMUXAI_GATE_QUERY_PARTIAL", "false")
		t.Setenv("TMUXAI_GATE_MISSING_DRAFT_HISTORY", "true")
		_, err = gate.accept(ctx, task, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			t.Fatal("review started without Draft transition history")
			return draftReadyReview{}, nil
		}, io.Discard)
		if err == nil || !task.canResumeDraftAfter(ctx, err) {
			t.Fatalf("missing Draft history must preserve the approved handoff: %v", err)
		}
		t.Setenv("TMUXAI_GATE_MISSING_DRAFT_HISTORY", "false")
		if task.canResumeDraftAfter(ctx, fmt.Errorf("independent review rejected the candidate")) || task.canResumeDraftAfter(ctx, nil) {
			t.Fatal("a terminal result must clean the Draft handoff")
		}
		if _, err := os.Stat(task.resumeReceipt); err != nil {
			t.Fatalf("pre-dispatch recovery receipt was lost after a transient failure: %v", err)
		}
		t.Setenv("TMUXAI_GATE_QUERY_FAIL", "false")
		if _, err := gate.resumeDraftTask(ctx, ex, "%34", nil, testPRLoopOptions(), io.Discard); err == nil {
			t.Fatal("observe accepted a different pane")
		}
		ex.ExecResult[identityCommand] = "/tmp/tmux/socket\n$42\n402"
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, nil, testPRLoopOptions(), io.Discard); err == nil {
			t.Fatal("observe accepted a replacement process")
		}
		ex.ExecResult[identityCommand] = "/tmp/tmux/socket\n$42\n401"
		t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "different-draft-assignment")
		if _, err := gate.resumeDraftTask(ctx, ex, task.pane, nil, testPRLoopOptions(), io.Discard); err == nil {
			t.Fatal("observe accepted an earlier Draft assignment")
		}
		t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "")
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		draftSkills := reportSkills(t, task.dir, `["draft-resume"]`)
		restoredAgents := &managedPRAgents{executor: ex}
		resumed, err := restarted.resumeDraftTask(ctx, ex, task.pane, restoredAgents, testPRLoopOptions(), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if restoredAgents.draftCI == nil || restoredAgents.draftCI.dir != ciDir {
			t.Fatal("observe did not restore the preceding CI handoff")
		}
		review := func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			approved := true
			return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: "approved"}, nil
		}
		t.Setenv("TMUXAI_GATE_READY_FAIL", "true")
		if ok, err := restarted.accept(ctx, resumed, review, io.Discard); ok || err == nil || !resumed.canResumeDraftAfter(ctx, err) {
			t.Fatalf("failed Ready mutation must preserve the Draft handoff: %v, %v", ok, err)
		}
		t.Setenv("TMUXAI_GATE_DRAFT", "false")
		if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "without a confirmed Ready request") || !strings.Contains(err.Error(), "returned to Draft") {
			t.Fatalf("external Ready transition reused failed mutation approval: %v", err)
		}
		t.Setenv("TMUXAI_GATE_DRAFT", "true")
		t.Setenv("TMUXAI_GATE_READY_FAIL", "false")
		resumed, err = restarted.resumeDraftTask(ctx, ex, task.pane, nil, testPRLoopOptions(), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := restarted.accept(ctx, resumed, review, io.Discard)
		if err != nil || !ok {
			t.Fatalf("ready handoff from resumed task: %v, %v", ok, err)
		}
		rounds, err := restarted.reviewRounds()
		if err != nil || len(rounds) == 0 {
			t.Fatalf("no review: %v", err)
		}
		d := rounds[len(rounds)-1].Dispatch
		if d == nil || d.Skills == nil || d.Skills.ID != draftSkills.ID || !slices.Equal(d.Skills.Names, draftSkills.Names) || d.Issue == nil || d.Issue.Skills == nil || !slices.Equal(d.Issue.Skills.Names, []string{"issue-test"}) {
			t.Fatalf("lost dispatch reports on resume: %+v", d)
		}
	})
	const advanced = "cccccccccccccccccccccccccccccccccccccccc"
	t.Run("a native removal with no reason requires the observed queue entry", func(t *testing.T) {
		for _, confirmed := range []bool{false, true} {
			t.Run(fmt.Sprint(confirmed), func(t *testing.T) {
				gate := accepted(t)
				if confirmed {
					t.Setenv("TMUXAI_GATE_QUEUED", "true")
					t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
					t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "native-entry")
					if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
						t.Fatalf("could not confirm native queue: %s, %v", phase, err)
					}
				}
				t.Setenv("TMUXAI_GATE_BASE", advanced)
				t.Setenv("TMUXAI_GATE_QUEUED", "false")
				const entry = `{"__typename":"AddedToMergeQueueEvent","id":"native-event"}`
				const removal = `{"__typename":"RemovedFromMergeQueueEvent","id":"removed","reason":null}`
				const label = `{"__typename":"LabeledEvent","id":"queue-label","label":{"name":"merge-queue"}}`
				if confirmed {
					t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+entry+`,`+removal+`]`)
					if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
						t.Fatalf("Ready snapshot lost confirmed native queue: %s, %v", phase, err)
					}
				}
				t.Setenv("TMUXAI_GATE_STATE", "MERGED")
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+entry+`,`+label+`,`+removal+`,{"__typename":"MergedEvent"}]`)
				phase, err := gate.poll(ctx, false)
				if confirmed && (phase != prMerged || err != nil) || !confirmed && (err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified")) {
					t.Fatalf("merge with uncertain queue removal: %s, %v", phase, err)
				}
				if confirmed {
					t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+entry+`,`+removal+`,`+label+`,{"__typename":"MergedEvent"}]`)
					if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
						t.Fatalf("label applied after removal reused the previous native confirmation: %v", err)
					}
				}
			})
		}
	})
	t.Run("a rejected first queue entry is remembered across restart", func(t *testing.T) {
		for _, kind := range []string{"base changed", "HEAD changed", "native completion"} {
			t.Run(kind, func(t *testing.T) {
				gate := accepted(t)
				switch kind {
				case "base changed":
					t.Setenv("TMUXAI_GATE_BASE", advanced)
				case "HEAD changed":
					t.Setenv("TMUXAI_GATE_HEAD", advanced)
				}
				if kind == "native completion" {
					t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"RemovedFromMergeQueueEvent","id":"removal","reason":"merged"}]`)
				} else {
					t.Setenv("TMUXAI_GATE_QUEUED", "true")
					t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "first-entry")
				}
				if phase, err := gate.poll(ctx, false); phase != prQueued || err == nil {
					t.Fatalf("unreviewed queue attempt: %s, %v", phase, err)
				}
				restarted, err := newDraftReadyGate(prURL, gate.number)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMUXAI_GATE_QUEUED", "false")
				t.Setenv("TMUXAI_GATE_HEAD", head)
				t.Setenv("TMUXAI_GATE_STATE", "MERGED")
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"MergedEvent"}]`)
				if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
					t.Fatalf("unreviewed queue attempt accepted as a direct merge: %v", err)
				}
			})
		}
	})
	t.Run("an uncertain replacement seen while Ready invalidates the prior entry across restart", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "first-entry")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "first-event")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("confirm original native entry: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_QUEUED", "false")
		const first = `{"__typename":"AddedToMergeQueueEvent","id":"first-event"}`
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+first+`,{"__typename":"RemovedFromMergeQueueEvent","id":"removed","reason":"dequeued"},{"__typename":"AddedToMergeQueueEvent","id":"replacement-event"},{"__typename":"RemovedFromMergeQueueEvent","id":"done","reason":null}]`)
		if phase, err := gate.poll(ctx, true); phase != prReady || err != nil {
			t.Fatalf("Ready snapshot with an uncertain replacement: %s, %v", phase, err)
		}
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+first+`,{"__typename":"MergedEvent"}]`)
		if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("later terminal poll reused the superseded confirmation: %v", err)
		}
	})
	t.Run("a replacement first seen merged invalidates a prior entry across restart", func(t *testing.T) {
		for _, removalReason := range []string{`"merged"`, `null`} {
			t.Run(removalReason, func(t *testing.T) {
				gate := accepted(t)
				t.Setenv("TMUXAI_GATE_QUEUED", "true")
				t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "first-entry")
				t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "first-event")
				if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
					t.Fatalf("first native entry: %s, %v", phase, err)
				}
				t.Setenv("TMUXAI_GATE_BASE", advanced)
				t.Setenv("TMUXAI_GATE_QUEUED", "false")
				t.Setenv("TMUXAI_GATE_STATE", "MERGED")
				const first = `{"__typename":"AddedToMergeQueueEvent","id":"first-event"}`
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+first+`,{"__typename":"RemovedFromMergeQueueEvent","id":"removed","reason":"dequeued"},{"__typename":"AddedToMergeQueueEvent","id":"replacement-event"},{"__typename":"RemovedFromMergeQueueEvent","id":"done","reason":`+removalReason+`},{"__typename":"MergedEvent"}]`)
				if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
					t.Fatalf("replacement merge accepted: %v", err)
				}
				restarted, err := newDraftReadyGate(prURL, gate.number)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+first+`,{"__typename":"MergedEvent"}]`)
				if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
					t.Fatalf("stale terminal poll reused superseded confirmation: %v", err)
				}
			})
		}
	})
	t.Run("a rejected replacement invalidates a prior entry across restart", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "first-entry")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "first-event")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("first native entry: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "replacement-entry")
		const history = `[{"__typename":"AddedToMergeQueueEvent","id":"first-event"},{"__typename":"RemovedFromMergeQueueEvent","id":"removed","reason":null}`
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`]`)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") {
			t.Fatalf("replacement entry inherited previous native confirmation: %v", err)
		}
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_QUEUED", "false")
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`,{"__typename":"MergedEvent"}]`)
		if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("terminal poll reused a superseded native confirmation: %v", err)
		}
	})
	t.Run("an incomplete first queue observation is remembered across restart", func(t *testing.T) {
		for _, missing := range []string{"entry ID", "live base", "queue history"} {
			t.Run(missing, func(t *testing.T) {
				gate := accepted(t)
				t.Setenv("TMUXAI_GATE_QUEUED", "true")
				t.Setenv("TMUXAI_GATE_BASE", advanced)
				switch missing {
				case "entry ID":
					t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "")
				case "live base":
					t.Setenv("TMUXAI_GATE_BASE", "")
				case "queue history":
					t.Setenv("TMUXAI_GATE_MISSING_TIMELINE", "true")
				}
				var queryErr *prQueryError
				if _, err := gate.poll(ctx, false); !errors.As(err, &queryErr) {
					t.Fatalf("incomplete queue response: %v", err)
				}
				restarted, err := newDraftReadyGate(prURL, gate.number)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMUXAI_GATE_QUEUED", "false")
				t.Setenv("TMUXAI_GATE_MISSING_TIMELINE", "false")
				t.Setenv("TMUXAI_GATE_STATE", "MERGED")
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"MergedEvent"}]`)
				if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
					t.Fatalf("incomplete queue observation accepted as a direct merge: %v", err)
				}
			})
		}
	})
	t.Run("a witnessed native entry can wait for its timeline event", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "live-entry")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("live entry without timeline event: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("same live entry after base advance: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "delayed-event")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("same live entry with eventual timeline event: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if phase, err := gate.poll(ctx, false); phase != prMerged || err != nil {
			t.Fatalf("confirmed live entry with eventual merge: %s, %v", phase, err)
		}
	})
	t.Run("queue events without IDs cannot authorize merge or re-entry", func(t *testing.T) {
		t.Run("native entry", func(t *testing.T) {
			gate := accepted(t)
			t.Setenv("TMUXAI_GATE_STATE", "MERGED")
			t.Setenv("TMUXAI_GATE_BASE", advanced)
			t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"AddedToMergeQueueEvent"},{"__typename":"MergedEvent"}]`)
			var queryErr *prQueryError
			if phase, err := gate.poll(ctx, false); phase == prMerged || !errors.As(err, &queryErr) {
				t.Fatalf("unidentified queue entry was treated as a direct merge: %s, %v", phase, err)
			}
		})
		t.Run("native withdrawal", func(t *testing.T) {
			gate := accepted(t)
			t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
			const labelEvent = `{"__typename":"LabeledEvent","id":"label-entry","label":{"name":"merge-queue"}}`
			t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+labelEvent+`]`)
			if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
				t.Fatalf("label queue was not confirmed: %s, %v", phase, err)
			}
			t.Setenv("TMUXAI_GATE_BASE", advanced)
			t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+labelEvent+`,{"__typename":"AddedToMergeQueueEvent","id":"native"},{"__typename":"RemovedFromMergeQueueEvent"}]`)
			var queryErr *prQueryError
			if phase, err := gate.poll(ctx, false); phase == prQueued || !errors.As(err, &queryErr) {
				t.Fatalf("unidentified withdrawal reused the label queue approval: %s, %v", phase, err)
			}
		})
	})
	t.Run("a Draft transition node without an ID cannot authorize a merge", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_MISSING_DRAFT_ID", "true")
		var queryErr *prQueryError
		if phase, err := gate.poll(ctx, false); phase == prMerged || !errors.As(err, &queryErr) {
			t.Fatalf("unidentified Draft transition: %s, %v", phase, err)
		}
	})
	t.Run("queue entry observed during Ready verification survives a base advance", func(t *testing.T) {
		gate, task, _ := seed(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "native-entry")
		acceptTask(t, gate, task)
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("entry confirmed during Ready was lost: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if phase, err := gate.poll(ctx, false); phase != prMerged || err != nil {
			t.Fatalf("entry confirmed during Ready could not complete: %s, %v", phase, err)
		}
	})
	t.Run("an unusable snapshot after Ready does not abandon rollback", func(t *testing.T) {
		for _, mode := range []string{"cursor", "malformed"} {
			t.Run(mode, func(t *testing.T) {
				gate, _, log := seed(t)
				if err := gate.beginDraft(); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMUXAI_GATE_HEAD_AFTER_READY", advanced)
				t.Setenv("TMUXAI_GATE_FAIL_FIRST_READY_READ", mode)
				err := gate.markReady(ctx, draftReadyApproval{draftReadyCandidate: candidate, AwaitingReadyVerification: true})
				if err == nil || !strings.Contains(err.Error(), "returned to Draft") {
					t.Fatalf("unusable Ready snapshot prevented rollback: %v", err)
				}
				if data, err := os.ReadFile(log + ".undo"); err != nil || string(data) != prURL+"\n" {
					t.Fatalf("undo Ready mutation: %q, %v", data, err)
				}
			})
		}
	})
	t.Run("a missing merge timeline is not an empty timeline", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_MISSING_TIMELINE", "true")
		var queryErr *prQueryError
		if phase, err := gate.poll(ctx, false); phase == prMerged || !errors.As(err, &queryErr) {
			t.Fatalf("missing merge timeline: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_MISSING_TIMELINE", "false")
		if phase, err := gate.poll(ctx, false); phase != prMerged || err != nil {
			t.Fatalf("verified direct merge: %s, %v", phase, err)
		}
	})
	t.Run("a lost Ready response with a stale Draft read still rolls back", func(t *testing.T) {
		gate, _, log := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_HEAD_AFTER_READY", advanced)
		t.Setenv("TMUXAI_GATE_LOST_READY_RESPONSE", "true")
		t.Setenv("TMUXAI_GATE_DELAY_READY", "true")
		t.Setenv("TMUXAI_GATE_DRAFT_EVENT_AFTER_READY", "new-draft-event")
		err := gate.markReady(ctx, draftReadyApproval{draftReadyCandidate: candidate, AwaitingReadyVerification: true})
		if err == nil || !strings.Contains(err.Error(), "returned to Draft") {
			t.Fatalf("unconfirmed Ready request was not undone: %v", err)
		}
		if data, err := os.ReadFile(log + ".undo"); err != nil || string(data) != prURL+"\n" {
			t.Fatalf("undo Ready mutation: %q, %v", data, err)
		}
	})
	t.Run("a canceled Ready mutation still reconciles a changed head", func(t *testing.T) {
		gate, _, log := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_HEAD_AFTER_READY", advanced)
		t.Setenv("TMUXAI_GATE_CANCEL_READY", "true")
		t.Setenv("TMUXAI_GATE_DELAY_READY", "true")
		runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for runCtx.Err() == nil {
				if _, err := os.Stat(log + ".ready"); err == nil {
					cancel()
					return
				}
				_ = waitPRPoll(runCtx, 10*time.Millisecond)
			}
		}()
		err := gate.markReady(runCtx, draftReadyApproval{draftReadyCandidate: candidate, AwaitingReadyVerification: true})
		cancel()
		<-done
		if err == nil || !strings.Contains(err.Error(), "returned to Draft") {
			t.Fatalf("canceled mutation was not reconciled: %v", err)
		}
		if data, err := os.ReadFile(log + ".undo"); err != nil || string(data) != prURL+"\n" {
			t.Fatalf("undo Ready mutation: %q, %v", data, err)
		}
	})
	t.Run("a new head during the Ready mutation is returned to Draft", func(t *testing.T) {
		gate, task, log := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_HEAD_AFTER_READY", advanced)
		t.Setenv("TMUXAI_GATE_FAIL_FIRST_READY_READ", "partial")
		var out bytes.Buffer
		ok, err := gate.accept(ctx, task, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			approved := true
			return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: "approved"}, nil
		}, &out)
		if ok || err == nil || !strings.Contains(err.Error(), "returned to Draft") || out.Len() != 0 {
			t.Fatalf("unreviewed revision accepted: %v, %v, %q", ok, err, &out)
		}
		if data, err := os.ReadFile(log + ".undo"); err != nil || string(data) != prURL+"\n" {
			t.Fatalf("undo Ready mutation: %q, %v", data, err)
		}
	})
	t.Run("Draft immediately after confirmed Ready revokes approval before its event appears", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_DRAFT", "true")
		if phase, err := gate.poll(ctx, false); phase != prDraft || err != nil {
			t.Fatalf("return to Draft: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_DRAFT", "false")
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "without an accepted Draft candidate") {
			t.Fatalf("merge reused approval after returning to Draft: %v", err)
		}
	})
	t.Run("a restarted poll confirms or undoes a pending Ready transition", func(t *testing.T) {
		for _, observed := range []string{head, advanced} {
			t.Run(observed[:1], func(t *testing.T) {
				gate, _, log := seed(t)
				if err := gate.beginDraft(); err != nil {
					t.Fatal(err)
				}
				_, digest, err := gate.findings()
				if err != nil {
					t.Fatal(err)
				}
				if err := gate.saveApproval(draftReadyApproval{draftReadyCandidate: candidate, Findings: digest, AwaitingReadyVerification: true, ReadyRequestConfirmed: true}); err != nil {
					t.Fatal(err)
				}
				restarted, err := newDraftReadyGate(prURL, gate.number)
				if err != nil {
					t.Fatal(err)
				}
				if phase, err := restarted.poll(ctx, false); err != nil || phase != prDraft {
					t.Fatalf("pending transition while still Draft: %s, %v", phase, err)
				}
				if observed != head {
					t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "new-draft-assignment")
					if phase, err := restarted.poll(ctx, false); err != nil || phase != prDraft {
						t.Fatalf("pending transition in a new Draft assignment: %s, %v", phase, err)
					}
				}
				t.Setenv("TMUXAI_GATE_DRAFT", "false")
				t.Setenv("TMUXAI_GATE_HEAD", observed)
				phase, err := restarted.poll(ctx, false)
				if observed != head {
					if err == nil || !strings.Contains(err.Error(), "returned to Draft") {
						t.Fatalf("pending transition for unreviewed HEAD: %s, %v", phase, err)
					}
					if data, err := os.ReadFile(log + ".undo"); err != nil || string(data) != prURL+"\n" {
						t.Fatalf("undo Ready mutation: %q, %v", data, err)
					}
					return
				}
				if err != nil || phase != prReady {
					t.Fatalf("pending transition for reviewed HEAD: %s, %v", phase, err)
				}
				approval, err := restarted.readApproval()
				if err != nil || approval == nil || approval.AwaitingReadyVerification {
					t.Fatalf("approval was not confirmed: %v, %v", approval, err)
				}
			})
		}
	})
	t.Run("pending Ready keeps the rejection when first seen merged through a queue", func(t *testing.T) {
		gate := accepted(t)
		approval, err := gate.readApproval()
		if err != nil || approval == nil {
			t.Fatalf("read accepted candidate: %v", err)
		}
		approval.AwaitingReadyVerification, approval.ReadyRequestConfirmed = true, true
		if err := gate.saveApproval(*approval); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"AddedToMergeQueueEvent","id":"unverified-event"},{"__typename":"MergedEvent"}]`)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("unverified queue merge while confirming Ready: %v", err)
		}
		approval, err = gate.readApproval()
		if err != nil || approval == nil || !approval.AwaitingReadyVerification {
			t.Fatalf("Ready transition was confirmed after an unverified merge: %+v, %v", approval, err)
		}
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"MergedEvent"}]`)
		if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("pending Ready forgot the rejected merge after restart: %v", err)
		}
	})
	t.Run("Ready verification records native queue completion before GitHub reports MERGED", func(t *testing.T) {
		gate := accepted(t)
		approval, err := gate.readApproval()
		if err != nil || approval == nil {
			t.Fatalf("read accepted candidate: %v", err)
		}
		approval.AwaitingReadyVerification, approval.ReadyRequestConfirmed = true, true
		if err := gate.saveApproval(*approval); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"AddedToMergeQueueEvent","id":"unverified-event"},{"__typename":"RemovedFromMergeQueueEvent","id":"done","reason":"merged"}]`)
		revision, err := gate.readRevision(ctx)
		if err != nil || revision.phase != prReady {
			t.Fatalf("read pending Ready snapshot: %s, %v", revision.phase, err)
		}
		if err := gate.confirmReadyTransition(ctx, revision, *approval); err == nil || !strings.Contains(err.Error(), "left the queue to merge") {
			t.Fatalf("confirmed Ready with an unverified completed queue: %v", err)
		}
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"MergedEvent"}]`)
		if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("unverified completed queue accepted as a direct merge: %v", err)
		}
	})
	t.Run("completion checks reports published after the last Ready poll", func(t *testing.T) {
		for _, tc := range []struct {
			name, file string
			phase      prPhase
		}{
			{"merge with repair handoff", "repair.json", prMerged},
			{"queue entry with blocker", "blocker.json", prQueued},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gate := accepted(t)
				task := &genericPRTask{dir: t.TempDir(), number: gate.number, phase: prReady, recordFinding: gate.recordFinding}
				gate.verifyReadyReports = func(phase prPhase, head string) error {
					return task.verifyReadyOutcome(gate.number, string(phase), head)
				}
				if phase, err := gate.poll(ctx, true); phase != prReady || err != nil {
					t.Fatalf("before the Ready report: phase %s, error %v", phase, err)
				}
				if tc.phase == prMerged {
					t.Setenv("TMUXAI_GATE_STATE", "MERGED")
				} else {
					t.Setenv("TMUXAI_GATE_QUEUED", "true")
					t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-entry")
				}
				const reason = "fix required before completion"
				writeReport := func(reportHead string) {
					t.Helper()
					data := fmt.Appendf(nil, `{"pr":104,"head_sha":%q,"reason":%q}`, reportHead, reason)
					if err := os.WriteFile(filepath.Join(task.dir, tc.file), data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				writeReport(advanced)
				if phase, err := gate.poll(ctx, true); phase != tc.phase || err != nil {
					t.Fatalf("report from an older HEAD prevented completion: %s, %v", phase, err)
				}
				writeReport(head)
				if _, err := gate.poll(ctx, true); err == nil || !strings.Contains(err.Error(), reason) {
					t.Fatalf("unresolved report did not stop completion: %v", err)
				}
				gate.verifyReadyReports = nil
				if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "findings newer") {
					t.Fatalf("finding was not retained after the task ended: %v", err)
				}
			})
		}
	})
	t.Run("confirmed queue entry survives base advances", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-entry")
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		if _, err := gate.poll(ctx, false); err != nil {
			t.Fatalf("first queue poll: %v", err)
		}
		// An earlier queue entry merges and advances the base branch.
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		for poll := 0; poll < 2; poll++ {
			if _, err := gate.poll(ctx, false); err != nil {
				t.Fatalf("queue poll %d after base advance: %v", poll, err)
			}
		}
		restarted, err := newDraftReadyGate(prURL, 104)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restarted.poll(ctx, false); err != nil {
			t.Fatalf("queue poll after restart: %v", err)
		}
		t.Setenv("TMUXAI_GATE_HEAD", advanced)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "changed phase or HEAD") {
			t.Fatalf("queued HEAD change: %v", err)
		}
		t.Setenv("TMUXAI_GATE_HEAD", head)
		if err := gate.recordFinding(genericPRBlocker{PR: 104, Head: head, Reason: "queue finding"}); err != nil {
			t.Fatal(err)
		}
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "findings newer") {
			t.Fatalf("queued finding: %v", err)
		}
	})
	t.Run("a confirmed native entry may fall off the first history page", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-entry")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("first queue observation: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "")
		t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "true")
		t.Setenv("TMUXAI_GATE_PREVIOUS_EVENT", "native-entry")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("queue observation after history advanced: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("merge with older queue history: %s, %v", phase, err)
		}
	})
	t.Run("a queue attempt observed while paging survives a restart", func(t *testing.T) {
		for _, firstPageQueued := range []bool{false, true} {
			t.Run(fmt.Sprint(firstPageQueued), func(t *testing.T) {
				gate := accepted(t)
				t.Setenv("TMUXAI_GATE_BASE", advanced)
				t.Setenv("TMUXAI_GATE_QUEUED", fmt.Sprint(firstPageQueued))
				t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "true")
				t.Setenv("TMUXAI_GATE_PREVIOUS_QUEUED", fmt.Sprint(!firstPageQueued))
				t.Setenv("TMUXAI_GATE_PREVIOUS_ENTRY", "entry-on-later-read")
				var queryErr *prQueryError
				if _, err := gate.poll(ctx, false); !errors.As(err, &queryErr) || !strings.Contains(err.Error(), "changed while reading queue history") {
					t.Fatalf("inconsistent history pages: %v", err)
				}
				restarted, err := newDraftReadyGate(prURL, gate.number)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMUXAI_GATE_QUEUED", "false")
				t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "false")
				t.Setenv("TMUXAI_GATE_STATE", "MERGED")
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"MergedEvent"}]`)
				if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
					t.Fatalf("queue observation during pagination accepted as a direct merge: %v", err)
				}
			})
		}
	})
	t.Run("a confirmed entry survives its enqueue and removal on inconsistent history pages", func(t *testing.T) {
		for _, reason := range []string{`"merged"`, `null`} {
			t.Run(reason, func(t *testing.T) {
				gate := accepted(t)
				t.Setenv("TMUXAI_GATE_QUEUED", "true")
				t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
				if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
					t.Fatalf("confirm native queue entry: %s, %v", phase, err)
				}
				t.Setenv("TMUXAI_GATE_BASE", advanced)
				t.Setenv("TMUXAI_GATE_QUEUED", "false")
				t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "true")
				t.Setenv("TMUXAI_GATE_PREVIOUS_QUEUED", "true")
				t.Setenv("TMUXAI_GATE_PREVIOUS_EVENT", "native-event")
				removal := `{"__typename":"RemovedFromMergeQueueEvent","id":"removal","reason":` + reason + `}`
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+removal+`]`)
				var queryErr *prQueryError
				if _, err := gate.poll(ctx, false); !errors.As(err, &queryErr) || !strings.Contains(err.Error(), "changed while reading queue history") {
					t.Fatalf("different queue membership between history pages: %v", err)
				}
				restarted, err := newDraftReadyGate(prURL, gate.number)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMUXAI_GATE_STATE", "MERGED")
				t.Setenv("TMUXAI_GATE_PREVIOUS_QUEUED", "false")
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+removal+`,{"__typename":"MergedEvent"}]`)
				if phase, err := restarted.poll(ctx, false); phase != prMerged || err != nil {
					t.Fatalf("confirmed merge after split queue history and restart: %s, %v", phase, err)
				}
			})
		}
	})
	t.Run("an explicit native withdrawal revokes the same entry across restart", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("confirm native queue entry: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_QUEUED", "false")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		const enqueue = `{"__typename":"AddedToMergeQueueEvent","id":"native-event"}`
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+enqueue+`,{"__typename":"RemovedFromMergeQueueEvent","id":"removed","reason":"removed"}]`)
		if phase, err := gate.poll(ctx, true); phase != prReady || err != nil {
			t.Fatalf("observe withdrawal: %s, %v", phase, err)
		}
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+enqueue+`,{"__typename":"MergedEvent"}]`)
		if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("stale terminal read reused withdrawn confirmation: %v", err)
		}
	})
	t.Run("a replacement on either history page invalidates the earlier entry", func(t *testing.T) {
		for _, replacementFirst := range []bool{false, true} {
			t.Run(fmt.Sprint(replacementFirst), func(t *testing.T) {
				gate := accepted(t)
				const original, replacement = "original-entry", "replacement-entry"
				t.Setenv("TMUXAI_GATE_QUEUED", "true")
				t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "original-event")
				t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", original)
				if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
					t.Fatalf("confirm original native entry: %s, %v", phase, err)
				}
				first, second := original, replacement
				if replacementFirst {
					first, second = second, first
				}
				t.Setenv("TMUXAI_GATE_BASE", advanced)
				t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "")
				t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", first)
				t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "true")
				t.Setenv("TMUXAI_GATE_PREVIOUS_ENTRY", second)
				t.Setenv("TMUXAI_GATE_PREVIOUS_EVENT", "original-event")
				var queryErr *prQueryError
				if _, err := gate.poll(ctx, false); !errors.As(err, &queryErr) || !strings.Contains(err.Error(), "changed while reading queue history") {
					t.Fatalf("different entries between history pages: %v", err)
				}
				restarted, err := newDraftReadyGate(prURL, gate.number)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMUXAI_GATE_QUEUED", "false")
				t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "false")
				t.Setenv("TMUXAI_GATE_STATE", "MERGED")
				t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"AddedToMergeQueueEvent","id":"original-event"},{"__typename":"MergedEvent"}]`)
				if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
					t.Fatalf("replacement reused the original queue confirmation: %v", err)
				}
			})
		}
	})
	t.Run("a label changing during pagination preserves a confirmed native entry", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("confirm native queue entry: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "")
		t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "true")
		t.Setenv("TMUXAI_GATE_PREVIOUS_EVENT", "native-event")
		const label = `[{"name":"merge-queue"}]`
		t.Setenv("TMUXAI_GATE_PREVIOUS_LABELS", label)
		var queryErr *prQueryError
		if _, err := gate.poll(ctx, false); !errors.As(err, &queryErr) || !strings.Contains(err.Error(), "changed while reading queue history") {
			t.Fatalf("inconsistent label between history pages: %v", err)
		}
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_LABELS", label)
		if phase, err := restarted.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("confirmed entry after restart with advanced base: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if phase, err := restarted.poll(ctx, false); phase != prMerged || err != nil {
			t.Fatalf("confirmed entry after merge: %s, %v", phase, err)
		}
	})
	t.Run("a native entry cannot reuse a removed label confirmation", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "old-label-event")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT_KIND", "LabeledEvent")
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("initial labeled entry: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_LABELS", "[]")
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "native-entry")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") {
			t.Fatalf("native entry at an unreviewed base reused a label: %v", err)
		}
	})
	t.Run("a changed native entry cannot reuse an earlier event", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "native-entry")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("first native entry: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "second-native-entry")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") {
			t.Fatalf("second native entry at an unreviewed base reused a queue event: %v", err)
		}
	})
	t.Run("a later label does not replace a confirmed native merge", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "native-entry")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("native queue confirmation: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_QUEUED", "false")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"AddedToMergeQueueEvent","id":"native-event"},{"__typename":"LabeledEvent","id":"later-label","label":{"name":"merge-queue"}},{"__typename":"MergedEvent"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("confirmed native merge with a later label: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"AddedToMergeQueueEvent","id":"native-event"},{"__typename":"RemovedFromMergeQueueEvent","id":"native-withdrawal","reason":"removed"},{"__typename":"LabeledEvent","id":"new-label-entry","label":{"name":"merge-queue"}},{"__typename":"MergedEvent"}]`)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("unconfirmed label queue following a native withdrawal was accepted: %v", err)
		}
	})
	t.Run("a queue label applied in Draft remains active after Ready", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		t.Setenv("TMUXAI_GATE_PREVIOUS_PAGE", "true")
		t.Setenv("TMUXAI_GATE_PREVIOUS_TIMELINE_NODES", `[{"__typename":"ConvertToDraftEvent"},{"__typename":"LabeledEvent","id":"draft-label","label":{"name":"merge-queue"}}]`)
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"ReadyForReviewEvent"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("queue confirmed after the Ready transition: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("confirmed queue after the base advanced: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_LABELS", "[]")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"ReadyForReviewEvent"},{"__typename":"UnlabeledEvent","label":{"name":"merge-queue"}},{"__typename":"MergedEvent"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("merge from a confirmed Draft-era label: %s, %v", phase, err)
		}
		if err := os.Remove(filepath.Join(gate.dir, queueConfirmedFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("an unconfirmed merge from a Draft-era label was accepted: %v", err)
		}
	})
	t.Run("native withdrawal activates a label that was already present", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "native-entry")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("native queue confirmation: %s, %v", phase, err)
		}
		const history = `[{"__typename":"AddedToMergeQueueEvent","id":"native-event"},{"__typename":"LabeledEvent","id":"fallback-label","label":{"name":"merge-queue"}},{"__typename":"RemovedFromMergeQueueEvent","id":"native-withdrawal","reason":"removed"}`
		t.Setenv("TMUXAI_GATE_QUEUED", "false")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "")
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`,{"__typename":"MergedEvent"}]`)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("unconfirmed fallback label merge was accepted: %v", err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "OPEN")
		t.Setenv("TMUXAI_GATE_BASE", base)
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("fallback label confirmation: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_LABELS", "[]")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`,{"__typename":"UnlabeledEvent","label":{"name":"merge-queue"}},{"__typename":"MergedEvent"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("confirmed fallback label merge was rejected: %s, %v", phase, err)
		}
	})
	t.Run("a post-native label merge supersedes pre-native confirmation across restart", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT_KIND", "LabeledEvent")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "label-entry")
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("initial label queue confirmation: %s, %v", phase, err)
		}
		const label = `{"__typename":"LabeledEvent","id":"label-entry","label":{"name":"merge-queue"}}`
		const merge = `{"__typename":"MergedEvent"}`
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+label+`,{"__typename":"AddedToMergeQueueEvent","id":"native-event"},{"__typename":"RemovedFromMergeQueueEvent","id":"native-withdrawal","reason":"removed"},`+merge+`]`)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("unverified post-native label merge: %v", err)
		}
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[`+label+`,`+merge+`]`)
		if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("stale terminal poll reused pre-native label confirmation: %v", err)
		}
	})
	t.Run("a pre-native label confirmation cannot authorize a post-native queue", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT_KIND", "LabeledEvent")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "label-entry")
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("initial label queue confirmation: %s, %v", phase, err)
		}
		const history = `[{"__typename":"LabeledEvent","id":"label-entry","label":{"name":"merge-queue"}},{"__typename":"AddedToMergeQueueEvent","id":"native-event"},{"__typename":"RemovedFromMergeQueueEvent","id":"native-withdrawal","reason":"removed"}`
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`]`)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") {
			t.Fatalf("post-native label queue reused the previous confirmation: %v", err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`,{"__typename":"MergedEvent"}]`)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("post-native merge reused the previous label confirmation: %v", err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "OPEN")
		t.Setenv("TMUXAI_GATE_BASE", base)
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("post-native label queue could not be revalidated: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`,{"__typename":"MergedEvent"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("merge of revalidated post-native label queue: %s, %v", phase, err)
		}
	})
	t.Run("native queue completion can remove the entry before the merge is reported", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-event")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "native-entry")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("native queue confirmation: %s, %v", phase, err)
		}
		const history = `[{"__typename":"AddedToMergeQueueEvent","id":"native-event"},{"__typename":"LabeledEvent","id":"alias-label","label":{"name":"merge-queue"}},{"__typename":"RemovedFromMergeQueueEvent","id":"successful-removal","reason":"merged"}`
		t.Setenv("TMUXAI_GATE_QUEUED", "false")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`]`)
		for _, labels := range []string{"[]", `[{"name":"merge-queue"}]`} {
			t.Setenv("TMUXAI_GATE_LABELS", labels)
			if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
				t.Fatalf("successful native exit before MERGED with labels %s: %s, %v", labels, phase, err)
			}
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", history+`,{"__typename":"MergedEvent"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("confirmed native merge after successful removal: %s, %v", phase, err)
		}
	})
	t.Run("successful native removal without a confirmed entry is not a direct merge", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"RemovedFromMergeQueueEvent","id":"successful-removal","reason":"merged"},{"__typename":"MergedEvent"}]`)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("unconfirmed native completion was accepted: %v", err)
		}
	})
	t.Run("merge between queue polls returns merged for the approved head", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-entry")
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("merge before first queue confirmation: %v", err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "OPEN")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("first queue poll: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_HEAD", advanced)
		if _, err := gate.poll(ctx, false); err == nil {
			t.Fatal("merge of another HEAD passed the queue verification")
		}
		t.Setenv("TMUXAI_GATE_HEAD", head)
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("merged during queue poll: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "different-entry")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("merge of a different queue entry: %v", err)
		}
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-entry")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("a later read without the different entry reused the superseded confirmation: %v", err)
		}
	})
	t.Run("merged after the queue label was removed", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "queue-label-event")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT_KIND", "LabeledEvent")
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("merge after removing unconfirmed label: %v", err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "OPEN")
		t.Setenv("TMUXAI_GATE_BASE", base)
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("first labeled queue poll: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_LABELS", "[]")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("merge after removing confirmed label: %s, %v", phase, err)
		}
	})
	t.Run("confirmed label entry survives a Ready poll before the bot merges", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "queue-label-event")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT_KIND", "LabeledEvent")
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		if phase, err := gate.poll(ctx, true); err != nil || phase != prQueued {
			t.Fatalf("first labeled queue poll: %s, %v", phase, err)
		}
		// The queue bot removes the label, and a poll sees Ready before it merges.
		t.Setenv("TMUXAI_GATE_LABELS", "[]")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if phase, err := gate.poll(ctx, true); err != nil || phase != prQueued {
			t.Fatalf("poll after label removal: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if phase, err := gate.poll(ctx, true); err != nil || phase != prMerged {
			t.Fatalf("bot merge of the confirmed entry: %s, %v", phase, err)
		}
		// A new label event is a new queue entry and must match the accepted base.
		t.Setenv("TMUXAI_GATE_STATE", "OPEN")
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "second-label-event")
		if _, err := gate.poll(ctx, true); err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") {
			t.Fatalf("re-entry at an unreviewed base: %v", err)
		}
	})
	t.Run("a confirmed labeled entry keeps waiting across repeated Ready polls", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "queue-label-event")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT_KIND", "LabeledEvent")
		t.Setenv("TMUXAI_GATE_LABELS", `[{"name":"merge-queue"}]`)
		if phase, err := gate.poll(ctx, true); err != nil || phase != prQueued {
			t.Fatalf("first labeled queue poll: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_LABELS", "[]")
		for poll := 0; poll < 5; poll++ {
			if phase, err := gate.poll(ctx, true); err != nil || phase != prQueued {
				t.Fatalf("poll %d after label removal: %s, %v", poll, phase, err)
			}
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if phase, err := gate.poll(ctx, true); err != nil || phase != prMerged {
			t.Fatalf("merge after several polls: %s, %v", phase, err)
		}
	})
	t.Run("an anonymous queue observation cannot authorize a later entry", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-entry")
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		if _, err := gate.poll(ctx, true); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "")
		var queryErr *prQueryError
		if phase, err := gate.poll(ctx, true); phase == prQueued || !errors.As(err, &queryErr) {
			t.Fatalf("unidentified re-entry at an advanced base: %v", err)
		}
		t.Setenv("TMUXAI_GATE_QUEUED", "false")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "")
		if phase, err := gate.poll(ctx, true); err != nil || phase != prReady {
			t.Fatalf("poll outside the queue: %s, %v", phase, err)
		}
		restarted, err := newDraftReadyGate(prURL, gate.number)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_TIMELINE_NODES", `[{"__typename":"AddedToMergeQueueEvent","id":"native-entry"},{"__typename":"MergedEvent"}]`)
		if _, err := restarted.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("an anonymous replacement reused the earlier confirmation: %v", err)
		}
	})
	t.Run("a re-entry can be witnessed before its new event replaces stale history", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "old-entry")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "old-event")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("first entry: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_QUEUE_ENTRY", "new-entry")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("new entry at the reviewed base: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("same new entry while old event remains visible: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "before its queue entry could be verified") {
			t.Fatalf("new entry reused the old terminal event: %v", err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "OPEN")
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "new-event")
		if phase, err := gate.poll(ctx, false); phase != prQueued || err != nil {
			t.Fatalf("same live entry with its own event after base advance: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if phase, err := gate.poll(ctx, false); phase != prMerged || err != nil {
			t.Fatalf("new entry with its own terminal event: %s, %v", phase, err)
		}
	})
	t.Run("a direct merge of the approved head does not require a queue confirmation", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prMerged {
			t.Fatalf("direct merge: %s, %v", phase, err)
		}
	})
	t.Run("queue poll forwards a return to Draft for handback", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("first queue poll: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_DRAFT", "true")
		t.Setenv("TMUXAI_GATE_HEAD", advanced)
		if phase, err := gate.poll(ctx, false); err != nil || phase != prDraft {
			t.Fatalf("Draft during queue poll: %s, %v", phase, err)
		}
	})
	t.Run("observing a return to Draft revokes approval before another dispatch", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUE_EVENT", "native-entry")
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prQueued {
			t.Fatalf("queued before Draft: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_DRAFT", "true")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prDraft {
			t.Fatalf("Draft after queue: %s, %v", phase, err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "without an accepted Draft candidate") {
			t.Fatalf("merge after Draft reused an old approval: %v", err)
		}
	})
	t.Run("a Draft handback before the first Ready poll revokes approval and needs a fresh task", func(t *testing.T) {
		gate, task, _ := seed(t)
		acceptTask(t, gate, task)
		t.Setenv("TMUXAI_GATE_DRAFT", "true")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prDraft {
			t.Fatalf("same Draft still visible after marking Ready: %s, %v", phase, err)
		}
		if _, err := os.Stat(filepath.Join(gate.dir, "approved.json")); !os.IsNotExist(err) {
			t.Fatalf("confirmed Ready followed by Draft must revoke approval even before the Draft event appears: %v", err)
		}
		if task.draftApprovalSuperseded(gate.lastDraftEvent) {
			t.Fatal("an unchanged Draft event requested a fresh task")
		}
		t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "new-draft-event")
		if phase, err := gate.poll(ctx, false); err != nil || phase != prDraft {
			t.Fatalf("new Draft event after marking Ready: %s, %v", phase, err)
		}
		if !task.draftApprovalSuperseded(gate.lastDraftEvent) {
			t.Fatal("the new Draft event did not request a fresh task")
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "without an accepted Draft candidate") {
			t.Fatalf("merge after unobserved Ready transition reused approval: %v", err)
		}
	})
	t.Run("a merged poll rejects approval from before an unobserved Draft conversion", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "new-draft-event")
		if _, err := gate.poll(ctx, true); err == nil || !strings.Contains(err.Error(), "returned to Draft after its accepted candidate") {
			t.Fatalf("Ready dispatch after unobserved Draft conversion reused approval: %v", err)
		}
		t.Setenv("TMUXAI_GATE_STATE", "MERGED")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "returned to Draft after its accepted candidate") {
			t.Fatalf("merge after unobserved Draft conversion reused approval: %v", err)
		}
	})
	for _, startedDraft := range []bool{false, true} {
		t.Run(fmt.Sprintf("a pending repair can wait for Draft (initially Draft=%t)", startedDraft), func(t *testing.T) {
			gate, task, _ := seed(t)
			if startedDraft {
				acceptTask(t, gate, task)
			} else {
				t.Setenv("TMUXAI_GATE_DRAFT", "false")
			}
			if err := gate.recordFinding(genericPRBlocker{PR: 104, Head: head, Reason: "repair in progress"}); err != nil {
				t.Fatal(err)
			}
			if phase, err := gate.poll(ctx, true); err != nil || phase != prReady {
				t.Fatalf("Ready agent should be allowed to finish its handback: %s, %v", phase, err)
			}
			t.Setenv("TMUXAI_GATE_DRAFT", "true")
			t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "repair-draft")
			if phase, err := gate.poll(ctx, true); err != nil || phase != prDraft {
				t.Fatalf("handback after pending repair: %s, %v", phase, err)
			}
			t.Setenv("TMUXAI_GATE_STATE", "MERGED")
			if _, err := gate.poll(ctx, true); err == nil {
				t.Fatal("merge without resolving the repair finding was accepted")
			}
		})
	}
	t.Run("required checks must include all configured contexts", func(t *testing.T) {
		seed(t)
		const noRules = `{"data":{"resource":{"baseRef":{"rules":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`
		const requiredRule = `{"data":{"resource":{"baseRef":{"rules":{"nodes":[{"type":"REQUIRED_STATUS_CHECKS","parameters":{"requiredStatusChecks":[{"context":"test"},{"context":"build"}]}}],"pageInfo":{"hasNextPage":false}}}}}}`
		const testPass = `[{"Name":"test","Bucket":"pass"}]`
		// Other rule types are GitHub's to enforce at merge; tmux-ai does not
		// hold a Draft back for them.
		const advancedRules = `{"data":{"resource":{"mergeStateStatus":%q,"baseRef":{"rules":{"nodes":[{"type":"%s"}],"pageInfo":{"hasNextPage":true}}}}}}`
		for _, tc := range []struct{ name, cliError, rules, reports, wantError string }{
			{"no check reports", "no checks reported on the 'topic' branch", noRules, "", ""},
			{"no required reports", "no required checks reported on the 'topic' branch", noRules, "", ""},
			{"no configured check has reported", "no checks reported on the 'topic' branch", requiredRule, "", `required check "test" has not reported`},
			{"only some checks reported", "", requiredRule, testPass, `required check "build" has not reported`},
			{"both configured checks passed", "", requiredRule, `[{"Name":"test","Bucket":"pass"},{"Name":"build","Bucket":"skipping"}]`, ""},
			{"required check pending", "", requiredRule, `[{"Name":"test","Bucket":"pass"},{"Name":"build","Bucket":"pending"}]`, `check "build" is pending`},
			{"workflow rule left to GitHub", "", fmt.Sprintf(advancedRules, "BLOCKED", "WORKFLOWS"), testPass, ""},
			{"code scanning left to GitHub", "", fmt.Sprintf(advancedRules, "UNSTABLE", "CODE_SCANNING"), testPass, ""},
			{"coverage left to GitHub", "", fmt.Sprintf(advancedRules, "BLOCKED", "CODE_COVERAGE"), testPass, ""},
			{"unreadable base rules", "no checks reported on the 'topic' branch", `{"data":{"resource":null}}`, "", ""},
			{"unrelated CLI failure", "not authorized", noRules, "", "GitHub did not return check results"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("TMUXAI_GATE_CHECKS_ERROR", tc.cliError)
				t.Setenv("TMUXAI_GATE_RULES", tc.rules)
				t.Setenv("TMUXAI_GATE_REQUIRED", tc.reports)
				_, err := verifyDraftReadyChecks(ctx, prURL)
				if tc.wantError == "" {
					if err != nil {
						t.Fatal(err)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("check error = %v, want %q", err, tc.wantError)
				}
			})
		}
	})
	// Without required checks configured, every check GitHub reports for the
	// head must pass or be skipped. The latest run of a check decides.
	t.Run("every reported check must pass", func(t *testing.T) {
		seed(t)
		t.Setenv("TMUXAI_GATE_REQUIRED", "")
		t.Setenv("TMUXAI_GATE_CHECKS_ERROR", "no required checks reported on the 'topic' branch")
		for _, tc := range []struct{ name, checks, wantError string }{
			{"all pass", `[{"Name":"lint","Workflow":"CI","Bucket":"pass"},{"Name":"docs","Workflow":"CI","Bucket":"skipping"}]`, ""},
			{"optional check failing", `[{"Name":"lint","Workflow":"CI","Bucket":"pass"},{"Name":"test (1)","Workflow":"CI","Bucket":"fail"}]`, `check "CI / test (1)" is fail`},
			{"check pending", `[{"Name":"lint","Workflow":"CI","Bucket":"pending"}]`, `check "CI / lint" is pending`},
			{"rerun passed", `[{"Name":"ci-success","Workflow":"CI","Bucket":"fail","StartedAt":"2026-12-09T14:00:00Z"},{"Name":"ci-success","Workflow":"CI","Bucket":"pass","StartedAt":"2026-12-09T14:51:50Z"}]`, ""},
			{"rerun failed", `[{"Name":"ci-success","Workflow":"CI","Bucket":"pass","StartedAt":"2026-12-09T14:00:00Z"},{"Name":"ci-success","Workflow":"CI","Bucket":"fail","StartedAt":"2026-12-09T14:51:50Z"}]`, "is fail"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("TMUXAI_GATE_CHECKS", tc.checks)
				names, err := verifyDraftReadyChecks(ctx, prURL)
				if tc.wantError == "" {
					if err != nil || len(names) == 0 {
						t.Fatalf("verified = %v, err = %v", names, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("check error = %v, want %q", err, tc.wantError)
				}
			})
		}
	})
	for _, timing := range []string{"during Ready transition", "before Ready dispatch"} {
		t.Run("base change "+timing, func(t *testing.T) {
			if timing == "during Ready transition" {
				t.Setenv("TMUXAI_GATE_BASE_AFTER_READY", advanced)
			}
			gate := accepted(t)
			t.Setenv("TMUXAI_GATE_BASE", advanced)
			if _, err := gate.pollForDispatch(ctx, false, true); err == nil {
				t.Fatal("observe silently accepted the stale approval")
			}
			if phase, err := gate.pollForDispatch(ctx, false, false); err != nil || phase != prReady {
				t.Fatalf("repair dispatch blocked: %s, %v", phase, err)
			}
			verify := func(ctx context.Context) (draftReadyCandidate, error) { return gate.verified(ctx, prReady) }
			prompt, err := preparePRReviewPrompt(ctx, prLoopOptions{}, io.Discard, nil, verify, loopReviewSnapshot{}, "", genericReadyPRPrompt)
			var changed *draftRevisionChangedError
			if prompt != "" || !errors.As(err, &changed) || changed.readyBase != advanced {
				t.Fatalf("expected base-only mismatch, got %q, %v", prompt, err)
			}
			task := &genericPRTask{number: 104, phase: prReady, url: prURL, dir: t.TempDir()}
			repair := task.baseRefreshPrompt(changed)
			for _, want := range []string{head, base, advanced, prURL, "repair.json", "Do not merge"} {
				if !strings.Contains(repair, want) {
					t.Fatalf("missing %q in %s", want, repair)
				}
			}
			if task.mergeAuthorization(prLoopOptions{}) != "" || gate.verifyManualMergeApproval(ctx, head, advanced) == nil {
				t.Fatal("stale review authorized merge")
			}
			t.Setenv("TMUXAI_GATE_HEAD", advanced)
			if _, err := gate.pollForDispatch(ctx, false, false); err == nil {
				t.Fatal("changed HEAD allowed a base-only repair")
			}
			t.Setenv("TMUXAI_GATE_HEAD", head)
			t.Setenv("TMUXAI_GATE_DRAFT", "true")
			t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "refresh")
			if phase, err := gate.pollForDispatch(ctx, true, false); err != nil || phase != prDraft {
				t.Fatalf("Draft handoff: %s, %v", phase, err)
			}
			if approval, err := gate.readApproval(); err != nil || approval != nil {
				t.Fatalf("old approval survived Draft handoff: %+v, %v", approval, err)
			}
			fresh := candidate
			fresh.Base = advanced
			draft := &genericPRTask{number: 104, phase: prDraft, dir: t.TempDir()}
			data, err := json.Marshal(fresh)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(draft.dir, readyCandidateFile), data, 0o600); err != nil {
				t.Fatal(err)
			}
			reviewed := false
			ok, err := gate.accept(ctx, draft, func(_ context.Context, got draftReadyCandidate, _ string) (draftReadyReview, error) {
				reviewed = got == fresh
				return draftReadyReview{draftReadyCandidate: got, Approved: &reviewed, Reason: "reverified"}, nil
			}, io.Discard)
			if !reviewed || !ok || err != nil {
				t.Fatalf("fresh review: reviewed=%v accepted=%v err=%v", reviewed, ok, err)
			}
			t.Setenv("TMUXAI_GATE_DRAFT", "false")
			if got, err := verify(ctx); err != nil || got != fresh {
				t.Fatalf("fresh dispatch: %+v, %v", got, err)
			}
		})
	}
	t.Run("Ready verification cannot confirm entry at an advanced base", func(t *testing.T) {
		gate := accepted(t)
		if result, err := gate.verified(ctx, prReady); err != nil || result != candidate {
			t.Fatalf("Ready dispatch: result = %+v, err = %v", result, err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if _, err := gate.verified(ctx, prReady); err == nil {
			t.Fatal("Ready dispatch accepted a stale base")
		}
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") {
			t.Fatalf("unconfirmed queue entry: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(gate.dir, queueConfirmedFile))
		var attempt queueConfirmation
		if err != nil || json.Unmarshal(data, &attempt) != nil || !attempt.Unverified {
			t.Fatalf("failed check did not record the rejected attempt: %s, %v", data, err)
		}
	})
	t.Run("leaving the queue requires a new entry to match the accepted base", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		if _, err := gate.poll(ctx, false); err != nil {
			t.Fatal(err)
		}
		// The PR leaves the queue, then re-enters after the base advanced.
		if err := gate.leaveQueue(); err != nil {
			t.Fatal(err)
		}
		if err := gate.leaveQueue(); err != nil {
			t.Fatalf("second leaveQueue: %v", err)
		}
		t.Setenv("TMUXAI_GATE_BASE", advanced)
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") {
			t.Fatalf("re-entered queue at an unreviewed base: %v", err)
		}
		t.Setenv("TMUXAI_GATE_BASE", base)
		if _, err := gate.poll(ctx, false); err != nil {
			t.Fatalf("re-entered queue at the accepted base: %v", err)
		}
	})
	t.Run("new Draft assignment clears queue confirmation", func(t *testing.T) {
		gate := accepted(t)
		t.Setenv("TMUXAI_GATE_QUEUED", "true")
		if _, err := gate.poll(ctx, false); err != nil {
			t.Fatal(err)
		}
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(gate.dir, queueConfirmedFile)); !os.IsNotExist(err) {
			t.Fatalf("queue confirmation kept across Draft: %v", err)
		}
		if _, err := gate.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "without an accepted Draft candidate") {
			t.Fatalf("queue after new Draft: %v", err)
		}
	})
	t.Run("untracked Ready uses normal path", func(t *testing.T) {
		gate, _, _ := seed(t)
		if result, err := gate.verified(ctx, prReady); err != nil || result != (draftReadyCandidate{}) {
			t.Fatalf("initial Ready: result = %+v, err = %v", result, err)
		}
	})
	t.Run("green CI cannot bypass a tracked Draft, including after restart", func(t *testing.T) {
		gate, _, log := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		if err := gate.recordFinding(genericPRBlocker{PR: 104, Head: head, Reason: "recovery drops persisted evidence"}); err != nil {
			t.Fatal(err)
		}
		restarted, err := newDraftReadyGate(prURL, 104)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMUXAI_GATE_DRAFT", "false")
		if _, err := restarted.verified(ctx, prReady); err == nil || !strings.Contains(err.Error(), "without an accepted Draft candidate") {
			t.Fatalf("premature Ready: %v", err)
		}
		if _, err := os.Stat(log); !os.IsNotExist(err) {
			t.Fatalf("unexpected Ready mutation: %v", err)
		}
	})
	for _, tc := range []struct {
		name, wantError string
		reject, stale   bool
		checks          string
	}{
		{name: "approved"},
		{name: "unresolved finding", reject: true, wantError: "independent review rejected"},
		{name: "base moved during review", stale: true, wantError: "changed phase, HEAD or live base"},
		{name: "reported check failing", checks: `[{"Name":"repo verification","Workflow":"CI","Bucket":"fail"}]`, wantError: `"CI / repo verification" is fail`},
		{name: "required CI did not pass", wantError: `check "test" is pending`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, task, log := seed(t)
			if err := gate.beginDraft(); err != nil {
				t.Fatal(err)
			}
			if err := gate.recordFinding(genericPRBlocker{PR: 104, Head: head, Reason: "prior finding"}); err != nil {
				t.Fatal(err)
			}
			if tc.checks != "" {
				t.Setenv("TMUXAI_GATE_CHECKS", tc.checks)
			}
			if tc.name == "required CI did not pass" {
				t.Setenv("TMUXAI_GATE_REQUIRED", `[{"Name":"test","Bucket":"pending"}]`)
			}
			var out bytes.Buffer
			ok, err := gate.accept(ctx, task, func(_ context.Context, seen draftReadyCandidate, findings string) (draftReadyReview, error) {
				if seen != candidate || !strings.Contains(findings, "prior finding") {
					t.Fatalf("review input = %+v, %q", seen, findings)
				}
				if tc.stale {
					t.Setenv("TMUXAI_GATE_BASE", head)
				}
				approved := !tc.reject
				return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: "review outcome"}, nil
			}, &out)
			if tc.wantError != "" {
				if ok || err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("accepted = %v, err = %v", ok, err)
				}
				if _, err := os.Stat(log); !os.IsNotExist(err) {
					t.Fatalf("unexpected Ready mutation: %v", err)
				}
				if tc.reject {
					var rejection *draftReadyRejection
					if !errors.As(err, &rejection) || rejection.draftReadyCandidate != candidate {
						t.Fatalf("missing pinned review rejection: %v", err)
					}
					findings, _, err := gate.findings()
					if err != nil || !strings.Contains(findings, "review outcome") {
						t.Fatalf("rejected finding not saved: %q, %v", findings, err)
					}
					if err := rejection.verifyDraft(ctx, gate, testPRLoopOptions(), io.Discard); err != nil {
						t.Fatalf("current Draft should accept a follow-up: %v", err)
					}
					t.Run("a person pauses during the final verification", func(t *testing.T) {
						t.Setenv("TMUXAI_GATE_PR_LABELS", `[{"name":"needs-human"}]`)
						options := testPRLoopOptions()
						options.NeedsHumanLabel = "needs-human"
						var pause *personPause
						if err := rejection.verifyDraft(ctx, gate, options, io.Discard); !errors.As(err, &pause) || pause.pr != gate.number {
							t.Fatalf("follow-up after a pause = %v", err)
						}
					})
					for _, change := range []struct{ key, value string }{
						{"TMUXAI_GATE_HEAD", advanced},
						{"TMUXAI_GATE_BASE", advanced},
						{"TMUXAI_GATE_DRAFT_EVENT", "new-draft-event"},
						{"TMUXAI_GATE_DRAFT", "false"},
					} {
						t.Run(change.key, func(t *testing.T) {
							t.Setenv(change.key, change.value)
							if err := rejection.verifyDraft(ctx, gate, testPRLoopOptions(), io.Discard); err == nil {
								t.Fatal("follow-up accepted a changed Draft")
							}
						})
					}
				}
				return
			}
			if !ok || err != nil {
				t.Fatalf("accept = %v, err = %v", ok, err)
			}
			data, err := os.ReadFile(log)
			if err != nil || string(data) != prURL+"\n" {
				t.Fatalf("Ready mutation: %q, %v", data, err)
			}
			t.Setenv("TMUXAI_GATE_DRAFT", "false")
			if result, err := gate.verified(ctx, prReady); err != nil || result != candidate {
				t.Fatalf("Ready verification: result = %+v, err = %v", result, err)
			}
			if err := gate.recordFinding(genericPRBlocker{PR: 104, Head: head, Reason: "new finding"}); err != nil {
				t.Fatal(err)
			}
			if _, err := gate.verified(ctx, prReady); err == nil || !strings.Contains(err.Error(), "findings newer") {
				t.Fatalf("new finding did not invalidate approval: %v", err)
			}
		})
	}
	// Issue #40 drill: one aborted review and one target branch change. Each
	// round records its HEAD, live base, checks, outcome and next action, and
	// a later run can tell which evidence still applies.
	t.Run("review rounds hand over through an aborted review and a target branch change", func(t *testing.T) {
		gate, task, log := seed(t)
		task.dispatch = &draftDispatch{Model: "writer", Head: "before"}
		gate.reviewerModel = "critic"
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		const moved = "dddddddddddddddddddddddddddddddddddddddd"
		verdict := func(approved bool, reason string) draftReadyReview {
			return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: reason}
		}
		var timingLog bytes.Buffer
		at := time.Unix(1000, 0)
		timer := &loopTiming{out: &timingLog, now: func() time.Time { return at }}
		timer.beginPR(104)
		ctx := context.WithValue(ctx, timingKey{}, timer)
		round := func(t *testing.T, review func(context.Context, draftReadyCandidate, string) (draftReadyReview, error)) (string, error) {
			t.Helper()
			var out bytes.Buffer
			ok, err := gate.accept(ctx, task, review, &out)
			if ok {
				t.Fatal("the drill round was accepted")
			}
			return out.String(), err
		}
		// Round 1: the reviewer asks for a fix.
		if _, err := round(t, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			return verdict(false, "handoff drops the saved receipt"), nil
		}); err == nil {
			t.Fatal("rejection not reported")
		}
		// The repair task resubmits the candidate from its own task directory.
		repair := &genericPRTask{dir: t.TempDir(), phase: prDraft, number: 104, pane: task.pane}
		if err := os.WriteFile(filepath.Join(repair.dir, readyCandidateFile),
			[]byte(fmt.Sprintf(`{"pr":104,"head_sha":%q,"base_sha":%q}`, head, base)), 0o600); err != nil {
			t.Fatal(err)
		}
		task = repair
		// Rounds 2 and 3: the review is interrupted twice the same way.
		interrupted := errors.New("independent reviewer in pane %40 returned without a verdict")
		out, err := round(t, func(_ context.Context, _ draftReadyCandidate, findings string) (draftReadyReview, error) {
			if !strings.Contains(findings, "Earlier review rounds") || !strings.Contains(findings, "round 1 needs_fix") ||
				!strings.Contains(findings, "fix required at this HEAD") {
				t.Fatalf("reviewer did not receive the earlier rounds: %q", findings)
			}
			return draftReadyReview{}, interrupted
		})
		if !errors.Is(err, interrupted) || !strings.Contains(out, "review round 2 aborted at HEAD eeeeeeeeeeee, base bbbbbbbbbbbb") ||
			!strings.Contains(out, "missing evidence: the independent review verdict") || strings.Contains(out, "same way") {
			t.Fatalf("aborted round not reported at once: %v\n%s", err, out)
		}
		out, err = round(t, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			return draftReadyReview{}, interrupted
		})
		if !errors.Is(err, interrupted) || !strings.Contains(out, "review rounds 2 and 3 failed the same way (aborted); check the shared handoff flow") {
			t.Fatalf("repeated failure not reported: %v\n%s", err, out)
		}
		// Round 4: the target branch moves while the reviewer works.
		out, err = round(t, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			at = at.Add(2 * time.Minute)
			t.Setenv("TMUXAI_GATE_BASE", advanced)
			return verdict(true, "verified"), nil
		})
		if err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") || !strings.Contains(out, "review round 4 revision_changed") {
			t.Fatalf("base change not recorded: %v\n%s", err, out)
		}
		if !strings.Contains(out, "round=4 HEAD="+head+" base="+base+" review=2m0s outcome=revision_changed") {
			t.Fatal(out)
		}
		rounds, err := gate.reviewRounds()
		if err != nil || len(rounds) != 4 {
			t.Fatalf("rounds = %+v, %v", rounds, err)
		}
		if r := rounds[0]; r.Dispatch == nil || r.Dispatch.Model != "writer" || r.Dispatch.Head != "before" || r.ReviewerModel != "critic" || r.PRURL != prURL {
			t.Fatalf("missing review attribution: %+v", r)
		}
		for i, want := range []struct {
			outcome  reviewOutcome
			missing  string
			repeated bool
		}{
			{outcome: reviewNeedsFix},
			{outcome: reviewAborted, missing: "the independent review verdict"},
			{outcome: reviewAborted, missing: "the independent review verdict", repeated: true},
			{outcome: reviewRevisionChanged},
		} {
			got := rounds[i]
			if got.Round != i+1 || got.PR != 104 || got.Head != head || got.Base != base || got.Outcome != want.outcome ||
				got.Missing != want.missing || got.Repeated != want.repeated || got.Next == "" || got.Reason == "" || got.Time == "" {
				t.Fatalf("round %d = %+v", i+1, got)
			}
		}
		// Reviewers no longer report checks; only the runner records them, and
		// only for a round that passed.
		for _, got := range rounds {
			if len(got.ReportedChecks) != 0 || got.VerifiedChecks != nil {
				t.Fatalf("checks recorded for a round that did not pass: %+v", rounds)
			}
		}
		if !strings.Contains(rounds[2].Next, "shared handoff flow") {
			t.Fatalf("repeated round lacks the handoff check: %q", rounds[2].Next)
		}
		// Round 5: the Draft agent resubmits for the new base and it passes.
		if err := os.WriteFile(filepath.Join(task.dir, readyCandidateFile),
			[]byte(fmt.Sprintf(`{"pr":104,"head_sha":%q,"base_sha":%q}`, head, advanced)), 0o600); err != nil {
			t.Fatal(err)
		}
		current := draftReadyCandidate{PR: 104, Head: head, Base: advanced}
		ok, err := gate.accept(ctx, task, func(_ context.Context, _ draftReadyCandidate, findings string) (draftReadyReview, error) {
			if !strings.Contains(findings, "round 4 revision_changed") || !strings.Contains(findings, "superseded: live base is now cccccccccccc") {
				t.Fatalf("reviewer cannot tell superseded evidence: %q", findings)
			}
			at = at.Add(3 * time.Minute)
			approved := true
			return draftReadyReview{draftReadyCandidate: current, Approved: &approved, Reason: "verified at the new base"}, nil
		}, &timingLog)
		if !strings.Contains(timingLog.String(), "round=5 HEAD="+head+" base="+advanced+" review=3m0s outcome=passed") || !strings.Contains(timingLog.String(), "current ready elapsed=0s total=5m0s") {
			t.Fatal(timingLog.String())
		}
		if !ok || err != nil {
			t.Fatalf("accept = %v, %v", ok, err)
		}
		if _, err := os.Stat(log); err != nil {
			t.Fatalf("Ready mutation: %v", err)
		}
		if rounds, err := gate.reviewRounds(); err != nil || len(rounds) != 5 ||
			!slices.Equal(rounds[4].VerifiedChecks, []string{"test", "CI / repo verification"}) {
			t.Fatalf("passed round lacks its verified checks: %+v, %v", rounds, err)
		}
		// A later run reads the record against the live revision.
		t.Setenv("TMUXAI_GATE_DRAFT", "false")
		restarted, err := newDraftReadyGate(prURL, 104)
		if err != nil {
			t.Fatal(err)
		}
		var report bytes.Buffer
		restarted.out = &report
		if phase, err := restarted.poll(ctx, false); phase != prReady || err != nil {
			t.Fatalf("poll = %s, %v", phase, err)
		}
		if text := report.String(); !strings.Contains(text, "review=unknown") ||
			!strings.Contains(text, "round 5 passed at HEAD eeeeeeeeeeee, base cccccccccccc") ||
			!strings.Contains(text, `verified checks: "test", "CI / repo verification"`) ||
			!strings.Contains(text, "reusable: same HEAD and live base") || !strings.Contains(text, "round 1 needs_fix") ||
			!strings.Contains(text, "superseded: live base is now cccccccccccc") {
			t.Fatalf("handoff report = %q", text)
		}
		if _, err := restarted.poll(ctx, false); err != nil || strings.Count(report.String(), "earlier review rounds") != 1 {
			t.Fatalf("history repeated on every poll: %v\n%s", err, &report)
		}
		// The target branch moves after Ready: the passed round needs re-verification.
		t.Setenv("TMUXAI_GATE_BASE", moved)
		moving, err := newDraftReadyGate(prURL, 104)
		if err != nil {
			t.Fatal(err)
		}
		report.Reset()
		moving.out = &report
		if _, err := moving.poll(ctx, false); err == nil || !strings.Contains(err.Error(), "changed phase, HEAD or live base") {
			t.Fatalf("moved base kept the approval: %v", err)
		}
		if text := report.String(); !strings.Contains(text, "review=unknown") ||
			!strings.Contains(text, "round 5 passed") || !strings.Contains(text, "re-verify: live base is now dddddddddddd") {
			t.Fatalf("handoff report after the base moved = %q", text)
		}
	})
	// A reviewer approval whose required checks did not pass is no verified
	// evidence: the next reviewer must not see those checks as reusable.
	t.Run("review rounds do not reuse checks the runner could not verify", func(t *testing.T) {
		gate, task, _ := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		approve := func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			approved := true
			return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: "looks good"}, nil
		}
		t.Setenv("TMUXAI_GATE_REQUIRED", `[{"Name":"test","Bucket":"pending"}]`)
		var out bytes.Buffer
		if ok, err := gate.accept(ctx, task, approve, &out); ok || err == nil || !strings.Contains(err.Error(), "verify Ready checks") {
			t.Fatalf("accept = %v, %v", ok, err)
		}
		rounds, err := gate.reviewRounds()
		if err != nil || len(rounds) != 1 || rounds[0].Outcome != reviewAborted || rounds[0].VerifiedChecks != nil {
			t.Fatalf("rounds = %+v, %v", rounds, err)
		}
		t.Setenv("TMUXAI_GATE_REQUIRED", `[{"Name":"test","Bucket":"pass"}]`)
		ok, err := gate.accept(ctx, task, func(ctx context.Context, seen draftReadyCandidate, findings string) (draftReadyReview, error) {
			history := findings[strings.Index(findings, "Earlier review rounds"):]
			if !strings.Contains(history, "round 1 aborted") || !strings.Contains(history, "verified checks: none") ||
				!strings.Contains(history, "not verified: review this HEAD again; missing evidence: passing results for the checks GitHub reports") ||
				strings.Contains(history, "reusable:") || strings.Contains(history, "reusable except") {
				t.Fatalf("unverified checks offered as reusable: %q", history)
			}
			return approve(ctx, seen, findings)
		}, io.Discard)
		if !ok || err != nil {
			t.Fatalf("accept = %v, %v", ok, err)
		}
	})
	t.Run("review rounds keep a bounded history", func(t *testing.T) {
		gate, _, _ := seed(t)
		for i := 0; i < maxReviewRounds+3; i++ {
			if err := gate.recordReviewRound(reviewRound{Head: head, Base: base, Outcome: reviewNeedsFix, Reason: fmt.Sprintf("finding %d", i), Next: "fix"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		rounds, err := gate.reviewRounds()
		if err != nil || len(rounds) != maxReviewRounds || rounds[0].Round != 4 || rounds[len(rounds)-1].Round != maxReviewRounds+3 {
			t.Fatalf("rounds = %d, %v", len(rounds), err)
		}
		if rounds[len(rounds)-1].Repeated {
			t.Fatal("different findings were reported as the same failure")
		}
		info, err := os.Stat(gate.reviewRoundsPath())
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("record mode = %v, %v", info, err)
		}
	})
	classified := func(approved bool, reason string, severity reviewSeverity, scope reviewScope) func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
		return func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: reason, Severity: severity, Scope: scope}, nil
		}
	}
	// repairTask models the repair task the runner sends after a rejection: it
	// resubmits the candidate from its own task directory, so the next accept
	// reviews a new submission instead of reusing the recorded rejection.
	repairTask := func(t *testing.T, task *genericPRTask) *genericPRTask {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(task.dir, readyCandidateFile))
		if err != nil {
			t.Fatal(err)
		}
		next := &genericPRTask{dir: t.TempDir(), phase: prDraft, number: task.number, pane: task.pane}
		if err := os.WriteFile(filepath.Join(next.dir, readyCandidateFile), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return next
	}
	t.Run("a non-blocking finding is recorded as a follow-up and does not hold the Draft", func(t *testing.T) {
		gate, task, log := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		ok, err := gate.accept(ctx, task, classified(false, "800 percent signs per path inflate the list", reviewMinor, reviewEdgeCase), &out)
		if !ok || err != nil {
			t.Fatalf("accept = %v, %v", ok, err)
		}
		if _, err := os.Stat(log); err != nil {
			t.Fatalf("Ready mutation: %v", err)
		}
		if !strings.Contains(out.String(), "non-blocking finding (minor, edge_case)") {
			t.Fatalf("follow-up not reported: %q", &out)
		}
		rounds, err := gate.reviewRounds()
		if err != nil || len(rounds) != 1 || rounds[0].Outcome != reviewPassed || !rounds[0].FollowUp ||
			rounds[0].Severity != reviewMinor || rounds[0].Scope != reviewEdgeCase || !strings.Contains(rounds[0].Reason, "800 percent") {
			t.Fatalf("rounds = %+v, %v", rounds, err)
		}
		if findings, _, err := gate.findings(); err != nil || findings != "" {
			t.Fatalf("a follow-up was saved as a blocking finding: %q, %v", findings, err)
		}
		if summary := rounds[0].summary(head, base); !strings.Contains(summary, "passed with a non-blocking follow-up (minor, edge_case)") {
			t.Fatalf("summary = %q", summary)
		}
	})
	t.Run("a passed review comments its follow-up on the PR", func(t *testing.T) {
		tests := []struct {
			name        string
			review      func(context.Context, draftReadyCandidate, string) (draftReadyReview, error)
			commentFail bool
			wantComment []string
			wantOut     string
		}{
			{
				name:   "non-blocking finding",
				review: classified(false, "leading ## still renders as a heading", reviewMinor, reviewEdgeCase),
				wantComment: []string{"pr comment https://github.com/owner/repo/pull/104 --body", "non-blocking follow-up", "HEAD: `" + head + "`",
					"Severity and scope: minor, edge_case", "Finding: leading ## still renders as a heading"},
			},
			{name: "no finding", review: classified(true, "looks good", "", "")},
			{
				name:        "comment fails",
				review:      classified(false, "leading ## still renders as a heading", reviewMinor, reviewEdgeCase),
				commentFail: true,
				wantOut:     "could not comment the review follow-up on the PR; it stays in the review record",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				gate, task, log := seed(t)
				t.Setenv("TMUXAI_GATE_COMMENT_FAIL", strconv.FormatBool(tt.commentFail))
				if err := gate.beginDraft(); err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if ok, err := gate.accept(ctx, task, tt.review, &out); !ok || err != nil {
					t.Fatalf("accept = %v, %v", ok, err)
				}
				comment, err := os.ReadFile(log + ".comment")
				if len(tt.wantComment) == 0 {
					if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("unexpected comment %q, %v", comment, err)
					}
				}
				for _, want := range tt.wantComment {
					if !strings.Contains(string(comment), want) {
						t.Fatalf("comment = %q, want %q", comment, want)
					}
				}
				if !strings.Contains(out.String(), tt.wantOut) {
					t.Fatalf("output = %q, want %q", &out, tt.wantOut)
				}
			})
		}
	})
	// A rerun at the persisted review cap must not hand the Draft back to an
	// agent: the PR waits for a person before anyone can repair or push again.
	t.Run("a rerun at the review round limit sends no Draft task", func(t *testing.T) {
		for _, limit := range []int{2, 0} {
			t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
				gate, _, _ := seed(t)
				if err := gate.beginDraft(); err != nil {
					t.Fatal(err)
				}
				for _, reason := range []string{"cmd/a.go drops a finding", "cmd/b.go drops another"} {
					if err := gate.recordReviewRound(reviewRound{Head: head, Base: base, Outcome: reviewNeedsFix, Reason: reason, Next: "fix"}, nil); err != nil {
						t.Fatal(err)
					}
				}
				bin := t.TempDir()
				calls := filepath.Join(bin, "calls")
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("TMUXAI_TEST_TMUX_CALLS", calls)
				const shim = `#!/bin/sh
printf '%s\n' "$*" >> "$TMUXAI_TEST_TMUX_CALLS"
exit 1
`
				if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(shim), 0o700); err != nil {
					t.Fatal(err)
				}
				options := prLoopOptions{GenericPrompts: true, StablePolls: 1, PollInterval: time.Millisecond, MaxActions: 20,
					DraftPane: "%137", ReadyPane: "%138", DraftCommand: "/pr-ready {pr}", ReadyCommand: "/pr-review {pr}",
					TaskReceiptTimeout: 250 * time.Millisecond, MaxReviewRounds: limit}
				var out bytes.Buffer
				err := runPRBatch(ctx, options, []int{104}, nil, &out)
				data, _ := os.ReadFile(calls)
				var escalation *reviewEscalation
				if limit == 0 {
					// Without a limit the runner goes on to deliver the task;
					// the fake tmux makes that delivery fail.
					if errors.As(err, &escalation) || len(data) == 0 || !strings.Contains(out.String(), "draft -> %137") {
						t.Fatalf("an unlimited rerun did not reach Draft delivery: %v\n%s", err, &out)
					}
					return
				}
				if !errors.As(err, &escalation) || !strings.Contains(err.Error(), "--max-review-rounds 2 is reached") {
					t.Fatalf("runPRBatch = %v\n%s", err, &out)
				}
				// Delivery resolves the pane through tmux first, so no tmux call
				// means no Draft task reached the agent.
				if len(data) != 0 {
					t.Fatalf("a Draft task was delivered at the review round limit: %s\n%s", data, &out)
				}
			})
		}
	})
	// A follow-up must survive a round that aborts after the verdict, for
	// example on a pending check, so the person who reruns still has it.
	for _, tc := range []struct{ name, required, queryError string }{
		{"pending", `[{"Name":"test","Bucket":"pending"}]`, ""},
		{"query failure", "", "HTTP 502: Bad Gateway"},
	} {
		t.Run("a follow-up survives a Ready check "+tc.name, func(t *testing.T) {
			gate, task, _ := seed(t)
			if err := gate.beginDraft(); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMUXAI_GATE_REQUIRED", tc.required)
			t.Setenv("TMUXAI_GATE_CHECKS_ERROR", tc.queryError)
			finding := "800 percent signs per path inflate the list"
			if ok, err := gate.accept(ctx, task, classified(false, finding, reviewMinor, reviewEdgeCase), io.Discard); ok || err == nil ||
				!strings.Contains(err.Error(), "verify Ready checks") {
				t.Fatalf("accept = %v, %v", ok, err)
			}
			rounds, err := gate.reviewRounds()
			if err != nil || len(rounds) != 1 || rounds[0].Outcome != reviewAborted || !rounds[0].FollowUp ||
				rounds[0].FollowUpFinding != finding || !strings.Contains(rounds[0].Reason, "verify Ready checks") {
				t.Fatalf("rounds = %+v, %v", rounds, err)
			}
			data, err := os.ReadFile(gate.reviewRoundsPath())
			if err != nil || !strings.Contains(string(data), `"follow_up_finding": "`+finding+`"`) {
				t.Fatalf("record = %s, %v", data, err)
			}
			t.Setenv("TMUXAI_GATE_REQUIRED", `[{"Name":"test","Bucket":"pass"}]`)
			t.Setenv("TMUXAI_GATE_CHECKS_ERROR", "")
			ok, err := gate.accept(ctx, task, func(ctx context.Context, seen draftReadyCandidate, findings string) (draftReadyReview, error) {
				if !strings.Contains(findings, "round 1 aborted with a non-blocking follow-up (minor, edge_case)") ||
					!strings.Contains(findings, "follow-up finding: "+finding) {
					t.Fatalf("rerun lost the follow-up: %q", findings)
				}
				return classified(true, "looks good", "", "")(ctx, seen, findings)
			}, io.Discard)
			if !ok || err != nil {
				t.Fatalf("rerun accept = %v, %v", ok, err)
			}
		})
	}
	t.Run("the review round limit stops the loop for a person", func(t *testing.T) {
		gate, task, log := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		gate.maxReviewRounds = 2
		reject := classified(false, "the change drops a verified finding", reviewMajor, reviewInScope)
		var rejection *draftReadyRejection
		if _, err := gate.accept(ctx, task, reject, io.Discard); !errors.As(err, &rejection) {
			t.Fatalf("first round: %v", err)
		}
		task = repairTask(t, task)
		_, err := gate.accept(ctx, task, reject, io.Discard)
		var escalation *reviewEscalation
		if !errors.As(err, &escalation) || errors.As(err, &rejection) || !strings.Contains(err.Error(), "--max-review-rounds 2 is reached after 2 consecutive blocking review rounds") {
			t.Fatalf("second round: %v", err)
		}
		reviewed := false
		_, err = gate.accept(ctx, repairTask(t, task), func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			reviewed = true
			return reject(ctx, candidate, "")
		}, io.Discard)
		if !errors.As(err, &escalation) || reviewed {
			t.Fatalf("a used-up limit started another review: reviewed = %v, err = %v", reviewed, err)
		}
		rounds, err := gate.reviewRounds()
		if err != nil || len(rounds) != 2 || rounds[0].Escalated || !rounds[1].Escalated ||
			!strings.Contains(rounds[0].Next, "The Draft agent resolves") ||
			!strings.HasPrefix(rounds[1].Next, "A person takes over") || strings.Contains(rounds[1].Next, "Draft agent") ||
			!strings.Contains(rounds[1].Next, "a rerun at this limit stops again") {
			t.Fatalf("the stopping round did not record the takeover: %+v, %v", rounds, err)
		}
		if summary := rounds[1].summary(head, base); !strings.Contains(summary, "next: A person takes over") ||
			!strings.Contains(summary, "[a person takes over at this HEAD]") {
			t.Fatalf("summary = %q", summary)
		}
		gate.maxReviewRounds = 0
		if ok, err := gate.accept(ctx, repairTask(t, task), classified(true, "verified", "", ""), io.Discard); !ok || err != nil {
			t.Fatalf("disabled limit: accept = %v, %v", ok, err)
		}
		if _, err := os.Stat(log); err != nil {
			t.Fatalf("Ready mutation: %v", err)
		}
	})
	// The saved history keeps maxReviewRounds entries; a larger limit must
	// still be reached from the count each round carries.
	t.Run("the review round limit outlives the trimmed history", func(t *testing.T) {
		gate, task, _ := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		limit := maxReviewRounds + 1
		gate.maxReviewRounds = limit
		for i := 1; i < limit; i++ {
			if err := gate.recordReviewRound(reviewRound{Head: head, Base: base, Outcome: reviewNeedsFix, Reason: fmt.Sprintf("finding %d", i), Next: "fix"}, nil); err != nil {
				t.Fatal(err)
			}
			if i%10 == 0 {
				// Aborted rounds neither count nor end the streak.
				if err := gate.recordReviewRound(reviewRound{Head: head, Base: base, Outcome: reviewAborted, Reason: "pane closed", Missing: "verdict", Next: "rerun"}, nil); err != nil {
					t.Fatal(err)
				}
			}
		}
		rounds, err := gate.reviewRounds()
		if err != nil || len(rounds) != maxReviewRounds || blockingCount(rounds) != limit-1 || len(blockingStreak(rounds)) >= limit-1 {
			t.Fatalf("saved %d rounds, count %d, %v", len(rounds), blockingCount(rounds), err)
		}
		_, err = gate.accept(ctx, task, classified(false, "finding at the limit", reviewMajor, reviewInScope), io.Discard)
		var escalation *reviewEscalation
		if !errors.As(err, &escalation) || !strings.Contains(err.Error(), fmt.Sprintf("--max-review-rounds %d is reached after %d consecutive", limit, limit)) {
			t.Fatalf("limit %d never escalated: %v", limit, err)
		}
		if err := gate.reviewRoundsExhausted(); !errors.As(err, &escalation) {
			t.Fatalf("a rerun at the limit continued: %v", err)
		}
		// A passed round ends the streak and resets the saved count.
		if err := gate.recordReviewRound(reviewRound{Head: head, Base: base, Outcome: reviewPassed, Reason: "ok", Next: "ready"}, nil); err != nil {
			t.Fatal(err)
		}
		if rounds, err := gate.reviewRounds(); err != nil || blockingCount(rounds) != 0 || gate.reviewRoundsExhausted() != nil {
			t.Fatalf("a passed round did not reset the count: %v", err)
		}
	})
	// Round 9 of #83: the live base saved an approval invalidated by a newer
	// finding as needs_fix. Such a row is read as findings_changed, while a
	// reviewer rejection saved by the live base still counts.
	t.Run("a live-base row for an invalidated approval is not a blocking review", func(t *testing.T) {
		gate, task, log := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		write := func(reason string) {
			t.Helper()
			data := fmt.Sprintf(`[{"round":1,"time":"2026-12-01T00:00:00Z","pr":104,"head_sha":%q,"base_sha":%q,"outcome":"needs_fix","reason":%q,"next_action":"fix"}]`, head, base, reason)
			if err := atomicReplaceFile(gate.reviewRoundsPath(), []byte(data)); err != nil {
				t.Fatal(err)
			}
		}
		gate.maxReviewRounds = 1
		write("PR #104 has findings newer than its reviewed Draft candidate")
		rounds, err := gate.reviewRounds()
		if err != nil || len(rounds) != 1 || rounds[0].Outcome != reviewFindingsChanged || blockingCount(rounds) != 0 {
			t.Fatalf("rounds = %+v, %v", rounds, err)
		}
		reviewed := false
		if ok, err := gate.accept(ctx, task, func(ctx context.Context, seen draftReadyCandidate, findings string) (draftReadyReview, error) {
			reviewed = true
			return classified(true, "verified", "", "")(ctx, seen, findings)
		}, io.Discard); !ok || err != nil || !reviewed {
			t.Fatalf("the old row forced a takeover: accept = %v, reviewed = %v, err = %v", ok, reviewed, err)
		}
		if _, err := os.Stat(log); err != nil {
			t.Fatalf("Ready mutation: %v", err)
		}
		write("cmd/a.go drops a finding")
		if err := gate.reviewRoundsExhausted(); err == nil {
			t.Fatal("a reviewer rejection saved by the live base no longer counts")
		}
	})
	t.Run("an unclassified rejection still blocks", func(t *testing.T) {
		gate, task, _ := seed(t)
		if err := gate.beginDraft(); err != nil {
			t.Fatal(err)
		}
		var rejection *draftReadyRejection
		if _, err := gate.accept(ctx, task, classified(false, "missing classification", "", ""), io.Discard); !errors.As(err, &rejection) {
			t.Fatalf("accept: %v", err)
		}
		if _, err := gate.accept(ctx, repairTask(t, task), classified(false, "bad classification", reviewMinor, "cosmetic"), io.Discard); !errors.As(err, &rejection) {
			t.Fatalf("accept: %v", err)
		}
	})
	t.Run("a reviewer upholding a disputed finding stops for a person", func(t *testing.T) {
		const rebuttal = "Finding cmd/a.go:3 does not hold: the cache is cleared on every dispatch"
		for _, tc := range []struct {
			name     string
			dispute  string
			upholds  bool
			escalate bool
		}{
			{name: "the reviewer upholds the disputed finding", dispute: rebuttal, upholds: true, escalate: true},
			{name: "the reviewer rejects on another finding", dispute: rebuttal},
			{name: "no dispute", upholds: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gate, task, _ := seed(t)
				if err := gate.beginDraft(); err != nil {
					t.Fatal(err)
				}
				var rejection *draftReadyRejection
				if _, err := gate.accept(ctx, task, classified(false, "cmd/a.go:3 keeps a stale cache", reviewMajor, reviewInScope), io.Discard); !errors.As(err, &rejection) {
					t.Fatalf("first accept: %v", err)
				}
				task = repairTask(t, task)
				report := fmt.Sprintf(`{"pr":104,"head_sha":%q,"base_sha":%q,"disputed":%q}`, head, base, tc.dispute)
				if err := os.WriteFile(filepath.Join(task.dir, readyCandidateFile), []byte(report), 0o600); err != nil {
					t.Fatal(err)
				}
				var seen string
				_, err := gate.accept(ctx, task, func(_ context.Context, c draftReadyCandidate, findings string) (draftReadyReview, error) {
					seen = findings
					approved := false
					return draftReadyReview{draftReadyCandidate: c, Approved: &approved, Reason: "cmd/a.go:3 still keeps a stale cache; the clear runs after the read",
						Severity: reviewMajor, Scope: reviewInScope, UpholdsDisputed: tc.upholds}, nil
				}, io.Discard)
				if got := strings.Contains(seen, "The Draft agent disputes a saved finding") && strings.Contains(seen, rebuttal); got != (tc.dispute != "") {
					t.Fatalf("reviewer saw the rebuttal = %v: %q", got, seen)
				}
				var escalation *reviewEscalation
				if errors.As(err, &escalation) != tc.escalate {
					t.Fatalf("escalate = %v, err = %v", tc.escalate, err)
				}
				rounds, rerr := gate.reviewRounds()
				if rerr != nil || len(rounds) != 2 || rounds[1].Escalated != tc.escalate {
					t.Fatalf("rounds = %+v, %v", rounds, rerr)
				}
				if !tc.escalate {
					if !errors.As(err, &rejection) {
						t.Fatalf("err = %v", err)
					}
					return
				}
				comment := escalation.personComment("needs-human")
				for _, want := range []string{"disagree on a finding", rebuttal, "the clear runs after the read"} {
					if !strings.Contains(comment, want) {
						t.Errorf("comment lacks %q: %q", want, comment)
					}
				}
			})
		}
	})
	t.Run("a scope review decides the scope at the third rejection in the same code", func(t *testing.T) {
		redesign := scopeVerdict{Decision: scopeRedesign, Reason: "Issue 42 requires correct attribution", Redesign: &redesignPlan{
			RootCause: "receipt inferred from current dispatch", Owner: "dispatch recorder", Repair: "save the original dispatch ID",
		}}
		for _, tc := range []struct {
			name       string
			verdict    scopeVerdict
			err        error
			escalate   bool
			baseMoves  bool
			wantHint   string
			unwantHint string
		}{
			{name: "narrow stops for a person", verdict: scopeVerdict{Decision: scopeNarrow, Reason: "Remove the dispatch cache; read attempts each time; track caching in a follow-up"}, escalate: true},
			{name: "keep carries the reason to the repair", verdict: scopeVerdict{Decision: scopeKeep, Reason: "Issue 42 requires resuming paused dispatches"},
				wantHint: "Issue 42 requires resuming paused dispatches", unwantHint: "Scope check:"},
			{name: "redesign guides repair", verdict: redesign, wantHint: "recommends redesign", unwantHint: "Scope check:"},
			{name: "redesign discarded after base change", verdict: redesign, baseMoves: true},
			{name: "insufficient evidence falls back to Draft", verdict: scopeVerdict{Decision: scopeInsufficient, Reason: "missing trace"}, wantHint: "Scope check:"},
			{name: "a failed review leaves the decision to the Draft agent", err: errors.New("reviewer returned without a verdict"), wantHint: "Scope check:"},
			{name: "a person's pause stops before the round is recorded", err: &personPause{pr: 1, label: "needs-human"}},
			{name: "a verdict for a base that moved during the review is discarded", verdict: scopeVerdict{Decision: scopeNarrow, Reason: "Remove the dispatch cache"}, baseMoves: true},
			{name: "a failed review while the base moved saves no finding", err: errors.New("invalid scope review verdict"), baseMoves: true},
			{name: "a keep verdict for a base that moved is not recorded", verdict: scopeVerdict{Decision: scopeKeep, Reason: "Issue 42 requires resuming paused dispatches"}, baseMoves: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gate, task, _ := seed(t)
				if err := gate.beginDraft(); err != nil {
					t.Fatal(err)
				}
				var asked [][]reviewRound
				gate.scopeReview = func(_ context.Context, streak []reviewRound) (scopeVerdict, error) {
					asked = append(asked, streak)
					last := streak[len(streak)-1]
					v := tc.verdict
					v.PR, v.Head = last.PR, last.Head
					if tc.baseMoves {
						t.Setenv("TMUXAI_GATE_BASE", strings.Repeat("9", 40))
					}
					return v, tc.err
				}
				var out bytes.Buffer
				var err error
				for i, reason := range []string{
					"internal/inspect/attempts.go:92-106 assigns the receipt to the paused dispatch",
					"internal/inspect/workers.go:450 skips fanout receipts, so attempts.go:105 hides a dispatch",
					"internal/inspect/attempts.go:46-56 drops the planning dispatch",
				} {
					if i > 0 {
						task = repairTask(t, task)
					}
					_, err = gate.accept(ctx, task, classified(false, reason, reviewMajor, reviewInScope), &out)
					if i < 2 && len(asked) != 0 {
						t.Fatalf("scope review ran after %d rounds", i+1)
					}
				}
				if len(asked) != 1 || len(asked[0]) != scopeCheckRounds || asked[0][2].PR != gate.number || asked[0][2].Round != 3 {
					t.Fatalf("scope review input = %+v", asked)
				}
				if pause := new(personPause); errors.As(tc.err, &pause) {
					rounds, rerr := gate.reviewRounds()
					findings, _, ferr := gate.findings()
					if !errors.As(err, &pause) || rerr != nil || ferr != nil || len(rounds) != 2 || strings.Contains(findings, "drops the planning dispatch") {
						t.Fatalf("err = %v, rounds = %+v, findings = %q", err, rounds, findings)
					}
					return
				}
				if tc.baseMoves {
					var changed *draftRevisionChangedError
					rounds, rerr := gate.reviewRounds()
					findings, _, ferr := gate.findings()
					if !errors.As(err, &changed) || rerr != nil || ferr != nil || len(rounds) != 3 ||
						rounds[2].Outcome != reviewRevisionChanged || rounds[2].Escalated || rounds[2].ScopeReview != "" || rounds[2].Redesign != nil || strings.Contains(findings, "drops the planning dispatch") {
						t.Fatalf("err = %v, rounds = %+v, findings = %q", err, rounds, findings)
					}
					return
				}
				var escalation *reviewEscalation
				if tc.escalate != errors.As(err, &escalation) {
					t.Fatalf("escalate = %v, err = %v", tc.escalate, err)
				}
				rounds, rerr := gate.reviewRounds()
				if rerr != nil || len(rounds) != 3 || rounds[2].Escalated != tc.escalate {
					t.Fatalf("rounds = %+v, %v", rounds, rerr)
				}
				if tc.escalate {
					if !strings.Contains(err.Error(), "the scope review proposes narrowing the PR: Remove the dispatch cache") {
						t.Fatalf("err = %v", err)
					}
					if comment := escalation.personComment("needs-human"); !strings.Contains(comment, "Remove the dispatch cache") {
						t.Fatalf("comment lacks the proposal: %q", comment)
					}
					return
				}
				var rejection *draftReadyRejection
				if !errors.As(err, &rejection) {
					t.Fatalf("err = %v", err)
				}
				wantReason := tc.verdict.Reason
				if tc.verdict.Decision == scopeInsufficient {
					wantReason = ""
				}
				if got := rounds[2].ScopeReview; got != wantReason {
					t.Fatalf("scope review recorded = %q", got)
				}
				hint, herr := gate.repairHint()
				if plan := tc.verdict.Redesign; plan != nil {
					if rounds[2].Redesign == nil || *rounds[2].Redesign != *plan {
						t.Fatalf("recorded redesign = %+v", rounds[2].Redesign)
					}
					for _, part := range []string{wantReason, plan.RootCause, plan.Owner, plan.Repair} {
						if !strings.Contains(hint, part) {
							t.Errorf("repair hint lacks %q: %s", part, hint)
						}
					}
				}
				if herr != nil || !strings.Contains(hint, tc.wantHint) || tc.unwantHint != "" && strings.Contains(hint, tc.unwantHint) {
					t.Fatalf("repair hint = %q, %v", hint, herr)
				}
			})
		}
	})
	t.Run("System One stops a review loop that keeps hitting the same code", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			choice     string
			confidence float64
			escalate   bool
		}{
			{name: "repeating", choice: "repeating", confidence: 0.82, escalate: true},
			{name: "edge case drift", choice: "edge_case_drift", confidence: 0.7, escalate: true},
			{name: "low confidence", choice: "repeating", confidence: 0.69},
			{name: "converging", choice: "converging", confidence: 0.95},
			{name: "no advice", choice: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gate, task, _ := seed(t)
				if err := gate.beginDraft(); err != nil {
					t.Fatal(err)
				}
				var asked [][]reviewRound
				gate.convergence = func(_ context.Context, streak []reviewRound, total int) loopAdvice {
					if total != len(streak) {
						t.Errorf("total = %d for %d rounds", total, len(streak))
					}
					asked = append(asked, streak)
					return loopAdvice{choice: tc.choice, confidence: tc.confidence, text: convergenceCriteria[tc.choice]}
				}
				var out bytes.Buffer
				var err error
				for i, reason := range []string{
					"internal/inspect/attempts.go:92-106 assigns the receipt to the paused dispatch",
					"internal/inspect/workers.go:450 skips fanout receipts, so attempts.go:105 hides a dispatch",
					"internal/inspect/attempts.go:46-56 drops the planning dispatch",
				} {
					out.Reset()
					if i > 0 {
						task = repairTask(t, task)
					}
					_, err = gate.accept(ctx, task, classified(false, reason, reviewMajor, reviewInScope), &out)
					if i < 2 && len(asked) != 0 {
						t.Fatalf("System One asked after %d rounds", i+1)
					}
				}
				if len(asked) != 1 || len(asked[0]) != 3 {
					t.Fatalf("System One input = %+v", asked)
				}
				var escalation *reviewEscalation
				if tc.escalate != errors.As(err, &escalation) {
					t.Fatalf("escalate = %v, err = %v", tc.escalate, err)
				}
				if tc.escalate && !strings.Contains(err.Error(), "System One judged the review rounds as "+tc.choice) {
					t.Fatalf("err = %v", err)
				}
				var rejection *draftReadyRejection
				if !tc.escalate && !errors.As(err, &rejection) {
					t.Fatalf("err = %v", err)
				}
				rounds, rerr := gate.reviewRounds()
				if rerr != nil || len(rounds) != 3 || rounds[1].Repeated != true || rounds[2].Repeated != true || rounds[2].Escalated != tc.escalate {
					t.Fatalf("rounds = %+v, %v", rounds, rerr)
				}
				if tc.escalate {
					// The stopping round records the takeover, not another repair.
					if !strings.HasPrefix(rounds[2].Next, "A person takes over") || strings.Contains(rounds[2].Next, "case-by-case repair") ||
						strings.Contains(rounds[2].Next, "Draft agent") || strings.Contains(rounds[2].Next, "--max-review-rounds") {
						t.Fatalf("next = %q", rounds[2].Next)
					}
				} else if !strings.Contains(rounds[2].Next, "same code (internal/inspect/attempts.go)") {
					t.Fatalf("next = %q", rounds[2].Next)
				}
				if !strings.Contains(out.String(), "review rounds 2 and 3 found defects in the same code (internal/inspect/attempts.go)") {
					t.Fatalf("same-code rounds not reported: %q", &out)
				}
				hint, herr := gate.repairHint()
				if herr != nil || !strings.Contains(hint, "last 3 independent reviews each found a new defect in the same code (internal/inspect/attempts.go)") {
					t.Fatalf("repair hint = %q, %v", hint, herr)
				}
			})
		}
	})
	// Issue #84: the runner stopped after a rejection but before the repair
	// task was sent, and --observe restored the Draft task of the rejected
	// candidate.
	t.Run("a restored Draft task is not reviewed again after its rejection", func(t *testing.T) {
		reviews := 0
		verdict := func(approved bool) func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
			return func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
				reviews++
				return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: "the cap is checked after dispatch"}, nil
			}
		}
		rejected := func(t *testing.T) (*draftReadyGate, *genericPRTask, string) {
			t.Helper()
			gate, task, log := seed(t)
			if err := gate.beginDraft(); err != nil {
				t.Fatal(err)
			}
			reviews = 0
			var rejection *draftReadyRejection
			if _, err := gate.accept(ctx, task, verdict(false), io.Discard); !errors.As(err, &rejection) || reviews != 1 {
				t.Fatalf("first review: reviews = %d, err = %v", reviews, err)
			}
			if rounds, err := gate.reviewRounds(); err != nil || len(rounds) != 1 || !rounds[0].ReviewerRejected {
				t.Fatalf("the reviewer rejection is not marked: %+v, %v", rounds, err)
			}
			return gate, task, log
		}
		t.Run("same submission", func(t *testing.T) {
			gate, task, _ := rejected(t)
			restarted, err := newDraftReadyGate(prURL, 104)
			if err != nil {
				t.Fatal(err)
			}
			// With a limit of 2, the replay must not use up the second round
			// before the repair task is sent.
			restarted.maxReviewRounds = 2
			restored := &genericPRTask{dir: task.dir, phase: prDraft, number: 104, pane: task.pane}
			var out bytes.Buffer
			ok, err := restarted.accept(ctx, restored, verdict(true), &out)
			var rejection *draftReadyRejection
			if ok || !errors.As(err, &rejection) || rejection.draftReadyCandidate != candidate ||
				rejection.reason != "the cap is checked after dispatch" || reviews != 1 {
				t.Fatalf("accept = %v, reviews = %d, err = %v", ok, reviews, err)
			}
			if !strings.Contains(out.String(), "review round 1 already rejected this Draft submission at HEAD eeeeeeeeeeee") {
				t.Fatalf("skip not reported: %q", &out)
			}
			if rounds, err := gate.reviewRounds(); err != nil || len(rounds) != 1 {
				t.Fatalf("the skip recorded a round: %+v, %v", rounds, err)
			}
			if err := restarted.reviewRoundsExhausted(); err != nil {
				t.Fatalf("the replay counted toward the review round limit: %v", err)
			}
			if err := rejection.verifyDraft(ctx, restarted, testPRLoopOptions(), io.Discard); err != nil {
				t.Fatalf("the repair task cannot be sent: %v", err)
			}
		})
		// Rounds 7 and 8 of #83: a reviewer approval that met a newer finding
		// never rejected the submission. It is not reused as a rejection on
		// resume and does not count toward the review round limit, even at a
		// limit of 1.
		t.Run("a newer finding after an approval is not reused as a rejection", func(t *testing.T) {
			gate, task, log := seed(t)
			if err := gate.beginDraft(); err != nil {
				t.Fatal(err)
			}
			gate.maxReviewRounds = 1
			reviews = 0
			_, err := gate.accept(ctx, task, func(context.Context, draftReadyCandidate, string) (draftReadyReview, error) {
				reviews++
				if err := gate.recordFinding(genericPRBlocker{PR: 104, Head: head, Reason: "a finding saved during the review"}); err != nil {
					t.Fatal(err)
				}
				approved := true
				return draftReadyReview{draftReadyCandidate: candidate, Approved: &approved, Reason: "verified"}, nil
			}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "findings newer") || reviews != 1 {
				t.Fatalf("approval with a newer finding: reviews = %d, err = %v", reviews, err)
			}
			rounds, err := gate.reviewRounds()
			if err != nil || len(rounds) != 1 || rounds[0].Outcome != reviewFindingsChanged || rounds[0].ReviewerRejected ||
				rounds[0].FindingsDigest != "" || blockingCount(rounds) != 0 {
				t.Fatalf("rounds = %+v, %v", rounds, err)
			}
			restarted, err := newDraftReadyGate(prURL, 104)
			if err != nil {
				t.Fatal(err)
			}
			restarted.maxReviewRounds = 1
			restored := &genericPRTask{dir: task.dir, phase: prDraft, number: 104, pane: task.pane}
			if ok, err := restarted.accept(ctx, restored, verdict(true), io.Discard); !ok || err != nil || reviews != 2 {
				t.Fatalf("the restored submission was not reviewed again: accept = %v, reviews = %d, err = %v", ok, reviews, err)
			}
			if _, err := os.Stat(log); err != nil {
				t.Fatalf("Ready mutation: %v", err)
			}
		})
		for _, tc := range []struct {
			name   string
			change func(t *testing.T, gate *draftReadyGate, task *genericPRTask) *genericPRTask
		}{
			{name: "repair task resubmits the same candidate", change: func(t *testing.T, _ *draftReadyGate, task *genericPRTask) *genericPRTask {
				data, err := os.ReadFile(filepath.Join(task.dir, readyCandidateFile))
				if err != nil {
					t.Fatal(err)
				}
				repair := &genericPRTask{dir: t.TempDir(), phase: prDraft, number: 104, pane: task.pane}
				if err := os.WriteFile(filepath.Join(repair.dir, readyCandidateFile), data, 0o600); err != nil {
					t.Fatal(err)
				}
				return repair
			}},
			{name: "later round aborted", change: func(t *testing.T, gate *draftReadyGate, task *genericPRTask) *genericPRTask {
				if err := gate.recordReviewRound(reviewRound{Head: head, Base: base, Outcome: reviewAborted, Reason: "interrupted",
					Missing: "the independent review verdict", Next: "review again"}, nil); err != nil {
					t.Fatal(err)
				}
				return task
			}},
			// Issue #84: a finding saved after the rejection needs a fresh
			// review of the restored submission.
			{name: "a newer finding was saved", change: func(t *testing.T, gate *draftReadyGate, task *genericPRTask) *genericPRTask {
				rounds, err := gate.reviewRounds()
				if err != nil || len(rounds) != 1 || rounds[0].FindingsDigest == "" {
					t.Fatalf("the rejection saved no findings snapshot: %+v, %v", rounds, err)
				}
				if err := gate.recordFinding(genericPRBlocker{PR: 104, Head: head, Reason: "a distinct later finding"}); err != nil {
					t.Fatal(err)
				}
				return &genericPRTask{dir: task.dir, phase: prDraft, number: 104, pane: task.pane}
			}},
			{name: "a rejection saved without a findings snapshot", change: func(t *testing.T, gate *draftReadyGate, task *genericPRTask) *genericPRTask {
				rounds, err := gate.reviewRounds()
				if err != nil || len(rounds) != 1 {
					t.Fatalf("rounds = %+v, %v", rounds, err)
				}
				rounds[0].FindingsDigest = ""
				data, err := json.Marshal(rounds)
				if err != nil {
					t.Fatal(err)
				}
				if err := atomicReplaceFile(gate.reviewRoundsPath(), data); err != nil {
					t.Fatal(err)
				}
				return &genericPRTask{dir: task.dir, phase: prDraft, number: 104, pane: task.pane}
			}},
			{name: "new Draft assignment", change: func(t *testing.T, _ *draftReadyGate, task *genericPRTask) *genericPRTask {
				t.Setenv("TMUXAI_GATE_DRAFT_EVENT", "new-draft-event")
				return task
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gate, task, log := rejected(t)
				next := tc.change(t, gate, task)
				if ok, err := gate.accept(ctx, next, verdict(true), io.Discard); !ok || err != nil || reviews != 2 {
					t.Fatalf("accept = %v, reviews = %d, err = %v", ok, reviews, err)
				}
				if _, err := os.Stat(log); err != nil {
					t.Fatalf("Ready mutation: %v", err)
				}
			})
		}
	})
}

func TestDraftVerdictAtomicReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdict.json")
	var previous os.FileInfo
	// Two identical empty submissions are distinct, even though repeated
	// polls of either file must not consume another attempt.
	for submission := 1; submission <= 2; submission++ {
		if err := atomicReplaceFile(path, nil); err != nil {
			t.Fatal(err)
		}
		data, err := readNewTaskReport(path, maxReportSize, &previous)
		if err != nil || data == nil || len(data) != 0 {
			t.Fatalf("empty submission %d = %#v, %v", submission, data, err)
		}
		if data, err = readNewTaskReport(path, maxReportSize, &previous); err != nil || data != nil {
			t.Fatalf("reread submission %d = %#v, %v", submission, data, err)
		}
	}
}

// An older reviewer may still send "checks"; the runner ignores it and reads
// GitHub's checks itself.
func TestDraftReadyVerdictJSON(t *testing.T) {
	var verdict draftReadyReview
	if err := json.Unmarshal([]byte(`{"pr":104,"head_sha":"head","base_sha":"base","approved":true,"reason":"line","checks":[]}`), &verdict); err != nil ||
		verdict.PR != 104 || verdict.Head != "head" || verdict.Base != "base" || verdict.Approved == nil || !*verdict.Approved {
		t.Fatalf("verdict = %+v, err = %v", verdict, err)
	}
}

// publishTestDraftTask models the runner publishing a saved Draft task after
// Enter reached the recorded agent.
func publishTestDraftTask(t *testing.T, task *genericPRTask) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(task.dir, "prompt.txt"), []byte("Draft task\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

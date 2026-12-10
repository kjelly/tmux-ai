# Issue #38：pr-loop Draft 恢復與直接合併的驗收紀錄

範圍只包含 GitHub 直接合併，不含原生 Merge Queue。

## 測試版本

- 基準 commit：`eca4500`（main，含 PR #43）。
- 環境：Go 1.26.5、Linux、預設 tmux server（每個測試各自的 session）、python3 假 agent、fake `gh`。
- 重跑指令：

  ```sh
  go test ./...
  TMUXAI_LIVE_TMUX=1 go test ./cmd/ -run 'TestLive' -v -timeout 20m
  ```

## 結果

| 指令 | 結果 |
| --- | --- |
| `go test ./...` | 879 項通過（新增 live 測試因未設環境變數而略過） |
| `TMUXAI_LIVE_TMUX=1 go test ./cmd/ -run TestLive` | 全部通過，約 164 秒 |

## 案例對照

| 驗收項目 | 案例 | 證據 |
| --- | --- | --- |
| 延遲收件 → `--observe` 恢復同一份任務，不重送 | `observe resumes the delivered Draft handoff from its saved pane`、`observe retires a pending Draft task that was never published` | `cmd/pr_draft_ready_test.go`（`TestDraftReadyGate`） |
| CI 回覆、獨立審查、Ready、直接合併 | `a direct merge of the approved head does not require a queue confirmation`、`TestLivePRLoopCycleWithFakeGH` | 同上；`cmd/pr_loop_test.go` |
| 交接時前景 agent 換手 | `TestLiveRecordedPRPromptRejectsChangedForegroundGroup`、`...ReportsForegroundChangeDuringEnter`、`pane respawned during final GitHub verification` | `cmd/pr_loop_test.go`、`cmd/pr_draft_ready_test.go` |
| Draft 指派或修訂版改變 | `acknowledged handoff replaced during verification`、`assignment changed after the final pane check is refused at Ready`、`new Draft assignment clears queue confirmation` | `cmd/pr_draft_ready_test.go` |
| 暫時性 GitHub／tmux 查詢失敗，有效任務仍可恢復 | `observe resumes the delivered Draft handoff from its saved pane`（含暫時性 CI／驗收查詢失敗與舊 pane 暫時無法連線斷言）、`TestPRLoopKeepsDraftCIHandoffDuringPhaseQueryFailures` | `cmd/pr_draft_ready_test.go`、`cmd/pr_draft_ci_test.go` |
| composer 已有未送文字時，提醒不送出 | `TestLiveDraftReminderPreservesUnsentComposerText`（本次新增，真實 tmux） | `cmd/pr_draft_reminder_live_test.go` |

新增的 live 測試涵蓋兩種情況：空 composer 會收到並送出提醒；composer 已有 `half typed answer` 時，`submitDraftReminder` 回傳含 `composer` 的錯誤，畫面上沒有 `user:` 紀錄，原文字原封不動，提醒也沒有貼入。

## 限制與可重現的失敗條件

- 真實 GitHub 的端到端驗收已補做，見 [issue-38-real-github.md](issue-38-real-github.md)。本文的案例對照仍使用 fake `gh`。
- `submitDraftReminder` 先後以 `capture-pane -p -e -J` 擷取兩次，並逐位元組比對。若 agent 的畫面持續變動（例如每秒更新的計時 footer），即使輸入區是空的也會回報 `composer changed before the reminder was pasted`，提醒不會送出。這屬於保守的拒絕：閒置的 agent 不應有變動的畫面，但若有 agent 在閒置時仍重繪計時器，Draft 提醒就一直送不出去。重現方式：在 `livePane(t, "submit")` 使用的假 agent（footer 含 `%ds` 計時）上呼叫 `submitDraftReminder`。
- 提醒也要求框線包住的單列 composer 與淡色 placeholder（`prStyledComposerEmpty`）。沒有框線或沒有 placeholder 樣式的 TUI，會被視為有未送文字。

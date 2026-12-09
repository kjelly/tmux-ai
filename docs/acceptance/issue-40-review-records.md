# Issue #40：直接合併修正流程的審查與驗收紀錄

範圍只包含 GitHub 直接合併，不含原生 Merge Queue。

## 原始失敗、預期結果與驗收案例

- 原始失敗：交接修正與後續功能在同一批相依分支上推進時，目標分支前進會讓多份審查同時過期。
  獨立複驗中斷後，runner 只保存被退回的發現，接手者無法得知最後驗過哪個 HEAD 與 live base、
  跑過哪些 checks，也不知道缺了哪一項證據。
- 預期結果：每輪獨立審查都留下受審版本、已跑的案例、結論與下一個具體動作。接手者重新執行
  `pr-loop` 時，可以從紀錄判斷哪些證據沿用、哪些需要重新驗收。
- 驗收案例：一次審查中止（連續兩次，同類故障）與一次目標分支變動的演練，見下方「演練」。

## 紀錄內容

`pr-loop` 在 `${XDG_STATE_HOME:-~/.local/state}/tmux-ai/draft-ready/<PR URL 雜湊>/review-rounds.json`
寫入每輪獨立審查，保留最近 50 輪：

| 欄位 | 說明 |
| --- | --- |
| `round`、`time`、`pr` | 輪次、UTC 時間與 PR 編號 |
| `head_sha`、`base_sha`、`draft_event` | 受審的 HEAD、live base 與 Draft 指派 |
| `reported_checks`、`reported_coverage_checks` | reviewer 列出的 checks，僅為其說法，未經 runner 核實 |
| `verified_checks`、`verified_coverage_checks` | 只在 `passed` 輪次寫入：runner 已在 GitHub 核實在受審版本通過的 checks |
| `outcome` | `passed`、`needs_fix`、`revision_changed`、`aborted` |
| `reason`、`missing_evidence` | 結論或錯誤，以及中止時缺少的證據 |
| `next_action` | 接手所需的下一個具體動作 |
| `repeated` | 與上一輪以相同方式失敗 |

中止時 runner 立即印出受影響的版本與缺少的證據。連續兩輪同類失敗時，`next_action` 會先要求
檢查共用交接流程（收件回執、pane、CI 交接、GitHub 版本核對）。

## 證據沿用規則

Runner 啟動後第一次讀到 GitHub 版本時，會列出最近五輪並依 live HEAD 與 base 標示：

| 標示 | 條件 | 接手動作 |
| --- | --- | --- |
| `reusable: same HEAD and live base` | `passed`，版本相同 | 沿用 |
| `re-verify: ...` | `passed`，HEAD 或 base 已改變 | 重新獨立審查並核對 checks |
| `not verified: review this HEAD again; missing evidence: ...` | `aborted`，版本相同 | 沒有可沿用的證據；補上缺少的證據並重新獨立審查 |
| `fix required at this HEAD` | `needs_fix`，版本相同 | 先處理發現 |
| `superseded: ...` | 未通過的輪次，版本已改變 | 對新版本重新審查 |

每輪摘要列出 `verified checks`，並將 reviewer 列出但 runner 未核實的 checks 標為
`reported but not verified`。只有 `reusable` 的輪次含已核實的證據。這份紀錄只供接手判斷，轉 Ready 仍以
`approved.json` 與 GitHub 的即時核對為準。

## 演練

測試 `TestDraftReadyGate/review_rounds_hand_over_through_an_aborted_review_and_a_target_branch_change`
（`cmd/pr_draft_ready_test.go`）以 fake `gh` 執行：

1. 第 1 輪 reviewer 退回 → `needs_fix`。
2. 第 2、3 輪 reviewer 未交結論 → `aborted`，缺少 `the independent review verdict`；runner 立即印出
   HEAD 與 base，第 3 輪標上 `repeated` 並提示檢查共用交接流程。第 2 輪的 reviewer 收到第 1 輪摘要。
3. 第 4 輪審查期間目標分支前進 → `revision_changed`。
4. Draft 依新 base 重送候選，第 5 輪的 reviewer 看到前 4 輪標為 `superseded`，通過後轉 Ready。
5. 重新啟動的 runner 列出第 5 輪為 `reusable`，附上已核實的 checks；目標分支再次前進後，同一輪改標 `re-verify`，
   runner 也拒絕沿用該核准。

測試 `TestDraftReadyGate/review_rounds_do_not_reuse_checks_the_runner_could_not_verify`：reviewer 核准，
但必要 check 仍為 pending → `aborted`，`verified_checks` 為空，`reported_checks` 保留 reviewer 的名稱。下一輪
reviewer 收到的摘要標為 `not verified`，並把該 check 列為 `reported but not verified`，不含任何 `reusable` 標示。
check 通過後，下一輪通過並寫入 `verified_checks`。

## 測試版本

- 基準 commit：`9d57a4d`（main，含 PR #50）。
- 環境：Go 1.26.5、Linux。
- 重跑指令與結果：

  | 指令 | 結果 |
  | --- | --- |
  | `go test ./...` | 895 項通過 |
  | `TMUXAI_LIVE_TMUX=1 go test ./cmd/ -run TestLivePRLoop` | 19 項通過 |

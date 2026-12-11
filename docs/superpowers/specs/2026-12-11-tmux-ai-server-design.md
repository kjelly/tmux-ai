# tmux-ai server 與任務管理設計提案

終端上的 `pr-loop` 和 `issue-loop` 跟著啟動它們的 CLI 程序執行。需要離開終端時，使用者得另外維持 runner 的程序。要回頭檢查進度，也得先找出該 runner 與目前的 agent pane。提案把長時間任務交給同一位使用者的本機 server，讓 CLI 和 tmux 裡的任務管理介面可以從任何終端查看同一筆任務。

## 操作介面

在瀏覽器開啟 [互動原型](2026-12-11-tmux-ai-server-preview.html)，可以用範例資料切換任務、建立一筆排隊中的任務、查看 pane 指令、停止派工和接續。正式介面由 `tmux-ai monitor` 開啟，讀取 server 上的任務與事件。

- 任務清單顯示 ID、類型、目前的 PR 或 Issue，以及執行、等待、需要處理或完成等狀態。
- 詳情顯示 repo、工作目錄、目前階段、等待原因、下一個動作、agent 的 session/window/pane，以及審查對應的 HEAD 和 live base。
- 最近事件記錄派工、回執、CI、審查、交接和停止。進入 pane 前，用目前 tmux server 核對 pane 仍屬於該任務。

## 提交與追蹤

既有前景用法保留。加上 `--background` 時，CLI 將任務提交給 server 並回傳 Job ID。提交時記錄 repo、絕對工作目錄、tmux server、agent 與此次執行的選項。排隊期間，任務繼續使用提交時的設定。

```bash
tmux-ai server start
tmux-ai pr-loop 80 81 --repo owner/repo \
  --draft-agent claude --ready-agent codex --background
tmux-ai issue-loop 12 15 19 --repo owner/repo \
  --issue-agent codex --draft-agent claude --ready-agent codex --background
tmux-ai monitor
```

`pr-loop` 繼續使用現有 runner 的 PR 階段、CI、獨立審查與直接合併流程。`issue-loop` 依輸入順序處理 Issue。找到經 GitHub 確認的關聯 PR 後，同一筆任務接續既有 PR 流程，畫面顯示目前 Issue、其 PR 和剩餘的 Issue。

## 日常管理

| 操作 | 提案指令 | 行為 |
| --- | --- | --- |
| 查服務狀態 | `tmux-ai server status` | 顯示 server 是否在線與目前的執行中任務。 |
| 查任務 | `tmux-ai jobs list` | 顯示進度、阻塞原因與需人工確認的項目。 |
| 看事件 | `tmux-ai jobs logs J-42 --follow` | 可關閉追蹤後再重新連上。 |
| 找 agent | `tmux-ai jobs pane J-42` | 顯示已核對的 pane 位置，供使用者進去檢查。 |
| 停止派工 | `tmux-ai jobs stop J-42` | 停止派送後續工作，保留 pane 與 checkout，並標示已派出的 agent 是否仍在執行。 |
| 接續 | `tmux-ai jobs resume J-42` | 重新核對 GitHub 和 tmux，從可確認的階段繼續。 |

Server 透過目前使用者的 Unix socket 接收請求，將任務記錄和事件存到本機。派工前確認同一支 PR、pane 和可寫 checkout 的使用權，避免背景任務彼此衝突。前景 runner 若要共用資源，實作時應一併使用相同的互斥機制。

Server 重啟時把先前未結束的任務標為中斷，保留已有的 GitHub 與 agent 證據。使用者選擇接續時，先查是否已有 PR、目前 HEAD/live base 和 pane 是否仍相符，以及先前的 agent 是否還在執行。若有可能已送出提示詞但缺少回執，介面顯示需要人工確認，讓使用者檢查 pane 後再決定是否重送。

## 實作順序與驗收

1. 提供本機 server、兩個 loop 的背景提交、任務清單、事件追蹤和停止派工。驗收離開原終端後仍可從另一終端查進度，以及兩個任務競爭相同 PR、pane 或 checkout 時不會同時取得使用權。
2. 接上 monitor 和任務恢復。驗收 Issue 交接到既有 PR、server 重啟後接續，以及送出狀態不明時停在人工確認。
3. 用現有的直接合併流程驗收。對照同一個 HEAD 與 live base 的 CI 和審查證據，確認前景與背景遵循相同的流程和判斷。

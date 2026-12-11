# tmux-ai server 與任務管理

終端上的 `pr-loop` 和 `issue-loop` 跟著啟動它們的 CLI 程序執行。需要離開終端時，使用者得另外維持 runner 的程序。要回頭檢查進度，也得先找出該 runner 與目前的 agent pane。背景模式把長時間任務交給同一位使用者的本機 server，讓 CLI 和 tmux 裡的任務管理介面可以從任何終端查看同一筆任務。

## 操作介面

執行 `tmux-ai monitor` 開啟終端介面。輸入 `r` 刷新任務清單，輸入 `show ID`、`logs ID` 或 `pane ID` 查進度、runner 輸出或 pane 位置。可直接輸入 `stop ID`，以及查看保留工作後輸入 `resume ID confirmed` 或 `release ID confirmed`。用 `q` 離開。

任務清單顯示 ID、類型、狀態、目前項目、PR 階段與最近記錄的 pane。詳情另列 repo、工作目錄與停止原因。CI、審查及 HEAD 和 live base 的證據可從原有 runner 輸出或審查紀錄查看。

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

| 操作 | 指令 | 行為 |
| --- | --- | --- |
| 查服務狀態 | `tmux-ai server status` | 顯示 server 是否在線與目前的執行中任務。 |
| 查任務 | `tmux-ai jobs list` | 顯示進度、阻塞原因與需人工確認的項目。 |
| 看事件 | `tmux-ai jobs logs J-42 --follow` | 可關閉追蹤後再重新連上。 |
| 找 agent | `tmux-ai jobs pane J-42` | 顯示已核對的 pane 位置，供使用者進去檢查。 |
| 停止派工 | `tmux-ai jobs stop J-42` | 停止派送後續工作，保留 pane 與 checkout，並標示已派出的 agent 是否仍在執行。 |
| 接續 | `tmux-ai jobs resume J-42` | 重新核對 GitHub 和 tmux，從可確認的階段繼續。 |

Server 透過私有目錄下的 Unix socket 接收請求。任務、進度和 runner 輸出保存在 `${XDG_STATE_HOME:-~/.local/state}/tmux-ai/server`。會修改狀態的背景 loop 依序執行。背景工作取得獨占鎖前會等前景 loop 結束。多個前景 loop 可以同時執行。背景 runner 使用啟動 server 時的 `PATH`、GitHub 登入和其他環境設定，工作目錄、tmux 目標與 loop 選項則在提交時記錄。

每個項目完成、Ready 報告檢查過之後，worker 先把「這個項目已完成」寫進進度並清掉 Ready 任務紀錄，再移除交接目錄。Server 若在記下 worker 結果前結束，接續時會從下一個項目繼續，或在最後一個項目已完成時直接結束。

Server 重啟後保留排隊項目，將尚未報告結果的工作標為中斷。Server 意外退出時，背景 runner 偵測到連線關閉後停止派工。Runner 已開始處理項目後，如果停止或失敗，先保留佇列供使用者檢查。Runner 還沒存下任何項目進度就中斷時（例如還在等前景 loop 結束），沒有派出任何工作，不保留佇列。`--dry-run` 不派工，中斷後不保留佇列，可直接接續，執行中也不擋前景 loop。用 `jobs release ID --confirmed` 釋放佇列，或用 `jobs resume ID --confirmed` 接續。一般接續會從保存的項目重新查 GitHub，且略過該 PR 的初始派送。若中斷前任務已對目前項目送出 Ready 任務，一般接續會在讀 GitHub 前停下，列出該任務的 pane 與交接目錄。Runner 從外部無法確認 pane 裡哪個 process 是收到任務的 agent（pane、前景 process group 與 launcher 都可能在 agent 結束或被換掉後原樣留著），原 agent 也可能已寫下 GitHub 看不到的阻礙、修正交接或可合併報告，所以接續不接手這個任務，由使用者查看 agent 與報告。確認後用 `--retry` 從 GitHub 的現況繼續：PR 已合併就結束這個項目，仍在 Draft 或 Ready 就重新派發。任務因錯誤或停止結束時保留該交接目錄，供使用者檢查。已入列或已合併的 PR 不需要 pane，提交時指定的 pane 或 tmux server 已不在，`--retry` 也能接受已合併的結果。Runner 要用到 pane 時才核對這些目標（PR 在 Draft 或 Ready，或 Issue 需要啟動 agent），而且只核對那個動作要用的 pane。若 Issue 仍無關聯 PR，接續也會停下來。確認舊 agent 與保留的工作後，可用 `jobs resume ID --confirmed --retry` 允許重新派送目前項目。

用 `tmux-ai server stop` 收尾背景服務，或用 `tmux-ai server serve` 在終端前景啟動服務。歷史任務與 log 存在同一個狀態目錄，目前由使用者管理保留時間。

## 驗收案例

- 由同一 server 接收 PR 和 Issue 任務，離開提交端後仍可查詢輸出與進度。
- 會修改狀態的背景任務等候前景 loop 結束後再執行。
- 在目前項目中斷時保留進度與佇列，重啟後由使用者決定是否接續。
- Server 重啟時，中斷的 `--dry-run` 任務不擋住排隊中的任務與前景 loop。
- 中斷前已送出 Ready 任務時，接續停下並指出該任務的 pane 與交接目錄；確認後 `--retry` 從 GitHub 現況繼續。
- 接續過程核對 tmux server 與預先指定的 pane，並沿用現有 runner 的 GitHub 查詢、CI 與獨立審查。

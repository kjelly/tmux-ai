# tmux-ai server 與任務管理

終端上的 `pr-loop` 和 `issue-loop` 跟著啟動它們的 CLI 程序執行。需要離開終端時，使用者得另外維持 runner 的程序。要回頭檢查進度，也得先找出該 runner 與目前的 agent pane。背景模式把長時間任務交給同一位使用者的本機 server，讓 CLI 和 tmux 裡的任務管理介面可以從任何終端查看同一筆任務。

## 操作介面

執行 `tmux-ai monitor` 開啟終端介面。輸入 `r` 刷新任務清單，輸入 `show ID`、`logs ID` 或 `pane ID` 查進度、runner 輸出或 pane 位置。可直接輸入 `stop ID`，以及查看保留工作後輸入 `resume ID confirmed`（等同 `jobs resume ID --confirmed --retry`）或 `release ID confirmed`。用 `q` 離開。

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
| 找 agent | `tmux-ai jobs pane J-42` | 顯示最近記錄的 pane 位置，供使用者進去檢查。 |
| 停止派工 | `tmux-ai jobs stop J-42` | 停止派送後續工作，保留 pane 與 checkout，並標示已派出的 agent 是否仍在執行。 |
| 重跑 | `tmux-ai jobs resume J-42 --confirmed --retry` | 確認保留的工作後，從 GitHub 現況重跑目前項目。 |

Server 透過私有目錄下的 Unix socket 接收請求。任務、進度和 runner 輸出保存在 `${XDG_STATE_HOME:-~/.local/state}/tmux-ai/server`。會修改狀態的背景 loop 依序執行。背景工作取得獨占鎖前會等前景 loop 結束。多個前景 loop 可以同時執行。背景 runner 使用啟動 server 時的 `PATH`、GitHub 登入和其他環境設定，工作目錄、tmux 目標與 loop 選項則在提交時記錄。

Server 重啟後保留排隊項目，將尚未報告結果的工作標為中斷。Server 意外退出時，背景 runner 偵測到連線關閉後停止派工。Runner 已開始處理項目後，如果停止或失敗，先保留佇列供使用者檢查。Runner 還沒存下任何項目進度就中斷時（例如還在等前景 loop 結束），沒有派出任何工作，不保留佇列。`--dry-run` 不派工，中斷後不保留佇列，執行中也不擋前景 loop。用 `jobs release ID --confirmed` 釋放佇列。停止、失敗或中斷的任務一般用 `jobs resume ID --confirmed --retry` 接續：使用者先查看 log、保留的 pane 與 agent 工作，runner 再從 GitHub 現況重跑目前項目，就像第一次處理這個項目，不接手先前派出的 Draft 或 Ready 任務，即使任務在排隊中就被停止，提交時的 `--observe` 也不再套用。不帶 `--confirmed --retry` 的 `jobs resume` 會被拒絕並提示這個指令，例外是用 `--ready-agent` 自行啟動 Ready agent、停在 Ready 階段，而且這個任務啟動的 Ready agent 已經不在（pane 已關閉、已換成別的行程或 tmux server 已結束）的任務：server 不關 pane，直接照 `--retry` 從 GitHub 現況重跑（見 README）。Draft 階段的自動接續留待 #89。已入列或已合併的 PR 不需要 pane，提交時指定的 pane 或 tmux server 已不在，`--retry` 也能接受已合併的結果。提交時把 pane 別名解析成 pane ID，並記下每個 pane 的身分（tmux socket、server 啟動時間、pane 的 process）。Runner 的每個 tmux 指令都經過同一個核對點：指令指向這些 pane 時，先確認身分沒變；pane 被 respawn 換成別的 process 或已關閉時，不執行指令並停下，因此第一次使用（記錄、checkout）與每次送出按鍵前都會核對。Runner 要用 pane 或啟動 managed agent 前，會核對提交時的 tmux server 仍在執行；pane ID 在同一個 tmux server 的生命週期內不會重複使用，只有 server 重啟後才可能指向別的 pane。只核對提交時記錄的 server，不從之後記錄的 pane 推斷。提交時沒有 tmux server 的任務只用 managed agent，沒有自己的 pane，所以不核對 server，managed agent 在當時執行的 server 啟動；例如 managed 的 Issue pane 建好 Draft PR 後關閉、連帶結束它啟動的 server，下一個 Draft agent 會在新的 server 啟動。前景 loop 不核對 pane 身分。

背景任務需要 server 狀態目錄與其中的 runner 鎖。前景 loop 無法建立或使用它們時（例如 `XDG_STATE_HOME` 或既有的狀態目錄不可寫），背景任務也無法執行，前景 loop 照原本方式執行，不需要可寫的狀態目錄。

用 `tmux-ai server stop` 收尾背景服務，或用 `tmux-ai server serve` 在終端前景啟動服務。歷史任務與 log 存在同一個狀態目錄，目前由使用者管理保留時間。

## 驗收案例

- 由同一 server 接收 PR 和 Issue 任務，離開提交端後仍可查詢輸出與進度。
- 會修改狀態的背景任務等候前景 loop 結束後再執行。
- 在目前項目中斷時保留進度與佇列，重啟後由使用者決定是否接續。
- Server 重啟時，中斷的 `--dry-run` 任務不擋住排隊中的任務與前景 loop。
- `jobs resume` 一般須帶 `--confirmed --retry`，從 GitHub 現況重跑目前項目；自行啟動 Ready agent 的任務停在 Ready 階段、而且那個 Ready agent 已經不在時不需確認。
- 狀態目錄或 runner 鎖無法使用時，前景 loop 照常執行。
- 使用 pane 前核對提交時的 tmux server 仍在執行，並沿用現有 runner 的 GitHub 查詢、CI 與獨立審查。

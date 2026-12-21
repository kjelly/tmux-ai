# 本機 Forge 驗收

對照 [#165](https://github.com/kjelly/tmux-ai/issues/165)。在乾淨 checkout 執行，準備 Go 1.27.5、支援 merge-tree --write-tree 的 Git、tmux 3.6a 以上正式版、Python 3、Bash 和 tar。完整競態測試需要 C 編譯器。只在準備階段下載相依套件。驗收不需要模型、GitHub CLI 或帳號。

```bash
go mod download
bash scripts/accept-local-forge.sh
# 僅重跑隔離網路的本機驗收
unshare -Urn bash scripts/accept-local-forge.sh --smoke
```

全套回歸會在 loopback 建立假 HTTP 服務，需要啟用 localhost。Linux 上的 `unshare -Urn` 建立隔離的使用者與網路命名空間。若系統禁止使用，請在斷網的 VM 內執行 `bash scripts/accept-local-forge.sh --smoke`。腳本會關閉 Go 模組代理、限制 Git 只用 file transport，無法單靠這兩項阻擋所有程式連網。CI 在準備完依賴後，以獨立網路命名空間及原 runner 身分執行 `--smoke`。

| 模式 | 執行範圍 |
| --- | --- |
| 預設或 `--all` | 格式、vet、建置、全套一般與 race 測試、下列本機案例及實際 tmux |
| `--smoke` | 本機儲存與兩個入口、真實 tmux 投遞。需另外執行 A10 全套回歸 |
| `--no-tmux` | 無 socket 環境的部分驗收，明確略過真實 tmux，不算完整驗收 |

各案例使用暫存 repo。互動式 Python agent 從 PTY 讀取提示並呼叫受測 CLI。兩個本機入口各自建立專用 tmux socket 目錄，清除 Token，若呼叫 gh 替身即失敗。預覽另用 tmux 替身偵測任何 pane 操作。腳本清理自己的暫存目錄，不清理原工作區。中止後請先確認沒有殘留的測試程序。

## 判定表

| 項目 | 代表案例 | 驗收證據 |
| --- | --- | --- |
| A1 | TestInitSharedAndIsolated、TestLocalLinkedWorktrees | 多次 init 的 repo ID 相同，兩個 linked worktree 共用留言，另一 repo 同號 Issue 無留言 |
| A2 | TestLocalPreviewAndPublication | 兩入口顯示本機目標及下一步，前後 DB、refs 和 worktree 相同，未使用 tmux 或 gh |
| A3 | TestLocalIssueHandoff、TestLiveDeliveryLocalIssue | 從 Issue 到實際合併，僅關閉指定項目，保留原有修改，取回結果可快轉 |
| A4 | TestLocalPRFlow、TestLiveDeliveryLocalPR | Draft 與 Ready 各退回一次，檢查兩輪審查、更新後的 head、merge OID 和冪等重跑 |
| A5 | TestMergeMovedRef、TestMergeConflict、TestMergeCompetingPRs、TestLocalPRChangedBaseAndChecks | 分支移動、衝突及競爭無覆寫，base 更新強制重審 |
| A6 | TestClaimProcesses、TestClaimPhaseBounds、TestClaimCommitBusy、TestLocalIssueRestart、TestLiveDeliveryLocalStartupLease | 跨程序只送一次，鎖定、取消、重啟和慢啟動時保留或回收正確的認領 |
| A7 | TestMergeRestart、TestLocalBackupRestore | 子程序於 intent、git、sqlite 三處退出後各重啟兩次，操作 ID 和 OID 不變。冷還原後比對 SQLite 和 ledger 原始內容、全部 refs、記錄及 git fsck |
| A8 | TestLocalChecks、TestCheckAttempts、TestLocalPRChangedBaseAndChecks | 未設定時跳過，必要檢查失敗或逾時會阻擋，重跑成功可繼續，換版失效 |
| A9 | TestLocalPreviewAndPublication、TestForgeSessionAndReviewIdentity、TestLocalPRReceiptRecovery、TestLocalIssueAmbiguous | 選單、stdin、錯誤旗標、未知編號、後端隔離、恢復與歧義處理 |
| A10 | 全套 go test 及 race | 包含 TestManualMergeLabelRequiresCurrentReviewAndSuccessfulMutation、TestPRTaskReceiptWarnsAndAcceptsLateReceipt、TestPRLoopNetworkBackoff、TestIssueLoopWaitForDraftPRDeadlineDuringBackoff 和 TestPRLoopCustomSkillsAndDryRun |

保留腳本開頭的 Git commit、實際工具版本及結束狀態。每次暫存 repo 的 OID 可能不同，請以同一次輸出的 head、base、merged 或 target 交叉比對。失敗時保留案例名與日誌，先釐清原任務狀態，勿重送 Enter 或強推。操作和還原步驟見 [README](../../README.md#本機-issue-與-pr)。

## #165 總驗收紀錄

受測版本與當時的 `origin/main` 均為 `834c17e948bd5bc4b58541e411aa8645421e0f32`。使用 Go 1.27.5、Git 2.53.0、tmux 3.8。下列 OID 來自測試建立的暫存 repo，與 tmux-ai 本身的版本分開記錄。

### A1–A9 本機驗收

依上方判定表執行 `--smoke` 的三組測試。暫存目錄改放在本次任務目錄下。前兩組在無外網的沙箱執行。沙箱禁止建立 tmux socket，因此另以 seccomp 限制只能建立 Unix socket，重跑 `TMUXAI_LIVE_TMUX=1 go test -count=1 -v ./cmd -run '^TestLiveDelivery'`。兩階段均清除 Token、停用模組代理，並用會記錄呼叫的 gh 替身。

- A1、A2、A9 通過。兩個 linked worktree 共用資料，另一個 repo 的同號 Issue 隔離。兩個入口的預覽未改動 refs、資料或 worktree，未操作 pane。選單、stdin、錯誤輸入和後端識別均通過。
- A3、A4 通過。互動式 agent 從 Issue 建立 Draft，經獨立審查後合併，僅關閉指定 Issue。既有 Draft 和 Ready 各退回修正一次，新 HEAD 通過審查後合併。兩者重跑後仍各有兩輪審查，合併 OID 不變。
- A5、A8 通過。head 或 base 移動、衝突與競爭合併均未覆寫新版本。必要檢查失敗或逾時後可重跑，base 更新後重新審查。
- A6 通過。跨程序認領、SQLite 鎖定、取消和兩入口中斷恢復均通過。實際 pane 延遲 35 秒啟動仍能完成任務，另一例超過 32 秒啟動期限後可重新派工。
- A7 通過。下表最後三列為強制中斷點。寫入意圖後 Git 仍在原 base，更新 Git 後 SQLite 尚未結案，完成 SQLite 後兩者一致。每例重啟兩次都沿用原操作 ID，bare base、完成 ref 和 PR 合併 OID 一致。冷備份還原也通過。

| 入口或中斷點 | 受審 HEAD | live base | 合併 OID |
| --- | --- | --- | --- |
| Issue | `2ed9cbb6558c13cf0b0c7e09f18bfdccb8d850d5` | `dd2b01223a7a1c6157985f1b700906f5fed55772` | `0d32c4efd23080809dfce1757e5431dd92fb51d2` |
| Draft | `d31bf158e2a0dbcb3f60d43cad68220b0ca7c829` | `11fb2adc335a3c9a8164094407c941d763ac09b1` | `c372c5e7faafec57f211678af89d74b91e08a98e` |
| Ready | `589f5690e48b10f466ad8dab03f25eb4df5e0bcf` | `68eedf3ae97cfa01c3ce0f1b53bb56baaad82e60` | `149070e88e826a49e82ca63bae263c0914dc0ab9` |
| intent | `3d6b5a12b0e1ea89a6dee899163345ef8b025df0` | `04c2ba895ea8194e5cf6115b483cc79eb65ba845` | `6f1b8ee5eb0336db1203be9003601a03b8b77eb1` |
| git | `3d6b5a12b0e1ea89a6dee899163345ef8b025df0` | `04c2ba895ea8194e5cf6115b483cc79eb65ba845` | `6f1b8ee5eb0336db1203be9003601a03b8b77eb1` |
| sqlite | `d70c3569645b7cf6f38f996dbc72f3fc190941cf` | `04c2ba895ea8194e5cf6115b483cc79eb65ba845` | `14290fc56ab7ad835416b0f07d99ee12909bd269` |

### A10 全套回歸

以 `GOMAXPROCS=2` 執行。`gofmt -l .` 未列出檔案，`go vet -p 2 ./...`、`go build -p 2 -o /dev/null .`、`go test -p 2 -count=1 ./...` 和 `go test -p 2 -race -count=1 ./...` 全部通過。這組測試允許假 HTTP 服務使用 localhost。

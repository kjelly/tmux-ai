# 本機 PR 的審查與檢查證據

本頁說明 #171 提供的 Go 介面，供後續本機 runner 與直接合併流程使用。這一版尚未加入 CLI 設定或自動派工。

## 讀取目前版本

1. 使用 `store.CurrentRevision(ctx, pr)` 取得 repo ID、PR 編號及兩個裸儲存庫分支的當前 commit。PR 建立時記下的 OID 只代表當時版本。
2. 使用 `readLocalEvidence(ctx, store, rev, specs)` 讀取審查輪次與最新檢查結果。任一分支推進會讓舊版本查詢回傳 `ErrRevisionChanged`，取得新版本後需重新審查與檢查。
3. 審查沿用本機 PR 的 `review-rounds.json`。SQLite 保存檔案中的輪次與版本對應，每次讀取從現有紀錄重建索引，避免沿用已裁剪的紀錄。已跑案例、結論與下一步沿用原始輪次，審查者自行回報的結果與程式驗證的檢查分開。
4. 每個 `CheckResult.Blocks()` 表示該檢查是否阻擋此版本。合併時仍需驗證授權，並在同一 Git ref transaction 核對預期 HEAD 與 base，避免查完證據後版本再變動。

## 執行本機檢查

呼叫端只應傳入使用者明確指定的本機設定。不得從 Issue、留言、PR 或待審分支探索指令。例如，以下程式可在本機明確選用 Go 標準測試。

```go
specs := []localforge.CheckSpec{{
    Name: "unit", Argv: []string{"/usr/local/go/bin/go", "test", "./..."},
    Required: true, Timeout: 2 * time.Minute,
}}
err := runLocalChecks(ctx, store, rev, specs)
```

- 空清單直接返回，不等待 Actions。名稱必須唯一，執行檔須為絕對路徑，逾時必須大於零。執行過程不主動展開 shell、模板或儲存庫指令。
- 每次執行在獨立的暫存 clone 檢出指定 HEAD。為避免修改使用者 worktree，clone 不使用硬連結，結束後移除。此方式需要額外磁碟空間。指令仍以本機使用者權限執行，可連網及讀取環境變數。測試工具可能執行專案程式碼，請只在信任的環境中選用。
- SQLite 保存命令、版本、退出碼與逾時狀態。標準輸出及錯誤檔位於 Git common directory 下的 `tmux-ai-forge/check-logs/`。參數與日誌會被保留，請避免提供機密資料。
- 指令失敗與逾時會記入結果。選用檢查僅供診斷，必要檢查尚未完成、失敗或逾時會阻擋。每個名稱取最新開始的一次，舊執行晚完成也不會蓋掉新結果。改變命令、必要性或時限需重新跑。命令無法啟動或遭訊號終止時退出碼為 -1。
- 無法準備工作區、讀寫資料或上層取消時，呼叫端應處理回傳錯誤。執行中斷而未記錄完成的必要檢查仍會阻擋，重跑成功後可解除。

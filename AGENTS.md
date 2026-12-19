# tmux-ai agent 指引

## 使用情境：一人使用的工具

- tmux-ai 是給一個人使用的工具。作者、審查者與合併者通常是同一個人和同一個 GitHub 帳號，審查與實作由不同的 coding agent 分工，沒有其他團隊成員可以核准、補權限或維護 repo 設定。
- 設計功能或審查時，不要假設有團隊流程、管理員權限或第二個帳號。GitHub 不允許核准自己的 PR，所以 tmux-ai 的獨立審查就是正式審查紀錄。

## tmux 版本相容性

- 最低支援 **tmux 3.6a**，對應 Ubuntu 26.04 LTS 提供的套件版本。開發、審查與驗收適用於 tmux 3.6a 及更新版本。只在更舊版本重現的問題列為範圍外。 [README 需求](README.md#需求)

## 內建提示詞與 runner 的流程條件

- 內建提示詞與 runner 不得要求超出 GitHub 實際會擋下的流程條件。只有在 GitHub 會拒絕合併時，才把該條件當成阻礙，例如必要 checks 未通過、合併衝突，或 GitHub 回報的 merge 錯誤。
- 不要求、也不等待 GitHub approve，不查詢 branch protection 或 ruleset 設定，不額外檢查覆蓋率、code scanning 等規則；這些由 GitHub 在合併時判斷。也不要因為審查者的環境跑不了測試、讀不到設定或權限不足，就退回已有 CI 證據的版本。
- 要新增任何流程條件，須先在 issue 說明 GitHub 在直接合併時會如何擋下它，並附上重現案例。

## issue-loop 與 pr-loop 的共用機制

- 修改任一 loop 時，先追查另一個 loop 的對應入口與交接路徑。兩者相同的行為共用一份實作，只有階段特有的判斷留在各自的呼叫端。
- GitHub 唯讀輪詢共用 [錯誤分類與指數退避](cmd/github_query_retry.go)。重試須遵守取消與階段期限，保留原有 agent 和名額。恢復後先取得最新狀態，不得因查詢失敗重送 Enter、重複派工或重放寫入操作。
- 修改共用機制時，在兩個 loop 的入口驗證相同故障與恢復情境。若行為必須不同，在 PR 說明差異與原因。

## GitHub PR 工作範圍

- 以 GitHub PR 的直接合併流程作為開發與驗收範圍。只有任務明確要求時，才新增、擴充、修復或測試 GitHub 原生 Merge Queue 的支援。
- 審查新發現及既有紀錄時，將只會在 GitHub 原生 Merge Queue 觸發的問題註記為範圍外，並繼續驗收直接合併流程。若問題也會影響直接合併，請提供直接合併的重現案例並修正。
- `tmux-ai` 以 `merge-queue` label 辨識的流程依 [README](README.md) 現有規格處理。

## 修正流程的審查與驗收紀錄

- 開工時在 PR 說明記錄直接合併的原始失敗、預期結果和驗收案例。基礎交接修正先整合；診斷、提醒等後續功能各自開 PR 驗收。
- 每輪審查或複驗都記下受審的 HEAD、live base、已跑的案例、結論（通過、需修正、版本已變、審查中止）及下一個具體動作。`pr-loop` 的獨立審查會自動寫入 `review-rounds.json`，格式見 [README](README.md)。
- 同類故障連續兩輪重現時，先檢查共用交接流程，再決定下一輪的修正範圍。審查中止時立即回報受影響的版本和缺少的證據。
- 目標分支變動後，只沿用在相同 HEAD 與 live base 驗過的證據，其餘重新驗收。範例見 [issue #40 驗收紀錄](docs/acceptance/issue-40-review-records.md)。

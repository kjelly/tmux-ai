# tmux-ai agent 指引

## GitHub PR 工作範圍

- 以 GitHub PR 的直接合併流程作為開發與驗收範圍。只有任務明確要求時，才新增、擴充、修復或測試 GitHub 原生 Merge Queue 的支援。
- 審查新發現及既有紀錄時，將只會在 GitHub 原生 Merge Queue 觸發的問題註記為範圍外，並繼續驗收直接合併流程。若問題也會影響直接合併，請提供直接合併的重現案例並修正。
- `tmux-ai` 以 `merge-queue` label 辨識的流程依 [README](README.md) 現有規格處理。

## 修正流程的審查與驗收紀錄

- 開工時在 PR 說明記錄直接合併的原始失敗、預期結果和驗收案例。基礎交接修正先整合；診斷、提醒等後續功能各自開 PR 驗收。
- 每輪審查或複驗都記下受審的 HEAD、live base、已跑的案例、結論（通過、需修正、版本已變、審查中止）及下一個具體動作。`pr-loop` 的獨立審查會自動寫入 `review-rounds.json`，格式見 [README](README.md)。
- 同類故障連續兩輪重現時，先檢查共用交接流程，再決定下一輪的修正範圍。審查中止時立即回報受影響的版本和缺少的證據。
- 目標分支變動後，只沿用在相同 HEAD 與 live base 驗過的證據，其餘重新驗收。範例見 [issue #40 驗收紀錄](docs/acceptance/issue-40-review-records.md)。

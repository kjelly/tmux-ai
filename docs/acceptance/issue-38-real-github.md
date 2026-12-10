# Issue #38：真實 GitHub 端到端驗收紀錄

範圍只包含 GitHub 直接合併，不含原生 Merge Queue。本文補上 [issue-38-draft-recovery.md](issue-38-draft-recovery.md)
列為限制的一項：用真實 GitHub 測試 PR 跑完整流程。

## 測試版本與環境

- tmux-ai：main `23656d3`（binary `544efd9`，含 #54 信任選單、#68 更新選單、#55、#58、#62 的修正）。
- 環境：預設 tmux server、真實 Claude Code（Draft agent）與真實 Codex（獨立審查與 Ready agent）、真實 GitHub（`kjelly/tmux-ai`）。
- 測試 PR 的 base 是專用分支 `e2e/38-base`，不是 `main`：直接合併只會進入該分支，`main` 沒有任何變動
  （驗收後以 `compare main...e2e/38-base` 確認 `main` 沒有落後）。驗收後刪除 `e2e/38-base`。
- 這個 repo 沒有 CI，GitHub 對 head 不回報任何 check，所以 `verified_checks` 為空：驗證了「沒有 CI 的 repo 可以通過」。
- 指令（案例 A 的第 1、2 步只差 `--task-receipt-timeout 1s` 與 `--observe`）：

  ```sh
  tmux-ai pr-loop <PR> --repo kjelly/tmux-ai --draft-agent claude --ready-agent codex --generic-prompts --wait-draft-ci
  ```

## 案例 A：延遲收件 → `--observe` 恢復 → 審查 → Ready → 直接合併（PR #71）

| 步驟 | 結果 |
| --- | --- |
| `--task-receipt-timeout 1s` 啟動 | agent 在 runner 逾時之後才建立 `received`。Runner 停止並印出 `saved Draft handoff; rerun with --observe to resume`，exit 1 |
| `--observe` 重跑 | 印出 `observing draft; initial command skipped`、`resumed Draft handoff from pane %1656`，**沒有重送任務** |
| 任務送達次數 | Draft agent 封存的對話中，使用者訊息只有 1 則，含 `Read the entire tmux-ai PR task` 的只有 1 則（05:28:30） |
| 獨立審查 | 第 1 輪 `passed`，HEAD `56a26f9`、base `23656d3`（`review-rounds.json`） |
| Ready、合併 | 轉 Ready 後由 Ready agent 直接合併，`MERGED` 進 `e2e/38-base`（`0d6f31e`） |

## 案例 B：審查進行中 HEAD 改變，舊結論不被採用，重跑可接續（PR #72）

| 步驟 | 結果 |
| --- | --- |
| 獨立審查開始後，由另一處推送新 commit | HEAD `3ee9370` → `d59f045` |
| Runner 的反應 | 第 1 輪記為 `revision_changed`（`expected draft at HEAD 3ee9370e9127`），exit 1；**沒有轉 Ready、沒有合併**，PR 仍是 Draft |
| 重跑時的紀錄 | 第 1 輪標為 `[superseded: HEAD is now d59f0455a9ac]`，`next`：丟棄這一輪的證據，對現行 HEAD 重新獨立審查 |
| 重新審查 | 第 2 輪 `passed`，HEAD `d59f045`；轉 Ready，合併進 `e2e/38-base`（`4f7a24f`） |

## 意外發現：全新目錄的信任提示（#54 的真實驗證）

案例 A 第一次在全新的複製目錄執行時，Claude Code 顯示資料夾信任提示。Runner 依 #54 的設計停止：
`agent is waiting for a manual confirmation (folder trust prompt); the pane was kept and the PR prompt was not sent`，
任務沒有送進信任選單。之後改在已信任的開發目錄執行。

## 其他真實流程中的證據（2026-12-10，非刻意注入）

| 驗收項目 | 實際發生 | 結果 |
| --- | --- | --- |
| Draft 指派或修訂版改變 | tmux-ai #67：Draft agent 在 runner 派送退回意見之前已推上新 commit | Runner 拒絕派送：`PR #67 changed phase, HEAD or live base ... has a new Draft assignment`，重跑後 runner 對新 HEAD 重新送審（該輪因其他理由被退回，與 HEAD 變動無關） |
| 未經驗收的 Ready | hufu #125 舊流程留下 Ready 的 PR | Runner 拒絕：`became ready without an accepted Draft candidate; return it to Draft and rerun`，退回 Draft 重跑後通過 |
| Ready agent 發現問題 | tmux-ai #65、hufu #126 | Ready agent 退回 Draft，修正後重新審查再合併 |

## 仍只有本機測試的項目

下列項目與 GitHub 無關或難以在真實 PR 上穩定重現，仍由本機 live 測試涵蓋（見 [issue-38-draft-recovery.md](issue-38-draft-recovery.md)），
本次沒有用真實 GitHub 重做：

- 交接時前景 agent 換手（`TestLiveRecordedPRPromptRejectsChangedForegroundGroup` 等）。
- 暫時性 GitHub 或 tmux 查詢失敗後，有效任務仍可恢復。
- composer 已有未送文字時，提醒不送出（`TestLiveDraftReminderPreservesUnsentComposerText`，真實 tmux）。

## 重現

```sh
git push origin main:refs/heads/e2e/38-base
# 在該分支上開 Draft PR，base 指向 e2e/38-base，再依「測試版本與環境」的指令執行
```

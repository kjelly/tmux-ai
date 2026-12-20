# 本機 PR 迴圈

先初始化本機 forge、發布 head 並建立 PR。執行下列命令，將 agent 名稱換成自己的互動式程式或預設設定。

```sh
tmux-ai pr-loop 1 --forge local --dry-run
tmux-ai pr-loop 1 --forge local --agent codex --reviewer-agent claude
```

- 每個階段用獨立 tmux session 和固定 OID 的 detached worktree。預設由 Ready 程式另開工作階段獨立審查。程式以互動式模式啟動，需要能在工作目錄呼叫 tmux-ai。此入口不接管預先啟動的 pane。
- 審查者將判定寫在提示指定的本機回執。runner 寫入 review-rounds.json。退回時由 Draft agent 修正並透過 pr publish 更新 head，換版後重新審查。通過後依 [本機檢查設定](local-forge-evidence.md) 驗證。必要檢查失敗會停止，修正後重跑。Draft 由 agent 標為 Ready，Ready 由另一工作階段執行 pr merge。
- 自訂 --draft-command 與 --ready-command 須成對提供，只替換 {pr}。自訂程式須自行履行對應修正、發布、轉 Ready 或合併工作。獨立審查與合併驗證仍會執行。
- 中斷後用原命令重跑。認領租約為 30 秒。未到期的任務拒絕重派，過期後核對回執與實際版本。結果不明時保留現場並停止，請先檢視輸出的 session、worktree 和回執，確認原任務結果。--observe 只接續有認領的任務。已合併版本重跑不再派工。
- 實際工作階段可能在寫入結果後繼續輸出，保留供人工檢查。確認程式已結束、修改皆已發布後，才從私有 bare repo 用 git worktree remove 移除乾淨的工作目錄。

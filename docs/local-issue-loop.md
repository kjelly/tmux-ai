# 本機 Issue 交接至 PR

在已有 commit 的儲存庫、tmux 3.6a 以上的環境執行。將 `codex` 換成已安裝的互動式 agent 指令或預設名稱。請確認 agent 可在 PATH 中找到同一版 `tmux-ai`。

```sh
tmux-ai forge init --base main
tmux-ai issue create --forge local --title '修正解析錯誤' --body '加入空白輸入的回歸測試'
tmux-ai issue-loop 1 --forge local --dry-run
tmux-ai issue-loop 1 --forge local --agent codex
```

範例假設新建 Issue 的編號為 1。可用 `--issue-agent` 覆寫實作階段的指令。Git 與協作資料只用本機儲存庫，agent 或使用者設定的檢查可能自行連網。

- 尚無對應 PR 時，runner 從本機 bare base 建立隔離的 detached worktree，交由 agent 實作、測試、提交、執行 `pr publish` 及 `pr create --draft --closes 1`。這些命令均明確選用 `--forge local`。
- 單一開啟中的 `closes` 關聯會沿用既有 Draft 或 Ready PR，直接進入共用的 [PR 審查與合併](local-forge-evidence.md)。`references` 和內文提及的編號不會觸發交接或關閉。
- 有多筆候選時會列出 PR 編號並停止。先用 `tmux-ai pr view NUMBER --forge local` 檢查關聯，確認唯一候選後再執行。已關閉的 Issue 會跳過。
- 中斷後重跑同一個 `issue-loop` 命令。若已有執行者持有租約，先檢查原本的 tmux session 和 worktree。租約到期且已有關聯 PR 時會接續，沒有足夠完成證據時會停止，不會重新送出 Enter。

## 取回結果

合併更新私有 bare repo，原 checkout 保留原狀。確認目前為乾淨的 `main` 分支，使用明確的本機來源取回結果。分歧時 `--ff-only` 會停止。

```sh
bare="$(git rev-parse --path-format=absolute --git-common-dir)/tmux-ai-forge/repo.git"
test "$(git branch --show-current)" = main &&
  test -z "$(git status --porcelain)" &&
  git fetch --no-tags -- "$bare" refs/heads/main &&
  git merge --ff-only --no-autostash --no-overwrite-ignore FETCH_HEAD
```

## 重現驗收

```sh
go test -race -count=1 ./cmd -run '^TestLocalIssue' -v
TMUXAI_LIVE_TMUX=1 go test -count=1 ./cmd -run '^TestLiveDeliveryLocalIssue$' -v
```

第一組使用兩個 runner 與獨立 SQLite 連線，涵蓋認領競爭、重啟、多候選和實際合併。第二組使用 tmux 和 Python 互動式假 agent，不需模型帳號。

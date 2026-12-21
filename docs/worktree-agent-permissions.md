# 在新 Git worktree 啟動 coding agent

2026-12-21，以 Linux、同一使用者、一般非 bare 主倉庫 `main/` 和同層 `linked/` 為準。判準是從外部用 `git worktree add` 建好目錄，再進去啟動 CLI，是否需要另行確認新資料夾。主倉庫可預先信任，未關閉工具權限。登入、模型請求和後續工具核准分開看。此結果不涵蓋從 bare repo 建立的 worktree。

## 實測結果

使用隔離的 HOME 和 tmux，未送出模型任務。先在沒有信任紀錄的環境觀察，再只設定主倉庫信任，沒有接受 linked 目錄的提示。

| CLI | 新 worktree 的互動啟動 | 限制 |
| --- | --- | --- |
| Codex 0.179.0 | 主倉庫已信任就通過 | 未信任時顯示 Folder access，明列信任套用到 main。測試使用本機 provider 設定。 |
| Claude Code 2.1.353 | 主倉庫已信任就通過 | 未信任時顯示 Trust this repository，指向 main，Opened from 指向 linked。使用測試認證與本機端點。[工具權限](https://code.claude.com/docs/en/permissions) |
| OpenCode 2.5.1 | `opencode --standalone` 在未預授權目錄直接進入輸入畫面 | 一般模式因背景服務連接埠被占用而未驗證。存取外部路徑仍可能詢問。[權限設定](https://opencode.ai/docs/permissions/) |
| Pi 1.10.0 | 有 `.agents/skills` 時出現 Trust project folder | 本機 Node 無法啟動，改用 Bun 執行已安裝的 Pi CLI。 |
| agy 1.6.1 | 未確認 | 隔離環境停在登入。 |

## Git 寫入另測

一般 shell 在 linked 可寫檔、`git add` 和 `git commit`。同一位置使用 `codex sandbox` 的 `workspace-write`，排除 `/tmp` 和 `$TMPDIR` 額外寫入權以模擬一般專案路徑，能寫工作檔，但 `git add` 建立 `main/.git/worktrees/linked/index.lock` 時收到 `Read-only file system`。這種設定下要另行授權才能完成提交。其他 CLI 未測工具內提交。

[Git 的 worktree 目錄配置](https://git-scm.com/docs/git-worktree#_details)將 index 放在主倉庫的管理目錄中。排查時可執行 `git rev-parse --git-path index` 和 `git rev-parse --git-common-dir` 查看實際位置。

## 其他 CLI 的文件證據

[Gemini CLI](https://geminicli.com/docs/cli/trusted-folders/) 的資料夾信任功能依文件預設關閉，啟用後要確認路徑是否涵蓋新目錄。[GitHub Copilot CLI](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-command-reference) 的 `--trust-folder` 適用於單次非互動工作，不授予工具或路徑權限。這兩者本次未取得可判讀的互動啟動畫面。

## Pi（`pi`）

**互動模式可能停在信任提示。** 本 repo 有 `.agents/skills`，符合 Pi 的提示條件。單有 `AGENTS.md` 或 Git 的 `.git` 指標檔不會觸發。預設 `ask` 下，若命令列與擴充套件都未指定決定，Pi 會查找 `~/.pi/agent/trust.json`，採用目前目錄或其祖先中最近的決定。若只信任主 checkout，位於其目錄樹外的同層 worktree 仍可能詢問。[Pi 專案信任規則](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/security.md#understand-project-trust)

`pi -p`、JSON、RPC 不顯示內建信任提示。沒有適用決定時，預設略過受保護的專案資源，可能少載入 skills。可用 `--approve` 或 `--no-approve` 指定本次選擇。這項決定控制資源載入，Git 共用目錄能否寫入仍取決於程序的作業系統權限。[Pi 非互動模式與權限](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/security.md#project-trust-without-an-interactive-prompt)

## Oh My Pi（`omp`）

**依官方說明，預設開啟 repo 就會載入專案設定、擴充、hooks、工具與 MCP 設定。** 文件沒有列出新 worktree 必須先確認資料夾信任的步驟。`omp` 是互動介面，`omp -p` 單次執行後離開，兩者都應先確認專案來源可信。`--no-extensions` 只略過自動探索的擴充，無法據此判斷共用 Git 目錄的寫入權限。[omp 啟動模式與信任模型](https://github.com/can1357/oh-my-pi/blob/main/README.md#project-inputs-and-trust)

## Google Antigravity CLI（`agy`）

**互動啟動可能要求信任工作區。** Google 明示 CLI 有獨立的啟動提示，不能套用 App 的信任紀錄或觸發條件。`agy` 和 `agy -i` 都是互動模式，`agy -p` 才是非互動模式。官方文件未說明同層 worktree 是否沿用主 checkout 的信任、`-p` 如何處理未信任目錄，或沙箱是否允許寫入工作區外的 Git 共用目錄。這三項需依安裝版本實測。[Google 工作區信任](https://antigravity.google/docs/workspace-trust/) · [CLI 啟動模式](https://antigravity.google/docs/getting-started/?tab=cli) · [CLI 參數](https://antigravity.google/docs/cli/reference/)

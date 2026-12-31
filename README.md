# tmux-ai

在 tmux 中派工給 coding agent，從 GitHub Issue 實作、建立 Draft PR，到獨立審查、修正與合併。已有 PR 時可直接從 `pr-loop` 接手。

tmux-ai 是一人使用的工具：`pr-loop` 與 `issue-loop` 預設作者、審查者與合併者共用同一個 GitHub
帳號，以 tmux-ai 的獨立審查作為審查紀錄，不要求 GitHub approve，也只以 GitHub 實際會擋下合併的條件（例如必要 checks）作為阻礙。

---

## 目錄

- [需求](#需求)
- [安裝](#安裝)
- [快速開始](#快速開始)
  - [Loop 常用短參數](#loop-常用短參數)
- [全域設定](#全域設定)
- [指令參考](#指令參考)
  - [forge init](#forge-init)
  - [list](#list--查看目前-tmux-狀態)
  - [processes](#processes--找出執行中的-tmux-ai)
  - [sessions](#sessions--查看-loop-session-清理候選)
  - [agent-sessions](#agent-sessions--查閱與恢復受管理-agent-的原生對話)
  - [alias](#alias--pane-別名管理)
  - [ask](#ask--直接問-pane-裡的-agent)
  - [follow](#follow--即時串流-pane-輸出)
  - [背景任務](#背景任務--server--monitor)
  - [tasks](#tasks--loop-任務狀態投影)
  - [stats](#stats--比較模型的-draft-審查結果)
  - [loop](#loop--選擇處理-issue-或-pr)
  - [pr-loop](#pr-loop--依-pr-狀態派工)
  - [issue-loop](#issue-loop--逐一實作-issue-並處理-pr)
- [Target 語法](#target-語法)
- [開發與測試](#開發與測試)

---

## 需求

- Go 1.27.5+
- tmux 3.6a+（以 `tmux -V` 確認版本）
- GitHub loop 需要已登入的 GitHub CLI（`gh`）。本機 loop 需要支援 `git merge-tree --write-tree` 的 Git。實際派工皆需要 coding agent。
- 使用 System One 或 `follow --then` 時，需設定可用的 Ollama 服務與模型。

---

## 安裝

```bash
git clone https://github.com/kjelly/tmux-ai
cd tmux-ai
go build -o tmux-ai .

# 移到 PATH
mv tmux-ai ~/bin/
# 或
sudo mv tmux-ai /usr/local/bin/
```

在 Git checkout 內執行上述建置時，Go 會把 commit 資訊寫入執行檔。使用 `tmux-ai --version` 查看完整的 commit SHA；建置時若有未提交的變更，SHA 會加上 `-dirty`。沒有 Git 建置資訊時會顯示 `unknown`。

指令執行失敗時會顯示錯誤並以非零狀態結束。可用 `tmux-ai --help` 或 `tmux-ai <指令> --help` 查看用法。

---

## 快速開始

### 本機快速開始

使用已有 commit 的工作區。下例假設基底是 `main`，新 Issue 編號是 1。把 `codex` 改成已安裝的互動式 agent 指令或設定中的名稱。請先確認 agent 的 PATH 能找到同一版 `tmux-ai`。

```bash
tmux-ai forge init --base main
git config --local tmux-ai.forge local
tmux-ai issue create --title '修正空輸入' --body '增加回歸測試'
tmux-ai issue-loop 1 --dry-run
tmux-ai issue-loop 1 --agent codex
```

已有本機 PR 時可直接接手，例如 `tmux-ai pr-loop 1 --forge local --agent codex`。兩個入口共用認領、獨立審查和合併流程。合併只更新私有 bare repo，原工作區不會自動切換。見[本機操作與備份](#本機-issue-與-pr)。

### GitHub 快速開始

在目標 repository 的乾淨 checkout 中，將下方的 repository、編號和 agent 換成自己的設定。先用 `-n`（`--dry-run`）預覽派工，確認後移除該旗標執行。

```bash
# 從 Issue 開始
tmux-ai issue-loop 12 -R owner/repo -A codex -n

# 或直接接手已有的 PR
tmux-ai pr-loop 80 -R owner/repo -A codex -n
```

### Loop 常用短參數

`issue-loop` 和 `pr-loop` 的短參數區分大小寫。例如 `-A codex` 直接指定 agent，`-a` 開啟互動選單。

| 用途 | 短參數 | 長參數 |
|------|--------|--------|
| 指定 GitHub repository | `-R` | `--repo` |
| 從檔案讀取編號 | `-f` | `--file` |
| 共用 agent、互動選擇 agent | `-A`、`-a` | `--agent`、`--select-agents` |
| Draft 修正、Ready 處理 | `-d`、`-r` | `--draft`、`--ready` |
| Issue 實作（僅 `issue-loop`） | `-i` | `--issue` |
| 預覽、背景執行 | `-n`、`-b` | `--dry-run`、`--background` |
| 接續首筆任務、監看 pane | `-o`、`-w` | `--observe`、`--watch` |
| 使用專用 clone、等待 Draft CI | `-I`、`-c` | `--isolated`、`--wait-ci` |
| 輪詢間隔、階段逾時 | `-p`、`-t` | `--poll`、`--phase-timeout` |
| Draft 獨立審查連續阻擋上限（預設 6 輪） | `-m` | `--max-review-rounds` |

舊長參數仍可使用，YAML 設定鍵維持原名。角色旗標省略 `-agent`，例如 `--draft-agent` 和
`--draft-agent-mode` 可寫成 `--draft` 和 `--draft-mode`。內建獨立審查用 `--reviewer`，
補充審查的 `--review-agent` 和 `--review-agent-mode` 則改稱 `--extra-review` 和 `--extra-review-mode`。
`--isolated-checkout`、`--wait-draft-ci`、`--watch-pane`、`--poll-interval` 分別簡化為
`--isolated`、`--wait-ci`、`--watch`、`--poll`。

在終端機執行時，每則訊息前會有彩色標記：`━━` 新項目、`▶` 派工、`…` 等待、`✓` 完成、`!` 警告、`✗` 失敗、`·` 一般資訊。項目標題、完成、警告與失敗會以粗體顯示。輸出導向檔案或 pipe、使用 `--background`、設定 `TERM=dumb` 或未設定 `TERM` 時維持純文字。設定 `NO_COLOR` 會關閉樣式，互動式終端機仍會原地更新計時。

同樣在終端機執行時，runner 會把目前狀態寫進終端機標題，例如 `… [1/2] PR #80: waiting for checks`；失敗結束時標題改為 `✗` 加上錯誤訊息。在 tmux 裡這是 pane 標題 `#T`：`set-titles on` 且 `set-titles-string` 含 `#T` 時會顯示在外層終端機標題；要在狀態列看到，請在 `window-status-format` 加上 `#T`。維持純文字的情況下不會更動標題。

升級提醒：本版移除 `pingpong`、`coordinate`、`workflow`、`handoff complete`、`relay`、`schedule`、`broadcast`、`repl`、`popup`、`template`、`context`、`pipe`、`watch` 與 `run`。舊的工作流程和交接 preset 無法直接匯入 loop。請更新相關腳本與 tmux 快捷鍵。對既有 pane 送出問題可用 `ask`，追蹤輸出可用 `follow`。`follow --then` 不再自動載入 `context.md`。

---

## 全域設定

所有指令都支援以下 flags，可用環境變數設定預設值：

| Flag | 環境變數 | 預設值 | 說明 |
|------|----------|--------|------|
| `--config` | `TMUX_AI_CONFIG` | `$XDG_CONFIG_HOME/tmux-ai/config.yaml` | 使用者全域設定檔路徑 |
| `--model` | `OLLAMA_MODEL` | `gemma4:31b` | Ollama 模型名稱 |
| `--host` | `OLLAMA_HOST` | `http://localhost:11434` | Ollama 伺服器 URL |
| `--max-iterations` | — | `50` | Agent loop 最大迭代次數 |
| `--timeout` | — | `300` | 全域 timeout（秒） |
| `--verbose` | — | `false` | 顯示詳細 log |

在 Linux 上，tmux-ai 依 [XDG Base Directory](https://specifications.freedesktop.org/basedir-spec/latest/)
慣例讀取 `$XDG_CONFIG_HOME/tmux-ai/config.yaml`；未設定 `XDG_CONFIG_HOME` 時就是
`~/.config/tmux-ai/config.yaml`。可從 [`examples/config.yaml`](examples/config.yaml)
建立設定檔：

```bash
mkdir -p ~/.config/tmux-ai
cp examples/config.yaml ~/.config/tmux-ai/config.yaml
```

可設定 `model`、`host`、`max_iterations`、`timeout`、`verbose`，以及 [loop 的 agent 預設值](#loop-的-agent-預設值)和 [System One 設定](#loop-的-system-one-設定)。優先序為：
`CLI flag` > `環境變數`（模型與 host）> `使用者設定檔` > `內建預設`。

建議在 shell profile 設定常用值：

```bash
# ~/.bashrc 或 ~/.zshrc 或 ~/.config/nushell/env.nu
export OLLAMA_MODEL=qwen2.5:14b
export OLLAMA_HOST=http://localhost:11434
```

### Loop 的 agent 預設值

在 `~/.config/tmux-ai/config.yaml` 的 `agents` 定義常用指令，並在 `loop` 指定
`pr-loop` 與 `issue-loop` 的預設角色。以下範例讓 Pi 負責 Issue 實作與 Draft 修正，
Codex 負責 Ready 和範圍審查，OpenCode 負責 Draft 候選版本的獨立審查。請將 direnv 目錄改成你已授權的路徑。

```yaml
agents:
  pi-openai:
    command: direnv exec /home/me/envrc/openai pi -p {prompt}
  opencode-local:
    command: opencode run {prompt}
  omp-headless:
    command: omp -p {prompt}
  agy-headless:
    command: agy -p {prompt}
  codex:
    command: codex

loop:
  issue_agent: pi-openai
  draft_agent: pi-openai
  ready_agent: codex
  reviewer_agent: opencode-local
  scope_agent: codex
  sa_plan: auto
  sa_agent: codex
```

```bash
tmux-ai pr-loop 333
tmux-ai issue-loop 12 15
tmux-ai pr-loop 333 --agent pi-openai --dry-run
tmux-ai pr-loop 333 --reviewer opencode-local --scope codex --dry-run
tmux-ai issue-loop 12 --agent 'pi -p {prompt}' --ready codex
```

- Draft 和 Ready 依序採用個別角色旗標、`--agent`、`loop.draft_agent` 或
  `loop.ready_agent`、`loop.agent`。若兩個角色相同，只需設定 `loop.agent`。
- Issue 實作預設沿用選定的 Draft 指令與模式。可在 `loop.issue_agent` 單獨指定。
  `--agent` 會略過這個設定，`--issue` 優先於兩者。
- 內建 Draft 驗收使用 `--reviewer` 或 `loop.reviewer_agent`，範圍審查使用
  `--scope` 或 `loop.scope_agent`。兩者各自預設沿用 Ready 的指令和模式。
  只改 reviewer 時，scope 仍跟隨 Ready。`--agent` 會略過兩個角色的設定檔預設值，
  各角色的 CLI 旗標優先。`--dry-run` 會顯示這兩個角色，範圍審查只在符合觸發條件時執行。
- 以上值和 `--extra-review` 都能填 preset 名稱或啟動指令。完全符合 `agents` 中的名稱時
  才展開一次。補充審查可用 `--extra-review` 或在選單中新增。指定既有 pane 時跳過 `loop` 的 agent 預設值。
- 每個 preset 只需填 `command`。Codex、Pi、oh-my-pi、OpenCode 和 AGY 的非互動指令用 `{prompt}` 標出提示詞位置，
  例如 `pi --provider openai -p {prompt}`。互動式指令如 `codex` 直接填啟動指令。
  所有引數都寫在 `command`，例如 `opencode run {prompt} --title 審查`；沒有獨立的 `args` 欄位。
  非互動引數遵循和 CLI 旗標相同的限制。
  背景任務在提交時就會決定使用的指令與模式。請透過環境變數或 direnv 提供密鑰。

### 啟動前選擇各角色的 agent

在互動式終端機加上 `-a`（`--select-agents`），即可用內建 fzf 從設定檔的 `agents` 清單選擇。
上面的 YAML 可直接使用。

```bash
tmux-ai pr-loop 333 --select-agents --dry-run
tmux-ai issue-loop 12 15 -a
tmux-ai pr-loop -a
```

- 選單依照 `loop` 預設值和本次命令列旗標顯示各角色。直接按 Enter 確認
  `Continue with these agents` 即可沿用。若未設定 Draft 或 Ready，先選好這兩個角色。
- 用 ↑、↓ 或 Tab 移動，Enter 或 Space 選角色，再用相同按鍵選 preset。
  搜尋欄空白時，按 Backspace 可從 preset 清單返回總覽並保留原值。
  例如改選 Ready 時，未單獨指定的 reviewer 和 scope 會一起更新。
  GitHub 的 `issue-loop` 也能選實作和 SA 規劃角色，`--sa-plan off` 會隱藏規劃角色。
  用 `Add supplemental review` 可依序追加補充審查。
- 在任一畫面按 Esc 取消整次啟動。省略編號時，確認角色後才會開啟編號選單，
  用 ↑、↓ 移動、Tab 多選、Enter 確認，全程不必輸入文字。
  選擇只套用到本次批次，包含 `--background` 提交的工作，不會修改設定檔。
  使用既有 `--draft-pane` 或 `--ready-pane` 時不能搭配此旗標。
- 用選單確認 agent 或 Issue／PR 編號後，`tmux-ai` 會在派工或提交背景工作前，
  將重跑指令印到標準錯誤。例如 `Rerun: tmux-ai pr-loop 42 37 --draft codex --ready pi`。
  複製 `Rerun:` 後面的指令，在相同目錄與設定下執行，就能依原順序重跑整批，略過選單。
  前景批次出錯時，請使用錯誤訊息下方最新的 `Rerun:`。它會排除已完成的項目，
  保留延後或等待人工處理的項目。例如依序處理 42、37、51，在 37 失敗時，
  新指令只列出 37 和 51。若有可恢復的 Draft 交接，指令會把該項放在第一個並加上
  `--observe`。重跑前請確認 agent 的工作狀態。背景工作則沿用 `jobs resume`。
  指令保留明確指定的旗標，包含命令列直接傳入的 shell 指令。含機密的指令請改用設定檔 preset，
  畫面只會顯示 preset 名稱。

### Loop 的 System One 設定

在同一個 `loop` 區塊加入以下欄位，讓 `pr-loop` 和 `issue-loop` 共用設定。

```yaml
loop:
  system_one_model: clef:cloud
  # diagnose_idle_after: 45s
```

- `system_one_model` 預設為空。啟用後，流程建議會將 Issue、PR、diff 或 CI 的節錄送到設定的 Ollama 服務。選用雲端模型前，請確認這些資料適合傳送。
- `diagnose_idle_after` 使用帶單位的時間，例如 `45s`、`2m`。省略時，啟用 System One 預設為 `1m`，否則停用。設為 `0s` 只關閉閒置畫面診斷，仍保留流程建議。
- CLI 逐項覆寫設定檔。`--system-one-model ""` 可單次停用 System One。若另設了正的閒置時間，仍會由一般 Ollama 模型診斷，兩者都要停用時再加 `--diagnose-idle-after 0`。
- `--dry-run` 會在選用 System One 時顯示模型與閒置時間，不會呼叫模型。背景任務沿用提交時的設定。

### Loop 的並行上限（admission）

同一個 GitHub repository 同時最多只有兩個會派工的 `pr-loop` / `issue-loop` 項目，不論它們是前景或背景、來自不同終端機或不同 clone。在 `loop` 區塊可調整上限：

```yaml
loop:
  max_parallel: 1
```

- `max_parallel` 必須是正整數；省略或舊的背景任務記錄使用 `2`。`0`、負數或非數字會讓指令拒絕執行。
- 上限以 GitHub 回報的 host 與 repository ID 計算，`--repo` 的別名、改名或多個 clone 共用同一組名額；不同 repository 互不影響。啟動時各 runner 的上限不同，採用當下進行中的項目與本次要求中最低的值。
- 每個 runner 一次只佔一個名額，從開始處理項目（Issue 會在解析或啟動 agent 之前）到該項目結束。等待人工輸入、等待 CI 或等待 Ready 都仍計入。Issue 對應到 PR 時沿用同一個名額，不會再佔一個。
- 名額滿時，runner 會在輸出顯示原因與等待數，例如 `waiting, owner/repo: 2 of 2 write slots in use; 1 waiting`；背景任務的階段欄（`jobs list`）也顯示同一行。名額釋放後依輪詢先到者進入，不保證先來先服務。
- 同一個項目或 PR 不會被兩個 runner 同時處理；第二個 runner 會直接報錯，而不是重複派工。
- 非互動式 agent 的 helper 會在任務完成後留在 pane 等待。runner 透過 socket 核對 PID 和忙碌狀態，確認閒置後便可回收名額。若舊 runner 已退出，但仍有 pane 可能在工作，重跑時會提示該 pane 與 tmux server。例如，若提示的 pane 是 `%721`，先在指定的 server 執行 `tmux switch-client -t %721` 切換到該 pane。確認工作已停止且不再需要保留畫面後，才執行 `tmux kill-pane -t %721`，再回到原本的 pane 重跑指令。
- `--dry-run` 不佔名額，也不建立任何 admission 狀態。`--observe` 仍可能派工，所以照常佔名額。
- 狀態放在 `$XDG_STATE_HOME/tmux-ai/server/admission/`。無法建立或讀取該目錄、記錄損毀時，會派工的 loop 會拒絕執行，而不是不受限地執行。
- runner 結束、被取消或崩潰，名額會跟著釋放（以 flock 判斷）。但 runner 已死不代表它啟動的 tmux agent 已停止：若它已派工，名額會保留，直到所記錄的 agent pane 已關閉、已結束、回到 shell，或畫面顯示已回到輸入提示（與 loop 判斷 pane 可接下一個任務相同的檢查）才回收。項目被取消或失敗時也一樣：只要已派工（包含 runner 自己啟動的 managed agent 與預先啟動的 `--draft-pane` / `--ready-pane`），名額就保留到 agent 回到提示或已停止，因為不加 `--observe` 的重試會另外啟動新的 agent。以 `--observe` 重跑則接回前一個 runner 的 agent：新 lease 取代舊的，並承接它的派工記錄、pane 與 claims，所以接手的 runner 再被取消時，名額仍保留到那些 agent 閒置；以 `jobs resume` 重跑同理。
- 背景佇列仍依序執行並排除前景 loop，所以實際並行數可能低於上限。

---

## 指令參考

### forge init

在已有 commit 的 Git 工作區執行 `tmux-ai forge init --base main`。預設分支為
`main`，可換成其他已提交的本機分支。指令會顯示穩定的 repo ID、基底分支與 bare repo 路徑。
這一步只建立儲存空間，初始化本身不需要網路、gh、帳號或 tmux。

- 所有 linked worktree 共用 Git common directory 下的 `tmux-ai-forge/repo.git` 和
  `tmux-ai-forge/forge.db`。只複製指定分支的已提交歷史，不更動 origin、upstream 或工作區。
- 重跑不會同步分支或重設資料。指定不同基底會報錯。初次建立中斷可用同一指令重試。
  強制終止可能留下 `tmux-ai-forge-init-*` 暫存目錄，重試時會另建暫存目錄。
- 使用純 Go 的 `modernc.org/sqlite`，支援 `CGO_ENABLED=0`，不需系統 SQLite 或 C 編譯器。
  代價是首次編譯時間和執行檔大小增加。

### 本機 Issue 與 PR

預設 loop 使用 GitHub。選擇順序為 `--forge`、`git config --local tmux-ai.forge`、
`github`。本機資料操作和預覽無需 gh 或 agent。以下假設已有初始
commit，且剛執行過 `forge init`。可省略設定，改在每條指令加上 `--forge local`。

```bash
git config --local tmux-ai.forge local
tmux-ai issue create --title "修正空輸入" --operation-id fix-1
tmux-ai issue-loop 1 --dry-run
# 在來源 repo 的開發分支完成修改與 commit 後，首次發布目前 HEAD
old=$(tmux-ai pr publish --head feature)
tmux-ai pr create --head feature --draft --title "拒絕空輸入" --closes 1
tmux-ai issue resolve-pr 1 --json
tmux-ai pr diff 1
work=$(tmux-ai pr checkout 1)
# 在隔離工作區完成修正並 commit 後，使用先前的完整 headOID 發布
(cd "$work" && tmux-ai pr publish 1 --expected-head "$old")
tmux-ai pr view 1 --json
echo 1 | tmux-ai pr-loop - --dry-run
```

- `pr checkout` 輸出 detached worktree 路徑。保留要發布的 commit 後，可從來源
  repo 執行 `git --git-dir="$(git rev-parse --git-common-dir)/tmux-ai-forge/repo.git" worktree remove "$work"`。
  移除前請先確認沒有需要保留的檔案（含 Git 忽略的檔案）。
- `pr publish` 僅發布已提交的 HEAD。修正版須比對先前的完整 OID，過期時先
  檢查 `pr view` 與分支差異。若 Git 更新後資料庫提交中斷，可用相同版本與原參數重試。
- Issue 與 PR 各自編號，都支援 `create`、`list`、`view`、`comment`、`close`。
  清單預設列出未關閉項目（PR 含 draft 與 ready），可用 `--state all` 查全部。
  `--json` 的清單為陣列，單筆為物件，`view` 附關聯與留言。PR 記錄建立時的 base 及最後發布的 head OID。
- `--references 1,2` 僅供引用。只有 `--closes` 會列入 `issue resolve-pr` 的候選，
  找到唯一未關閉 PR 才回傳。無候選回報 `not_found`，多筆回報 `ambiguous_pr` 並列出編號。
  手動關閉 PR 不會關閉 Issue。

#### 選擇後端與工作流程

| 項目 | 本機 | GitHub |
| --- | --- | --- |
| 資料來源 | Git common directory 的私有 bare repo 與 SQLite | GitHub repo 和遠端 PR |
| 連線 | Git 與協作後端可離線，無需帳號或伺服器 | 需要已登入的 gh |
| 交接 | 唯一開啟中的 `closes` 關聯 | GitHub 關聯與工作流程標籤 |
| 合併 | 受審 head/base、必要本機檢查、Git ref 交易 | GitHub 直接合併與遠端檢查 |

- 優先序為明確 `--forge local|github`、儲存庫的 `git config --local tmux-ai.forge`、預設 `github`。使用 `git config --local --unset tmux-ai.forge` 回復預設。初始化不會切換後端。連結的 worktree 共用儲存空間。背景工作依保存的後端及 repo ID 恢復。
- 可用編號、stdin、`--file` 或互動選單。兩個入口皆可用 `--dry-run` 只預覽。實際派工需要互動式 tmux agent，模型與使用者指定的檢查可能自行連網。本機入口不接受 `--repo`、GitHub 標籤、等待遠端 CI 或接管預先開啟的 pane。
- 每階段使用獨立工作區及工作階段。可用 `--issue`、`--draft`、`--ready` 和 `--reviewer` 覆寫共用 `--agent`。審查退回後由 agent 修正並發布新 head，重驗通過後由 agent 執行 `pr ready` 和 `pr merge`。Ready 起跑也會檢查審查版本。
- 自訂 `--draft-command` 與 `--ready-command` 須成對使用，只替換 `{pr}`，請自行改用本機命令及相符的發布、轉 Ready 或合併行為。不要沿用會呼叫 gh 或 push 的指令。詳見[本機 PR 迴圈](docs/local-pr-loop.md)和[檢查設定](docs/local-forge-evidence.md)。

#### 取回與備份還原

先檢查 `tmux-ai pr view 1 --forge local --json` 的 `mergeOID`。以下只更新乾淨且能快轉的 main。若歷史分歧，先另存本機工作並人工整合。

```bash
common=$(git rev-parse --path-format=absolute --git-common-dir)
bare="$common/tmux-ai-forge/repo.git"
test "$(git branch --show-current)" = main &&
  test -z "$(git status --porcelain)" &&
  git fetch --no-tags -- "$bare" refs/heads/main &&
  git merge --ff-only --no-autostash --no-overwrite-ignore FETCH_HEAD
```

備份前停止兩個 loop、背景工作和 agent，確認所有寫入已結束。先另存尚未提交或發布的工作區。以下在原 repo 外建立私有冷備份，包含 `forge.db`、裸庫物件及 refs、回執、檢查設定和日誌，以及使用者層級的審查證據。最後一項可能含其他 repo 的資料或敏感文字，請限制存取。沒有審查紀錄時可省略最後的 `-C "$state" tmux-ai/draft-ready`。

```bash
common=$(git rev-parse --path-format=absolute --git-common-dir)
state="${XDG_STATE_HOME:-$HOME/.local/state}"
backup=$(mktemp -d "$HOME/tmux-ai-backup.XXXXXXXX")
tar -cf "$backup/store.tar" -C "$common" tmux-ai-forge -C "$state" tmux-ai/draft-ready
git --git-dir="$common/tmux-ai-forge/repo.git" show-ref --head > "$backup/refs"
printf '%s\n' "$backup"
```

還原到相同 repo 和原路徑時，先確認備份來源可信、停止寫入並保留現有資料。下例只解到新的暫存目錄檢查。以 `forge init` 輸出的 ID 對照原始備份紀錄，勿在空白位置先初始化。確認後將現有 `$common/tmux-ai-forge` 移到備援位置，再將解出的同名目錄完整放回。逐一比對並還原自己專案的審查目錄到 `$state/tmux-ai/draft-ready`，勿覆寫其他 repo。回到原工作區檢查 Issue、PR、OID 和 dry-run。若有未完成認領，先核對原 pane、回執和分支。

```bash
stage=$(mktemp -d)
tar -xf "$backup/store.tar" -C "$stage"
restored="$stage/tmux-ai-forge/repo.git"
git --git-dir="$restored" fsck --full &&
  git --git-dir="$restored" show-ref --head | diff -u "$backup/refs" -
```

**清理風險**　所有 linked worktree 共用的私有資料一旦刪除，未取回的 commit、Issue、PR、操作與驗收證據可能永久遺失。停用只需移除後端設定。先用 `git --git-dir="$bare" worktree list` 辨識受管目錄，確認 agent 已結束且沒有未發布、未追蹤或被忽略的檔案，才逐個使用 `git --git-dir="$bare" worktree remove "$work"`。不要刪除來源 repo、Git common directory 或整個使用者狀態目錄。

#### 故障排除

| 現象 | 處理方式 |
| --- | --- |
| 未初始化或 ID 不符 | 確認工作目錄。首次使用才執行 forge init，恢復舊工作時請找回原 repo。 |
| ambiguous_pr | 核對列出的候選，保留唯一正確的開啟中 closes 關聯再重試。 |
| 版本已變、衝突或必要檢查失敗 | 比對 `pr view`、`pr diff` 與 check-logs，解決後依新版本發布、重審。 |
| 認領中、無回執或 SQLite 忙碌 | 檢查原 session、worktree 與 receipt。舊程序結束後待租約到期再用原命令恢復。結果不明時不要手動重送 Enter。 |
| 合併中斷 | 重跑原命令，若完成 ref、base 歷史和資料庫矛盾就停止並比對備份，勿強推或刪除完成 ref。 |
- 建單、留言與狀態轉換可加 `--operation-id`。同一 repo 的相同請求重試會回傳目前紀錄，
  不重複執行。相同 ID 搭配不同請求會回報 `operation_conflict`。
  輸入、分支和狀態錯誤分別回報 `invalid_input`、`invalid_ref`、`invalid_transition`。
  錯誤寫至 stderr，程式退出碼為 1。

### `list` — 查看目前 tmux 狀態

```
tmux-ai list
```

顯示所有 session、window、pane 的狀態，包含目前執行的程式和最後幾行輸出。

**輸出範例：**

```
Session: sport
  Window 1: crush [active]
    * %24  cmd=crush         [busy]
       |  How's the CLI experience?
       |  >
  Window 2: nvim
      %26  cmd=nvim          [busy]
       |   NORMAL  1   env.nu

Session: github
  Window 3: go [active]
    * %43  cmd=go            [busy]
       |  tmux-ai>
```

標記說明：
- `*` — 目前 active 的 pane
- `[active]` — 目前 active 的 window
- `[busy]` / `[idle]` — pane 是否在執行程式

---

### `processes` — 找出執行中的 tmux-ai

```bash
tmux-ai processes
```

掃描目前連線的 tmux server 中所有 session 的 pane，列出仍在執行的 `tmux-ai` 程序。
每列顯示 session、window 編號與名稱、pane ID 和程序 PID。背景程序也會列出，查詢程序本身會略過。此指令可在 tmux 裡或外面執行，無需 Ollama。

```text
SESSION  WINDOW      PANE  PID
sport    1 (review)  %24   18243
github   3 (go)      %43   20781
```

---

### `sessions` — 查看 loop session 清理候選

```bash
tmux-ai sessions
```

列出 `pr-loop`、`issue-loop` 和補充 reviewer 建立的 session。符合命名格式的舊 session 也會列出。
`CANDIDATE` 排在最前面，表示所有 pane 的程序都已退出、無 client 連線，且相關 runner
PID 都已不存在。新 session 從各 pane 的 `@tmux-ai-runner-pid` 讀取 runner PID，舊版也支援從名稱讀取。
有活 pane、同組仍有 client、PID 仍存在、封存失敗或無法確認狀態時，會標示 `KEEP` 並顯示原因。

`group` 列出共用視窗的 session，包含 Issue 轉 PR 後仍沿用舊名稱的成員。各 pane 會列出
程序狀態、runner PID 是否存在及可核對的 launch ID。互動式 agent 的忙碌或等待狀態由畫面推測，
非互動式 wrapper 則透過狀態查詢區分忙碌與閒置。`runner gone` 搭配活 pane 表示先前的 runner
已離開，請檢查保留的工作。即使顯示 `idle wrapper` 也不會自動關閉。
封存失敗時會顯示錯誤，可用 `tmux-ai agent-sessions show LAUNCH` 查看，再決定是否重試封存。

這個指令只讀取當下狀態。關閉前請重新查看清單，再用 `tmux choose-tree -s` 選取要清理的 session。

---

### `agent-sessions` — 查閱與恢復受管理 agent 的原生對話

```bash
tmux-ai agent-sessions                         # 列出啟動紀錄，最新的在前
tmux-ai agent-sessions show LAUNCH --last-turn # 封存位置、恢復指令與最後一輪對話
tmux-ai agent-sessions resume LAUNCH [--session SESSION_ID] [--cd DIR]
tmux-ai agent-sessions archive LAUNCH          # 重試失敗的封存
tmux-ai agent-sessions checkouts               # 唯讀列出專用 clone（此指令不刪除任何東西）
```

`pr-loop` 和 `issue-loop` 啟動 Draft、Ready 或 Issue 實作 agent 時，會在
`${XDG_STATE_HOME:-~/.local/state}/tmux-ai/agent-sessions/LAUNCH/` 寫入啟動紀錄。紀錄只保存
agent 類型與版本、原生 session ID、工作目錄、tmux pane、任務名稱與封存位置，
對話內容留在 agent 的原生儲存，或以原生格式匯出到同一目錄。一般 CLI 輸出只顯示
封存狀態與入口，需要查看內容時再用 `show --last-turn`。

各 agent 由轉接器負責綁定、封存與恢復：

| Agent | 綁定方式 | 封存 | 恢復 |
|------|------|------|------|
| Claude Code | 以 `--session-id` 指定新 UUID，並由 `--settings` 加入的 SessionStart hook 回報 `transcript_path` | 匯出備份：核對 session ID 後複製原生 JSONL | `claude --resume <封存檔>`，可在任何目錄開啟 |
| Codex | 以 `-c notify=[...]` 讓本次啟動回報 thread 與 turn ID；只接受本次啟動後、在同一工作目錄建立，且第一個 turn 由本次啟動回報的 rollout | 原生封存：`codex archive <id>` | `codex unarchive <id>` 後 `codex resume <id> -C <目錄>` |
| OpenCode | 以 `--session ses_…` 指定本次啟動自選的 session ID（OpenCode 會以該 ID 建立 session），只封存這個 ID，不用「最新 session」推測 | 匯出備份：`opencode session export <id>` 的原生 JSON，核對 `info.id` 後存在啟動紀錄目錄 | `opencode session import --directory <目錄> <封存檔>`（session 仍在時為無動作）後 `opencode --session <id>` |
| Pi | 以 `--session-dir` 指定本次啟動專用的 session 目錄，以 `--session-id` 指定每份非互動任務的 UUID。只封存檔名與標頭 `id` 都符合 runner 紀錄的 JSONL | 匯出備份：核對標頭 `id` 後複製原生 JSONL 到啟動紀錄目錄 | `pi --session <封存檔>`。原工作目錄已移除時，Pi 會問是否改在目前目錄繼續：選 `Continue` 沿用同一個 session（下次仍會再問），選 `Fork` 則另開新 session ID |

**AGY 不支援封存**。以 agy 1.5.32 查證，`agy conversations` 提供 `list`、`clean` 和 `compact`，
沒有原生匯出指令。非互動派工可用 CLI 回傳的對話 ID 在同一個 pane 續接。
任務完成後 runner 會說明已略過封存並關閉 pane。請在 AGY 內管理對話。

Runner 從啟動指令的執行檔名稱選擇轉接器，例如 `claude --dangerously-skip-permissions`
或 Codex 執行檔的完整路徑。使用 shell 語法（引號、管線、`$VAR` 等）的啟動指令無法安全
附加參數，會視為沒有轉接器。Codex 轉接器會取代該次啟動的 `notify` 設定。
Agent 在同一 pane 內用 `/clear` 開新對話時會一併封存（OpenCode 與 Pi 只封存 runner 指定的 session，pane 內用 `/new` 另開的對話不在封存範圍）；改用 `/resume` 開啟其他對話，
或 Codex 回報了本次啟動之前、其他目錄建立，或第一個 turn 不是由本次啟動執行的 thread（例如在 pane 內恢復使用者稍後在同一目錄開啟的 session）時，runner 會拒絕封存並保留 pane。

Codex 的 sub-agent 或 fork thread 的第一個 turn 不是本次啟動執行的，仍視為本次啟動擁有，條件是：
`forked_from_id` 或 `source.subagent.thread_spawn.parent_thread_id` 指向本次啟動擁有的 thread（巢狀時沿父鏈判斷）、
它自己的建立 turn（`parent_turn_id`，複製來的父層歷史不算）是本次啟動在父 thread 回報過的 turn，
且建立時間落在該 turn 執行期間內。

> **已知限制**：Codex 的 rollout 不記錄建立 thread 的程序。如果在本次啟動的 turn 執行期間，另一個 Codex 程序 fork 了同一個 thread，
> 再回到這個 pane 用 `/resume` 打開它，這個 fork 會被誤認為本次啟動擁有而一併封存。被誤封存的 thread 可以用
> `codex unarchive <id>` 還原。

`resume` 預設在原工作目錄執行；原目錄已移除時（例如隔離 checkout 已清理）改用目前目錄，
也可用 `--cd` 指定。一次啟動有多個封存的對話時，以 `--session` 選擇。

`archive` 用於封存失敗後重試：已完成的封存會沿用，不會重複封存，也不會重新派工。
原 pane 仍開著時會先結束其中的 agent 再封存。重試以紀錄中的 tmux socket 與 server 啟動時間
核對 pane；只有 tmux 顯示 pane 已關閉，或該 tmux server 已結束（含在同一 socket 重新啟動）時，
才直接封存。tmux 查詢失敗、在其他 tmux server 執行重試，或 pane 仍開著但已沒有這次啟動的
標記時會拒絕封存，以免複製仍在寫入的對話；請先關閉該 pane 再重試。
成功後若原 pane 仍屬於這次啟動就關閉它。重試不會移除保留的專用 clone，只會印出 clone 位置與
`checkouts` 列表指令，請確認沒有 pane 或 agent 使用後自行移除。
啟動紀錄沒有記下 pane（例如 agent 已啟動，但取得 tmux server 或寫入紀錄失敗）時，重試無法確認
agent 是否已結束，會拒絕封存；請先關閉該 agent 的 pane，再以 `--pane-closed` 重試。

`checkouts` 列出 tmux-ai 建立並保留下來的專用 clone（`${XDG_CACHE_HOME:-~/.cache}/tmux-ai/pr-loop-N`、
`issue-loop-N`）：路徑、大小、關聯的啟動紀錄與狀態、目前有沒有 pane 的目前目錄在裡面，以及它在清單裡的原因（不確定的一律標為 unknown，包含是否有 runner 在使用；清單看不到執行中的 loop）
（封存失敗、啟動被中斷、有 pane 在裡面、啟動紀錄讀不到、沒有啟動紀錄，或 `--observe` 接手等 runner 無法確定而保留的情況）。
clone 建立完成後，runner 會在 `.git/tmux-ai-managed` 寫入標記；只有目錄內現存這個標記才顯示為 tmux-ai 建立。
名稱相符但沒有標記的目錄（標記導入前的舊 clone、路徑被重用的目錄、不是 tmux-ai 的目錄）列為「unknown」，不宣稱是 runner 保留的，請確認認得它再處理。
啟動紀錄只依路徑比對，標為「Launches by path (not verified)」與「Possibly related records」：路徑被重用時，舊紀錄可能與目前的目錄無關，
所以它們的狀態與保留原因不會當成這個目錄的事實，也不會據此斷言有 runner 在使用（「Runner using it」一律是 unknown）。
pane 欄只寫實際檢查過的範圍：只問目前 shell 所在（或預設）的 tmux server，寫成「no pane found on 該 server」，
其他 server（例如 `tmux -L NAME`）一律標為未檢查、unknown；大小只計可讀取的檔案。
狀態無法確定時（tmux 無法回答、啟動紀錄讀不到）照實顯示「unknown」與原因。這個列表指令只讀取：它不刪除 clone，也不修改任何檔案或啟動紀錄。
這不等於 runner 的自動清理：`pr-loop`／`issue-loop` 結束時，確定沒有東西使用專用 clone 才會自己移除它，所以列出的 clone 之後可能消失；
狀態不確定時 runner 才保留。此指令不提供移除功能，也看不到執行中的 loop；請確認沒有 `pr-loop`／`issue-loop` 在執行、沒有 pane 或 agent 使用後自行移除。

---

### `alias` — Pane 別名管理

```
tmux-ai alias <subcommand>
```

為常用的 pane 設定好記的名稱，避免每次都要查 `%ID`。別名儲存於 `~/.config/tmux-ai/aliases.json`。

**子指令：**

#### `alias set`

```bash
# 把目前所在的 pane 設為別名（$TMUX_PANE 自動帶入）
tmux-ai alias set claude-sport

# 指定 pane ID
tmux-ai alias set build-pane %25

# 用 session:window 格式
tmux-ai alias set opencode-hufu "hufu:1"
```

#### `alias list`

```bash
tmux-ai alias list
```

輸出範例：

```
  NAME             PANE    RUNNING
  ----             ----    -------
  build-pane       %25     make
  claude-sport     %27     claude
  opencode-hufu  %19     opencode
```

#### `alias delete`

```bash
tmux-ai alias delete claude-sport
```


**在指令中使用別名**

```bash
tmux-ai ask claude-sport "你目前的任務進度如何"
tmux-ai follow build-pane --until "error:"
```

---

### `ask` — 直接問 Pane 裡的 Agent

```
tmux-ai ask <pane> <question> [flags]
```

直接把文字輸入到 pane（像使用者打字），等候回應穩定後擷取輸出。**不使用本地 LLM**，適合查詢已經在 pane 裡運行的 AI agent（claude、opencode、agy 等）。

回應判定為完成的條件：pane 內容在連續 `--stable-polls` 次輪詢中維持不變。

**Flags：**

| Flag | 預設 | 說明 |
|------|------|------|
| `--wait` | — | 等到此 pattern 出現才擷取（省略則用穩定偵測） |
| `--timeout` | `30` | 最長等待秒數 |
| `--lines` | `100` | 擷取的 pane 行數 |
| `--stable-polls` | `3` | 幾次連續不變才算完成 |
| `--interval` | `500` | 輪詢間隔（毫秒） |
| `--no-enter` | — | 不自動送出 Enter |

**範例：**

```bash
# 問 claude 目前狀態
tmux-ai ask claude-sport "你目前在做什麼，還需要多久？"

# 問 opencode 最近的變更
tmux-ai ask opencode-linker "用一句話描述你最後做的修改"

# 等特定 pattern 出現
tmux-ai ask build-pane "make build" --wait "Build succeeded|error:"

# 腳本化查詢所有 claude session
for pane in $(tmux-ai alias list | grep claude | awk '{print $2}'); do
  echo "=== $pane ===" && tmux-ai ask "$pane" "目前任務進度"
done
```

---

### `follow` — 即時串流 Pane 輸出

```
tmux-ai follow <pane> [flags]
```

即時輸出 pane 的新增內容，類似 `tail -f`。**本身不使用 LLM**；可透過 `--until` + `--then` 在條件符合時觸發 AI 指令。

**Flags：**

| Flag | 預設 | 說明 |
|------|------|------|
| `--interval` | `500` | 輪詢間隔（毫秒） |
| `--until` | — | 出現此 pattern 時停止 |
| `--notify` | — | `--until` 符合時顯示通知 |
| `--then` | — | `--until` 符合時執行 AI 指令 |
| `--pane` | 監控的 pane | `--then` 的目標 pane |
| `--lines` | `3000` | scrollback 行數 |
| `--from-start` | `false` | 也印出現有內容（預設從現在開始） |

**範例：**

```bash
# 監控 build 輸出（無 LLM）
tmux-ai follow build-pane

# 篩選 error
tmux-ai follow build-pane | grep -i "error\|warning"

# 等 build 結束後通知
tmux-ai follow build-pane --until "Build succeeded|FAILED" --notify "Build 完成"

# 等 build 失敗，請 claude 修正（有 LLM）
tmux-ai follow build-pane \
  --until "error:" \
  --then "修正這個 build 錯誤" \
  --pane claude-sport

# 包含現有內容一起輸出
tmux-ai follow %25 --from-start | tee build-$(date +%s).log
```

### 背景任務 — server / monitor

```bash
tmux-ai server start
tmux-ai pr-loop 80 --repo owner/repo --draft claude --ready codex --background
tmux-ai issue-loop 12 15 --repo owner/repo --draft claude --ready codex --background
tmux-ai monitor
```

`--background` 回傳任務 ID。離開提交指令或 monitor 後，server 會繼續跑任務。
用 `tmux-ai jobs logs ID --follow` 追蹤輸出，或用 `tmux-ai jobs pane ID` 查找 agent。
指定 pane 的背景任務會在提交時記下每個 pane 的身分。之後 pane 被 respawn 或換成別的 process 時，runner 不會對它送任何指令，任務會停下，要重新提交。
背景 loop 依序執行，派工前會等前景 loop 結束。停止或中斷後，可先檢查保留的 pane，再接續或釋放佇列。
接續一般用 `jobs resume ID --confirmed --retry`：先查看保留的工作，runner 再從 GitHub 現況重跑目前項目，不接手先前派出的 agent。
例外是用 `--ready` 自行啟動 Ready agent 的任務停在 Ready 階段，而且這個任務啟動的 Ready agent 已經不在時，可以直接 `jobs resume ID`。
server 以 tmux socket 與 pane 行程核對：pane 已關閉、已換成別的行程，或 tmux server 已結束，才再從 GitHub 現況重跑、啟動新的 Ready agent，不會讓同一個 PR 有兩個 Ready agent。
server 不會自己關掉 pane（關掉最後一個 pane 會連帶結束 session 或 tmux server）。Ready agent 仍開著時，檢查後自行關掉那個 pane 再接續，或用 `--confirmed --retry`。如果那是提交時 tmux server 的最後一個 pane，關掉它會連帶結束 server，之後接續就無法再啟動 agent，請先留著其他 session。
沒有記錄 Ready agent pane（例如升級前存下的任務，或 Ready agent 啟動到一半就停止）或無法確認那個 pane 時，也要求 `--confirmed --retry`。
Draft 階段的 agent 可能有尚未推送的工作，仍需人確認。

[指令、恢復方式與狀態目錄](docs/superpowers/specs/2026-12-11-tmux-ai-server-design.md)

---

### `tasks` — loop 任務狀態投影

```bash
tmux-ai tasks list [--state blocked,needs_input] [--json]
tmux-ai tasks list --state running,needs_input --json
tmux-ai tasks show fg/0123456789abcdef
tmux-ai tasks show 0123456789abcdef/138
```

直接執行的 `issue-loop` 和 `pr-loop` 取得名額後，會以 `foreground` 出現在清單中。複製第一欄的 `fg/名額代碼` 給 `tasks show`，即可查看 runner PID、pane 和 agent 嘗試。Issue 交接給 PR 時沿用原編號，另列出 PR 號碼。正常釋放名額後，該列會消失。

背景任務（`background`）處理的每個 Issue 或 PR 是一個任務，編號為 `JOB/ITEM`（例如 `0123456789abcdef/138`）。`tasks` 不另存狀態：每次執行都從 loop 已經存下的紀錄重建，所以 server 或 runner 重啟後仍可使用，也不需要 server 在跑。這是唯讀查詢，不會派工、建立 PR 或改動任何紀錄。

| 來源 | 用途 |
| --- | --- |
| `server/admission` 的名額紀錄與鎖 | 前景 runner、項目、PR 和派工時記下的 pane。帶有 job ID 的名額不另列 |
| `server` 目錄的任務紀錄與進度 | 任務狀態的依據（權威）：佇列、執行中、停止、失敗、完成 |
| `agent-sessions` 啟動紀錄 | 該任務的每次 agent 嘗試：launch ID、階段、工作目錄、原生 session ID |
| Draft 審查紀錄（`review-rounds.json`、`approved.json`） | 最近一輪審查的 HEAD、live base、結論與下一步 |
| 任務紀錄的 pane 與身分 | 僅供觀察：核對後才顯示為目前的 worker |

狀態為 `queued`、`running`、`needs_input`、`blocked`、`done`、`cancelled`，每列附原因、下一步與 PR 連結：

- `queued`：任務等待 server 派工，或等待並行名額（admission）。
- `running`：runner 正在處理。
- `needs_input`：只有這個狀態來自觀察。任務紀錄的 pane 仍是原本的 pane（socket、啟動時間與 process 都相符），且畫面上有需要人回應的權限確認、選單或登入提示，辨識沿用 `issue-loop` 等待 Draft 時的人工輸入判斷。`--json` 的 `basis` 會標示為 `pane screen (observed)`，其他狀態分別依據前景的 `admission lock` 或背景的 `job record`。
- `blocked`：任務失敗、被中斷、留給人處理（`needs-human` label），或是延後的 tracking issue。只有背景任務的下一步欄會給出 `jobs logs`、`jobs resume` 或 `jobs release` 指令。
- `done`：任務紀錄顯示該項目已完成。pane 上看起來完成的文字不會讓任務變成 `done`。
- `cancelled`：任務被 `jobs stop` 停止。

以下是 `tasks list --json` 的前景範例。名額只保存 repo 的雜湊識別碼，`admission:` 後的值可區分不同 repo 的同號項目。無法從紀錄確認的階段和 agent 在文字中顯示為 `-`，JSON 中為空字串。

```json
{
  "tasks": [
    {
      "source": "foreground", "runner_pid": 4242, "agent": "",
      "id": "fg/0123456789abcdef", "repo": "admission:1234567890abcdef",
      "kind": "issue", "number": 138, "pr": 150, "phase": "",
      "state": "running", "basis": "admission lock",
      "reason": "runner holds the write slot"
    }
  ]
}
```

前景 runner 中斷後，已派工且仍有 pane 存活或無法確認是否結束時，任務顯示為 `blocked`。若所有記錄的 pane 都已退出、消失或換了程序，就不再列出。socket 暫時無法存取時，pane 顯示為 `unknown`，仍持有名額的 runner 維持 `running`。

任務紀錄的 pane 會標示為 `live`、`exited`、`gone`、`stale` 或 `unknown`。tmux server 重啟後，同一個 pane ID 可能屬於別的 process，這種 `stale` 的 pane 與已關閉的 pane 一樣不會被當成目前的 worker，也不會讀取它的畫面。

`tasks` 和 server 用相同條件判斷能否直接恢復。若排隊時就取消，或無法確認這個 job 啟動的 Ready agent 已離開，
請先檢查工作紀錄和保留的 pane，再用 `tmux-ai jobs resume ID --confirmed --retry` 重跑目前項目。只有仍占用佇列的 job 會列出 `jobs release` 選項。

`tasks` 只讀取本機的紀錄，不查詢 GitHub。重啟後不會重複派工或建立 PR，是因為它根本不派工；runner 的重複處理防護仍由既有的 admission claim 與 `jobs resume` 的確認流程負責。

背景 job 在切換項目前，會把各項結果、原因和對應的 PR 號碼存進同一份進度紀錄。即使整批 job 已經是 `done`，轉交人工的項目仍會列在 `tasks list --state blocked`，並顯示標籤及下一步。重啟後沿用已確認的結果，同一項重試後只更新該項。舊紀錄若無法確認個別結果，會顯示 `blocked` 和 `cannot confirm the outcome`，可用 `tmux-ai jobs logs JOB` 核對。

已知限制：前景 loop 在等待名額時沒有項目紀錄，結束後也沒有歷史清單。多個 pane 時，優先顯示最後記錄且仍存活或無法確認的 pane。在這項功能之前啟動的 agent 嘗試沒有任務標記，不會列在 `attempts`；尚未提供 Coordinator 的停止與重新派工動作（仍用 `jobs stop`、`jobs resume`）。

---

### `loop stats` — 查看兩個 loop 的完成率、重試與階段耗時

```bash
tmux-ai loop stats --since 30d
tmux-ai loop stats --since 48h --repo owner/name --json
tmux-ai loop stats --checkout .
```

預設查最近 30 天，包含起點與現在。只讀本機前景事件、名額鎖、背景 job、進度、日誌及審查紀錄，不連線、不查看 pane。文字與 JSON 使用相同數值。

輸入 PR 編號給 `issue-loop` 或 Issue 編號給 `pr-loop` 時，若 GitHub 能確認類型和狀態，runner 會停止並提示適用的指令。已關閉或合併的項目會先提示用 `gh pr view` 或 `gh issue view` 查看狀態。runner 不會自動切換 loop 或繼續處理批次尾項。

- **前景紀錄**存於 `$XDG_STATE_HOME/tmux-ai/server/foreground`（預設在 `~/.local/state` 下）。兩個 loop 合計保留最近啟動的 1,024 項，每項最多保留最後 128 段計時。只記執行與項目識別、repo、啟動目錄、Issue／PR、時間、階段、結果與原因分類，沒有提示詞、命令、憑證或 pane 內容。寫入失敗不會中止工作。升級前的前景歷史不回填。
- **任務**以前景每次取得名額的項目或背景 job 和項目編號計數，排除 dry-run。前景尚未開始的批次尾項不計，重跑另計。Issue 交接 PR 仍算一項。完成率為 `done / (done + failed)`，GitHub 確認派工前輸入的類型錯誤時，`stats` 的 `tasks.input_error`、`failures` 的分類與 `timeline` 的結果都用 `input_error` 表示，不列入分母。例如一項輸入錯誤、派工後一項完成及一項失敗，完成率為 1/2。舊紀錄沒有類型證據時沿用原分類，不從錯誤文字推測是否派工。只有失敗當下的項目算失敗，轉人工、取消、排隊及無法確認結果的項目均不進分母。loop server 已結束時，仍記為執行中的 job 與 `tasks` 一樣視為中斷。無分母時顯示 unknown（JSON 為 null）。
- **期間**依前景最後事件時間（開始、交接、階段切換或結束）篩選，持續很久而無新事件的任務可能在期間外。背景依 job 結果或最後進度檔修改時間估算，同批共用時間，搬移檔案可能影響篩選。只有同一 job 日誌重複出現同一項目的批次標題才計入 `task_retries`，單一 PR 等沒有標題的重跑可能漏計。
- **審查**依每輪結果時間獨立篩選，含無法連回任務的輪次。每份紀錄最多保留 50 輪。`verdict_retries` 是結論補交次數。審查通過不代表合併。以 repo 和 PR 號碼識別不同 PR，缺來源的輪次只計入全域輪數。指定 repo 時排除來源不明的任務和輪次，另列未知來源數量。
- **checkout** 可用 `--checkout .` 或目錄路徑，比對啟動時的絕對工作目錄，排除缺目錄的舊紀錄和無法歸屬 checkout 的獨立審查紀錄。此時 CI 等待與審查耗時只取前景觀測的各段，審查輪數不計。
- **階段**在未指定 checkout 時，CI 等待與獨立審查每輪各取一筆，避免重複計時。其他階段取前景事件和入選 job 日誌中已結束的計時。未結束的前景階段耗時列為未知，追蹤 Issue 的子項計時僅見於背景日誌。缺日誌無法還原段數。以秒列有效筆數、中位數、P90（排序後取第 ⌈0.9 × 筆數⌉ 筆）及未知筆數。例如 CI 等待 10 秒、30 秒和一筆未知，中位數為 20 秒，P90 為 30 秒。並行時段可能重疊，不加總為工時。

---

### `loop failures` — 找出常見故障與後續間隔最長的類別

```bash
tmux-ai loop failures
tmux-ai loop failures --since 30d --repo owner/name --json
```

沿用 `loop stats` 的本機資料、期間、repo 與 checkout 篩選。依事件數由多至少排列，`interval_rank` 依有效間隔總秒數由長至短排名。沒有異常時 JSON 的 `failures` 為空陣列。

- 前景案例以 `fg/名額識別碼` 加上已知 Issue 和 PR 編號識別。首審前也會記錄 agent 回報受阻（`agent_blocked`）、轉人工（`human`）、相依等待（`deferred`）、取消（`cancelled`）、確認收件前退出（`agent_exit`）與其他錯誤（`failed`）。只有仍持有名額鎖的未結案項目算 running。失去鎖且無結局時列為 `interrupted`，在 stats 中算 unknown，不推斷合併成功。
- 背景任務失敗（`failed`）和轉人工（`human`）以 `job ID/項目編號` 識別。審查以 repo 和 PR 編號計受影響任務數，包含 Issue 交接的 PR。同一任務可能同時出現在兩類紀錄，不能相加為事故總數。缺 repo 的舊紀錄另標 `unlinked=true`，審查案例只用本次報表的紀錄檔序號和 PR 號碼識別。
- 審查分為明確退回（`rejected`）、中止（`aborted`）、版本變動（`revision_changed`）及新增發現（`findings_changed`）。舊格式先按既有規則轉換，無明確退回證據的 `needs_fix` 單列。後續通過仍保留前面的事件。`repeats` 計同份紀錄中同一 PR 相鄰兩輪同類事件的次數，不能從相同檔名或 `repeated` 推斷根因。
- 從本輪結果到下一輪結果的間隔可能含人工處理與停機。例如 10:00、10:10 退回，10:40 通過，退回有 2 筆有效樣本（`samples`），連退 1 次，共 2,400 秒。若中止 1 次後隔 3,600 秒才有結果，退回次數居首，中止間隔居首。期間內沒有下一輪或時間倒置計入 `unknown`。任務結果不計輪次間隔。

### `loop retro` — 追查連續退回與輪次間隔

```bash
tmux-ai loop retro
tmux-ai loop retro --since 30d --repo owner/name --json
```

審查輪次取自本機兩個 loop 的 `review-rounds.json`。Ready 退回另讀前景歷史與背景工作進度。預設統計最近 30 天，母數包含一次通過、缺派工資料的輪次。
先在同一檔案依原順序配對相鄰的同 repo、同 PR 輪次，再依起始結果時間篩選。沒有 URL 的舊紀錄只納入全域及未知來源計數，以報表內檔案序號識別。每檔最多保留 50 輪，首輪編號大於 1 的檔案計入 `trimmed_ledgers`。損毀檔案或無效輪次計入 `invalid_records`。

- 只有 `reviewer_rejected=true` 的 `needs_fix` 算明確退回。依下一輪結果及本輪審查者提供的嚴重性／範圍分別統計，按次數遞減排列，`time_rank` 按有效間隔總秒數由長至短排名。列出樣本數、未知數、中位秒數與 HEAD／live base 變化。下一輪也是明確退回就算一次連退，相同檔名或 `repeated` 無法證明根因相同。末輪沒有後續結果列未知。
- 案例列出 PR 和起始輪次。例如 10:00 退回、10:05 派工、10:35 再退回、11:00 通過，連退間隔為 2,100 秒（派工前 300、派工後 1,800），退回轉通過為 1,500 秒。只有下一輪 `dispatch.started` 落在兩次結果之間才拆分。
- `escalated` 表示本輪轉人工，`resumed` 表示下一輪從接管開始觀測。從退回到下一輪觀測起點的空檔列為 `unobserved`，同一 runner 連續觀測時為 0，重新接管只看最後保留的觀測。CI 等待及獨立審查只取下一輪實測值，與派工前後的間隔可能重疊。缺值、倒置或接管跨越前次結果時，無法判定的耗時顯示 unknown（JSON 為 null）。
- 並行的牆鐘間隔可重疊，包含人工與停機，不能換算為可省工時。僅涵蓋已送審輪次，無法還原未送審失敗、完整停機原因或合併後回歸。

#### Ready 退回 Draft

`loop timeline` 的 `ready_return` 和 `loop failures`、`loop retro` 的 `ready_returns` 共用同一筆 runner 紀錄。Issue 交接後也只記一次。退回不增加審查輪數、拒絕次數、失敗排名或輪次間隔。例如兩輪都通過，中間因 base 前進退回一次，仍是兩次 passed、零次 rejected。

- `ready_agent` 表示已確認 Ready 的修復交接。專門要求更新 base 驗收的任務，或原因以 `base_changed:` 開頭且同 HEAD 的新舊 base 確實不同，列為 `base_changed`。其他修復列為 `repair`，即使同期 base 有變化。只顯示分類，不輸出 agent 原文。
- `revision / head_changed` 表示 Draft 的 HEAD 與原驗收不同。可用時列出原 HEAD、base 和退回時觀測的 live HEAD、base。缺少證據時列為 `runner / unknown`。舊紀錄不從相鄰階段推算退回，也不從合併先後猜測是哪個 PR 推進了 base。
- 起點是 runner 確認交接並進入 Draft 的時間，包含從 `merge-queue` 標籤等待階段退回。`to_ready_seconds` 算到同一次執行下次進入 Ready，`to_merged_seconds` 算到 runner 記下 merged，包含可能的 Issue 關閉等待。09:46:11 退回、10:12:55 重回 Ready、10:16:54 記下 merged，分別是 1,604 秒和 1,843 秒。兩段牆鐘時間重疊，可能含人工等待或停機。未觀測到終點或中斷後由其他執行接手時，缺值顯示 unknown（JSON 為 null）。
- failures 和 retro 依退回時間套用 `--since`，保留同次執行已知的終點。兩者沿用 `--repo`，failures 也沿用 `--checkout`。timeline 依既有 Issue／PR 關聯查詢。

### `loop timeline` — 按時間追查單一 Issue 或 PR

```bash
tmux-ai loop timeline --repo owner/name --issue 416
tmux-ai loop timeline --pr 196
tmux-ai loop timeline --pr 196 --repo owner/name --json
```

`--issue` 和 `--pr` 擇一，可加 `--json`。查詢只讀本機前景與背景任務、agent 啟動紀錄、Draft 交接檔和審查輪次，不連 GitHub、不操作 pane，也不重新派工。跨 repo 同號時請用 `--repo` 選擇。來源不明的舊紀錄不串接，查無資料時顯示 `no_data`。

- 尚無 PR 時可用 `--issue` 查看每次嘗試的 `attempt`、runner 最後狀態與 `recovery` 線索。前景以項目 token、背景以 job ID 辨識。agent 退出另列 `agent_exit`，`killed` 無法判定原因或操作者。缺少後續證據時，`unobserved` 表示之後的情況未觀測。
- 本機有唯一關聯時可從兩端追查。Issue 有多個 PR 候選時列出號碼，請改用 `--pr` 分別查詢。此時 `--pr` 會略去無法歸屬的無 PR 嘗試，可用 `--issue` 查看。首審前請沿用原本的 `TMPDIR` 和 `XDG_STATE_HOME`。交接檔在送出前就會保存，只有找到對應的 `received` 目錄才顯示 `draft_received`，缺少收件證據時顯示 `draft_pending`。檢查交接與 pane 後再決定是否使用 `--observe`。
- `external_takeover` 表示前景 Issue runner 停止後，另一個直接執行的前景 PR runner 對同一個已關聯的 PR 記下 `merged`。原嘗試保留停止結果。這無法證明是誰完成合併，也無法看到只在 GitHub 上發生的接手。

- 事件依 UTC 時間排序，並標明來源、輪次、HEAD、live base 和結果。沒有獨立時間戳的 Draft 交接、合併結果或舊紀錄列在末尾，不能從列表位置推算發生時間。只有本機結果明記 `merged` 才顯示已合併。
- `interval_seconds` 計算相鄰已知派工與審查結果之間的秒數，可能包含人工處理。例如 10:00 退回、10:05 再派工、10:35 通過，分別顯示 300 和 1800 秒。啟動 agent 與開始審查不切斷間隔。累計 CI 等待以 `ci_wait_ms` 附在該輪結果。
- 同一回執跨輪沿用只列一次派工。接管前未觀測的時間標示 `unobserved`，不推算跨停機的工作時間。歷史裁切、暫存目錄清除或紀錄缺漏都可能使時間軸不完整。

#### 核對 Issue 和 Draft 的本機驗證

```bash
tmux-ai loop timeline --pr 196 --repo owner/name --json |
  jq '.events[] | .event as $stage | .validation[]? |
      {stage: $stage, run_id, duration_seconds, exit_code, source, possible_duplicate_of}'
```

只統計已完成交接的派工，可用以下查詢。每筆派工只計一次，即使有多筆檢查。

```bash
tmux-ai loop timeline --pr 196 --repo owner/name --json |
  jq '[.events[] | select(.handoff_status == "completed")] |
      {with_details: map(select(.validation_status == "reported")) | length,
       without_details: map(select(.validation_status == "unknown")) | length}'
```

`issue_dispatch` 和 `draft_dispatch` 分別列出交接進度與明細狀態。

- `handoff_status=completed` 表示已有 Issue 交給 Draft 的回執，或 Draft 派工已記入審查輪次。`pending` 表示 Draft 已收件但尚未看到對應輪次，即使已有部分明細也不列入上面的統計。只有 agent 啟動紀錄時，交接進度為 `unknown`。
- `validation_status=reported` 表示有可用的 agent 自述明細。缺檔、超限、無有效資料、只有重複的 run_id 或舊版未記錄時顯示 `unknown`，無法判斷是否驗證、耗時或成敗。

例如 Issue 執行 60 秒，Draft 再執行 90 秒，兩筆各列耗時。相同 repo 與 PR 內，兩次乾淨執行的 HEAD、live base、命令、範圍和環境都相同時，後一筆以 `possible_duplicate_of` 指向第一筆。相同 `run_id` 只列一次。可能平行的耗時不相加，沒有紀錄時也不以階段時間推算。每筆的版本是執行時的自述，可能與派工時不同。

內建提示附有選用的 Python 3 函式。每次實際完成檢查後呼叫一次，沿用同一份檔案中的舊 ID。Issue agent 在結束任務前、Draft agent 在 `draft-candidate submit` 前，可於 `prompt.txt` 旁以原子改名寫入 `validation.json`，限 4096 bytes、最多六筆的 JSON 陣列。每筆包含新產生的 `run_id`（32 位小寫十六進位）、`head_sha` 和 `base_sha`（完整 Git 物件 ID，SHA-1 為 40 位、SHA-256 為 64 位，均使用小寫十六進位）、`clean`（布林值）、`duration_seconds`（非負秒數）、`exit_code`（整數）。`check`、`scope`、`environment` 分別填命令、目標範圍、工具鏈與平台設定的 SHA-256 小寫十六進位摘要。請勿填入憑證、原始命令或輸出。只引用舊回執時不回報新執行。

`source=agent_reported` 是 agent 自述。摘要的輸入格式不同可能漏掉重複執行。缺欄、遲交或超過交接與審查紀錄容量時可能查不到。通過審查的 `runner_verified_checks` 另列 runner 在 GitHub 核實的檢查數。時間線不執行命令，也不影響送審與合併。

#### 查詢 agent 自述的 Skill

先用上面的指令找出 PR 的 `issue_dispatch`、`draft_dispatch` 或 `review` 事件，再用派工識別碼查特定階段。例如查 PR #196 的某次 Draft 派工時，將 `ID` 換成該行的 `dispatch_id`。

```bash
tmux-ai loop timeline --pr 196 --repo owner/name --json |
  jq '.events[] | select(.event == "draft_dispatch" and .dispatch_id == "ID") |
      {round, head_sha, base_sha, agent_skill_report, agent_reported_skills}'
```

`agent_skill_report=reported` 表示 agent 自述採用清單中的 Skill，`[]` 表示明確回報未使用。這不能證明 agent 已讀取或完整遵循 Skill。舊紀錄、未回報或解析失敗顯示 `unknown`。不需要原生對話封存。

Issue 實作、Draft 和獨立審查 agent 可在交接前，在本次 `prompt.txt` 旁以原子改名寫入選填的 `skills.json`，例如 `["go-review","tdd"]`。檔案最多 4096 bytes，最多 12 個名稱，重複名稱只列一次。每個名稱限 1 到 64 個 ASCII 英數字或 `._-`，開頭須為英數字。請勿填入路徑、內文或私密資料。runner 不等待回報，僅隨既有審查紀錄保存。未進入審查的任務、過晚的回報或超過紀錄容量的資料可能查不到。

---

### `stats` — 比較模型的 Draft 審查結果

```bash
tmux-ai stats
tmux-ai stats --since 30d
tmux-ai stats --since 48h --json
```

從本機所有 repository 的 `review-rounds.json` 讀取每個 PR 最近 50 輪，依 Issue、Draft、獨立 reviewer 的模型組合分列。
不呼叫 GitHub 或 LLM。比較 Draft 模型時，請盡量固定 Issue 模型、reviewer 與任務難度。

| 欄位 | 計算方式 |
|---|---|
| PRS | 這組模型有有效結果的 PR 數。同一 PR 換模型後可能出現在多列。 |
| FIRST PASS | PR 第一次有效審查通過數 / 首次有效審查數。若早期紀錄已被裁掉，或首次結果在指定期間之前，後續修正不補算首審。 |
| PASSED / REJECTED | `passed` 輪數與獨立 reviewer 明確退回的 `needs_fix` 輪數。中止、版本變動和新增發現不計。 |
| BLOCKERS / ESCALATED | 退回中標記為 `blocker` 的輪數與交給人處理的輪數。 |

例如 `codex exec -m gpt-6.3-astra {prompt}` 會記為 `gpt-6.3-astra`。模型取自啟動指令明示的
`--model` 或 Codex、OpenCode 的 `-m`，無法確認時顯示 `unknown`，包括既有 pane、預設模型或不透明的 wrapper。
執行中切換模型或供應商改派模型無法從指令得知。舊版沒有 `dispatch` 的輪次不納入統計。

在 `${XDG_STATE_HOME:-~/.local/state}/tmux-ai/draft-ready/<PR URL 雜湊>/review-rounds.json`，
`pr_url`、`dispatch.model`、`reviewer_model` 可對照 PR 與雙方模型。`dispatch.started`、`dispatch.head_sha`、
`dispatch.base_sha` 是 Draft 派工時的時間和版本，外層 `time`、`head_sha`、`base_sha` 是審查結果時間與受審版本。
同次 `issue-loop` 派工實作並交接新 PR 時，`dispatch.issue` 另記 Issue 編號、模型、開始時間、派工前 HEAD 和發現 Draft PR 時的 HEAD。
`--observe` 從交接檔恢復原派工資料。若新增欄位會讓交接檔超過 4 KiB，該檔省略派工統計欄位，恢復後該輪不納入統計。
GitHub 兩個 loop 的新審查輪次在 `timing` 保存 runner 實際觀測的時間。`observed_from` 從開始處理 PR、接管或上一輪獨立審查返回時起算，
`resumed` 表示這段從接管開始。`ci_wait_ms` 累計這段內進入 CI 等待階段的毫秒數，零代表未觀測到等待，不能推斷 CI 沒有執行。
`review_started` 與 `review_ms` 記錄獨立審查的開始時間及持續毫秒數，包含等候回覆，不含隨後的驗證。舊資料或計時異常缺少 `timing` 時，耗時未知。

只有進入獨立審查才留下輪次，未送審的失敗、花費、合併後回歸不在統計內。
模型組合的結果可用來追查修正過程，單靠退回次數無法認定缺陷的作者。

### 互動選取編號

在終端機省略編號時，`issue-loop` 和 `pr-loop` 會用 `gh issue list` 或 `gh pr list` 列出開啟中的項目（顯示編號與標題），依項目自身的標籤排除帶有 `--needs-human-label`（預設 `needs-human`，不分大小寫）的項目，再套用最多 100 筆的上限。傳入 `--needs-human-label ""` 會停用此過濾，列出所有開啟中的項目。可用 `--repo` 指定來源。

```bash
tmux-ai issue-loop --agent codex --dry-run
tmux-ai pr-loop --repo owner/repo --agent codex --background
```

內建 [fzf](https://github.com/junegunn/fzf)，不需要另外安裝。可輸入關鍵字搜尋，按 Enter 選取目前項目，或用 Tab 依序勾選多筆後按 Enter。按 Esc 取消。依選取順序處理，`--background` 也會先完成選取才提交。若沒有可選項目，會印出提示並直接結束，不啟動 agent 或提交 `--background` 任務。明確指定編號、`--file` 和 stdin（`-`）維持既有行為，不受互動清單過濾影響。

### 從檔案或 stdin 讀取編號

`pr-loop` 和 `issue-loop` 都可以直接列出編號、用 `--file PATH` 讀取一份檔案，或用單獨的 `-` 讀取 stdin。每次只選一種來源。在非互動環境必須明確指定來源。

```bash
tmux-ai issue-loop -f issues.txt -b
tmux-ai issue-loop - --dry-run < issues.txt
gh pr list --json number --jq '.[].number' | tmux-ai pr-loop - --dry-run
```

檔案和 stdin 使用相同格式。編號以空白、Tab 或換行分隔，會略過空行和去除前導空白後以 `#` 開頭的整行註解。例如下列清單會依序處理 15、12、19。

```text
# 先處理相依項目
15

12 19
```

派工前會驗證整份清單。空清單、重複編號或非正整數都會讓整批停止，編號錯誤會標出來源和行號。`--background` 在提交時就會保存解析好的編號，之後修改檔案不會改變已提交的任務。

### `loop` — 選擇處理 Issue 或 PR

`loop` 啟動時先用內建 fzf 選單詢問要處理 Issue 還是 PR，再把相同的編號與旗標交給
`issue-loop` 或 `pr-loop` 執行。

```bash
tmux-ai loop
tmux-ai loop 12 15 -R owner/repo -A codex -n
```

- 用 ↑、↓ 或 Tab 移動，Enter 或 Space 確認，Esc 取消整次啟動。
- 接受 `issue-loop` 與 `pr-loop` 的所有旗標，舊名稱也適用。`--help` 以 `(Issue only)`、
  `(PR only)` 標出只屬於其中一個指令的旗標，例如 `--issue` 和 `--draft-pane`。
  選了另一種類型時會直接報錯，不會派工。
- 選定後的編號選單、agent 選單、`--background` 和錯誤處理都由對應的指令負責。
  `Rerun:` 與背景工作顯示的是 `issue-loop` 或 `pr-loop`，重跑時不會再出現這個選單。
- 選單需要互動式終端機。腳本請直接呼叫 `issue-loop` 或 `pr-loop`。

#### 前景執行時停止與接續

`pr-loop`、`issue-loop` 和從 `loop` 選定的前景工作都可以按一次 **Ctrl+C**。
看到 `Stop requested` 後，runner 會顯示目前項目和等待原因，不再接下一項。
等名額時可以直接退出。Issue agent 即使已建立 Draft，也會等它完成測試和交接。
內建 Draft 任務已有可接管的回執時，runner 可以先退出，agent 仍可能在原 pane 工作。
獨立審查已開始時會先保存結果。正在寫入 GitHub 時會先核對結果。

例如執行 `tmux-ai issue-loop 12 15 -A codex`，在第一項交接時按一次 Ctrl+C。
退出時查看 `Completed`、`To resume` 和 `Not started`，依實際輸出的 `Rerun` 選擇接續方式。

```bash
# Issue 12 已完成，僅剩 15
tmux-ai issue-loop 15 --agent codex

# PR 40 的內建 Draft 任務仍可接管，接手後再處理 41
tmux-ai pr-loop 40 41 --agent codex --observe
```

請使用原工作目錄、tmux server、`TMPDIR` 和 `XDG_STATE_HOME`。有 `--observe` 時，
首項會核對原 pane、任務和版本，沿用仍有效的成果，不會重送原指令。
若提示無法確認，先檢查原 pane、Git 分支和 PR 現況，確認 agent 已停止再重新派工。
自訂指令沒有內建 Draft 回執，可能需要等到 PR 階段改變。全部完成時無須重跑。

**再按一次 Ctrl+C 會強制取消**，可能中斷非互動 agent、留下未確認的寫入或未送出的輸入。
請先檢查成果再重跑。SIGTERM 和背景 `jobs stop` 的行為不變。

### `pr-loop` — 依 PR 狀態派工

可以[互動選取編號](#互動選取編號)，也可以[從檔案或 stdin 讀取編號](#從檔案或-stdin-讀取編號)。

可透過[設定檔](#loop-的-agent-預設值)、共用的 `--agent` 或各階段的旗標指定 agent，runner 會依 PR 狀態送出內建提示詞。

```bash
tmux-ai pr-loop 333 334 335 --repo owner/repo \
  --draft claude --ready codex --wait-ci
```

此模式可從一般 shell 或 tmux 執行，需安裝 tmux、已登入的 GitHub CLI，以及指定的 agent。
`--draft` 和 `--ready` 接受執行檔路徑或由 tmux 的 shell 執行的啟動指令。
啟動指令有參數時，請將整串指令引起來，例如 `--ready 'agy --dangerously-skip-permissions'`。
如需使用自己的 agent 指令，請同時指定 `--draft-command` 和 `--ready-command`。
兩者都接受單行文字，runner 會將 `{pr}` 換成 PR 編號。

**非互動派工**

`issue-loop` 與 `pr-loop` 的 agent 旗標和設定檔共用相同語法。Codex、Pi、oh-my-pi、OpenCode 和 AGY 可用
`{prompt}` 指定每輪提示詞的位置。它必須是獨立參數，只能出現一次，請勿在指令內另加引號。
Runner 會加入各工具所需的對話參數，並保留提示詞中的換行和引號。
`{prompt}` 不會切換執行模式；使用下列非互動指令或明確指定非互動模式
時才會解讀提示詞位置。互動式指令仍原樣交給 shell，不解析 `{prompt}`。

單寫 `codex`、`agy`、`opencode` 或 `pi` 會啟動互動介面。既有的 `opencode run`、`pi -p` 和 `pi --print`
省略 `{prompt}` 時，仍會將提示詞加在最後。兩種寫法都支援 `direnv exec DIR` 和
`ollama launch AGENT ... --` 前綴。

```bash
tmux-ai issue-loop 12 15 --repo owner/repo \
  --draft 'opencode run {prompt}' --ready 'direnv exec . pi -p {prompt}'

tmux-ai pr-loop 333 --repo owner/repo \
  --draft 'ollama launch pi --model qwen3-coder -- -p {prompt}' \
  --ready 'direnv exec . ollama launch opencode --model qwen3-coder -- run --standalone {prompt}'
```

**[Codex CLI 非互動模式](https://developers.openai.com/codex/noninteractive/)**

```bash
tmux-ai pr-loop 333 --agent 'codex exec -s workspace-write'
tmux-ai issue-loop 12 --issue 'codex exec {prompt}'
```

`auto` 會辨識 `codex exec` 和 `codex e`。每輪透過標準輸入傳入提示詞，`{prompt}` 可省略。
Runner 會加上 `--json`，在 pane 顯示 Codex 的回覆，並從 `thread.started` 取得 thread ID。
同一 pane 的下一輪會用 `codex exec resume <ID> -` 續接。缺少 ID、ID 改變、未收到
`turn.completed` 或程序失敗時，該輪會報錯。請勿自行指定 `resume`、`--last`、`--ephemeral`、
`-C` 或 `--worktree`。請先設定所需的檔案寫入與網路權限，runner 不會自動放寬沙箱限制。

**[Codex App Server 串流模式](https://developers.openai.com/codex/app-server/)**

```bash
tmux-ai pr-loop 333 --draft 'codex app-server'
tmux-ai issue-loop 12 --issue 'codex app-server -c sandbox_mode=workspace-write'
```

可沿用 Codex CLI 的 ChatGPT 訂閱登入。先用 `codex login status` 確認登入方式。
已用 Codex CLI 0.178.0 驗證。每輪由 runner 透過 stdio 傳送提示詞，無須指定 `{prompt}`。
同一 pane 下一輪以 `thread/resume` 續接。只有對應的 `turn/completed` 回報成功且程序正常退出才算完成。

Agent pane 隨 `item/agentMessage/delta` 顯示文字片段，也顯示指令、檔案變更和工具的執行狀態。
不印出工具參數或原始輸出。可使用 `-c`、`--config`、`--enable`、`--disable`，
請勿指定 `--listen`。Runner 沿用 Codex 權限設定，收到需要人工授權或輸入的請求時會報錯並停止該輪。

**oh-my-pi（omp）**

請使用支援 [`--print` 和 `--session-id`](https://github.com/can1357/oh-my-pi/blob/main/docs/cli-reference.md) 的版本（已驗證 19.7.0）。
先確認 tmux 能找到 `omp`，或使用執行檔的絕對路徑。

```bash
tmux-ai issue-loop 12 --agent 'omp -p {prompt}'
tmux-ai pr-loop 333 --draft 'omp --print' --ready codex
```

`auto` 會辨識 `omp -p` 和 `omp --print`。省略 `{prompt}` 時，runner 會將提示詞放在最後。
未指定 `--mode` 時，runner 會自動加上 `--mode json`，與 Pi 共用即時進度顯示。每份新任務都會使用新的 `--session-id`。
tmux-ai 僅支援 omp 非互動派工，會略過封存，對話由 omp 自行保存。

**Antigravity CLI（AGY）**

先用官方 `agy` 登入個人 Google 帳號並選擇方案，確認工作目錄和工具權限。
[無頭模式](https://antigravity.google/docs/cli/headless/) 沿用 CLI 的登入狀態，
tmux-ai 不需要取得 OAuth 憑證，也不會自動加入免確認旗標。

```bash
tmux-ai pr-loop 333 --draft 'agy -p {prompt}' --ready codex
tmux-ai issue-loop 12 --agent 'agy --print {prompt}'
```

`-p`、`--print` 和 `--prompt` 後須緊接 `{prompt}`，若旗標放在指令最後可省略提示詞位置。
每輪執行一次原版 CLI。Runner 自行加入 `--output-format stream-json`，在 agent pane 即時顯示回覆片段和工具開始、完成或失敗的狀態。
工具參數和輸出不會顯示。Runner 從最後成功的 `result` 事件取得
`conversation_id`，同一 pane 下一輪以 `--conversation` 指定該 ID。請勿自行指定輸入輸出格式、
續接旗標或互動提示詞。結果失敗、ID 缺失或改變時，該輪會報錯。不同 pane 各自建立對話。

依 [Google 使用條款](https://antigravity.google/terms/)，請以官方 CLI 作為工具或子代理使用，
遵守方案用量限制，勿將它改為原始模型代理服務或跨使用者共用個人額度。

Draft 和 Ready 可用 `--draft-mode`、`--ready-mode` 指定模式。
Issue 實作預設沿用 Draft，可用 `--issue-mode` 覆寫。
獨立審查和範圍審查可分別用 `--reviewer-mode`、`--scope-mode` 覆寫模式。
為角色指定其他指令時，使用該 preset 的模式或 `auto`。補充審查共用 `--extra-review-mode`，
混用不同工具時建議保留 `auto`。

| 模式 | 行為 |
|---|---|
| `auto`（預設） | 依啟動指令辨識，未辨識時使用互動模式 |
| `interactive` | 使用原本的 tmux 輸入框派工，請提供會開啟互動介面的指令 |
| `codex` | 直接指定 Codex 時自動補上缺少的 `exec`，以 JSON 事件追蹤對話 |
| `pi` | 使用 Pi 的非互動與 session 參數，直接指定 Pi 時自動補上缺少的 `-p` |
| `omp` | 使用 oh-my-pi 的非互動與 session 參數，直接指定 `omp` 時自動補上缺少的 `-p` |
| `opencode` | 使用 OpenCode 的非互動與 session 參數，直接指定 OpenCode 時自動補上缺少的 `run` |

```bash
tmux-ai pr-loop 333 --repo owner/repo \
  --draft 'direnv exec . pi' --draft-mode pi \
  --ready 'ollama launch opencode --model qwen3-coder' --ready-mode opencode \
  --dry-run
```

`--dry-run` 可預覽該階段實際使用的指令。Ollama 的模型參數放在 `--` 前，agent 的參數放在後面。
明確指定 `codex`、`pi` 或 `opencode` 模式時，runner 也會為 `ollama launch` 補上缺少的 `--`。
自訂 wrapper 若無法自動辨識，可指定對應的模式。Wrapper 本身要啟動非互動 CLI，並轉交
runner 附加的 session 參數和提示詞參數。Codex wrapper 也要轉交標準輸入並保留 JSON 事件。

`direnv exec .` 每輪從 agent 工作目錄載入環境，適用於既有 tmux server 和 `--background`。
若使用 `--isolated`，專用 clone 可能沒有原本的 `.envrc`，可指定固定目錄，
例如 `--ready 'direnv exec /home/me/project pi -p'`。請先確認該目錄的 `.envrc`
可信且已獲授權，runner 不會執行 `direnv allow`。查詢版本及 OpenCode 匯出、匯入 session
也會透過 direnv。恢復對話時，相對路徑以恢復時選用的工作目錄為準。

非互動指令以空白分隔參數，不解析內層 shell 引號或變數。請先設定登入與工具權限，
runner 不會自動開啟免確認模式。請讓 runner 指定 session 和工作目錄。
每次獨立審查會建立新 session。Pi 和 OMP 收到不同的 `prompt.txt` 路徑時會自動開新對話，
包括同一支 PR 的下一輪修正。pane 和工作目錄保持不變，同一份任務的提醒沿用原對話。
`--observe` 只恢復監看時不會另開對話。其他 agent 仍沿用同一 pane 內該角色的 session。
停用封存仍會指定 session ID。啟用封存時，同一次 Pi 啟動可能保存多份對話，
可用 `tmux-ai agent-sessions resume LAUNCH --session SESSION_ID` 選擇要恢復的對話。
透過非互動指令派送檔案任務時，runner 會在每輪子程序的環境變數 `TMUX_AI_TASK_FILE` 提供當輪
`prompt.txt` 的絕對路徑。對話壓縮後若摘要中有多個舊目錄，交接前可用
`cat "$TMUX_AI_TASK_FILE"` 重讀本輪指示，確認回報檔案的位置。

非互動的 `pi -p`、`pi --print`、`omp -p` 或 `omp --print` 預設會自動加上 `--mode json`。在 agent 的 tmux pane
可以即時看到回覆的文字、工具名稱和執行狀態（如 `[bash] started`、`[bash] done`、`[bash] failed`）。工具執行期間若沒有新事件，畫面會暫停更新。
串流顯示會略過思考內容、工具參數與結果原文。stderr 仍直接顯示。
這也適用於 `direnv exec`、`ollama launch pi` 和 `ollama launch omp`。若指定了 `--mode`（例如 `--mode text` 或 `--mode=json`），
或透過自訂 wrapper 啟動，則保留原本的輸出方式。已經啟動的 pane 不會切換模式。

每次派工在 tmux pane 執行一次 CLI，可以 attach 查看輸出。Runner 透過本機 Unix socket
將提示詞交給 pane 內的 tmux-ai，再以單一參數傳入 CLI，無須等待輸入框或送 Enter。
內建任務仍須讀取任務檔並建立回執。程式以非零狀態退出時會回報錯誤，正常退出後仍須有
可核實的 GitHub 狀態或交接報告。取消或逾時時，runner 會要求本次啟動的非互動程序群組停止。
若 CLI 連到獨立的背景服務，請另外確認服務端的工作狀態。

內建提示詞會指定完整的 GitHub PR URL，要求 draft agent 修正並驗證後提交 Ready 候選版本，
ready agent 則依 repo 規則審查、合併或入列。Draft 候選須先通過獨立審查，
啟動模式會在這支 PR 的 tmux session 另開視窗，啟動新的 reviewer agent 做這次審查，審查完關閉；
範圍審查與 `--extra-review` 也一樣。Runner 向 GitHub 核對 head、live base 與送審所需的
CI，驗收通過後才轉 Ready。若 PR 提早轉 Ready，runner 會停止並顯示原因。
基底分支的 GitHub 必要 checks 由 runner 自行讀取。內建提示詞要求 agent 不要查詢 branch
protection 設定；token 沒有管理權限時，讀不到這些設定不算缺少證據。
獨立審查只判斷 diff 與保存的發現，不列出 checks，也不必自己重跑測試、lint 或實機驗證；
審查環境跑不了，或證據由作者提供，都不是退回的理由。轉 Ready 前，runner 要求 GitHub 對這個
head 回報的每個 check 都已通過或略過（同名 check 以最新一次執行為準），且 GitHub 設定的
必要 checks 都已回報。覆蓋率、code scanning 等其他規則由 GitHub 在合併時執行，tmux-ai 不另外檢查。
作者、審查者與合併者可以是同一個 GitHub 帳號。GitHub 不允許核准自己的 PR，所以內建提示詞
以 tmux-ai 的獨立審查為準，不要求、也不等待 GitHub 核准；補充審查以 PR 留言發布結果。
為避免審查與修正互相推高複雜度，內建提示詞要求所有 reviewer（獨立審查、Ready 審查與補充審查）
依 PR 與關聯 issue 的目標比例審查：只有實際使用時會遇到的缺陷才阻擋；罕見情況只有在遺失資料、
外洩秘密、crash 或使 live base 上可用的行為退步時才阻擋，其餘接受 PR 說明寫明的限制或列為 follow-up，
不要求新增保存的狀態、欄位、旗標或特例；不要求相容同一 PR 未合併版本寫下的狀態，也不要求把其他
issue 或 PR 的工作併入。只剩 follow-up 時不擋 PR。Draft agent 則以最小的改動修正發現，優先修正或
簡化既有程式與紀錄；罕見情況需要新機制，或連續的發現落在同一段程式時，停止逐案修補，依架構分析修正設計、縮小
PR 範圍或在 PR 說明寫明限制，且不把其他 PR 或 issue 的工作併入本 PR。
直接合併時，若獨立驗收後只有 live base 改變，Ready agent 會用 `repair.json` 交回 Draft，
由 Draft agent 依最新 base 重新送審。派送前已發現變動時，runner 只派送交回 Draft 的任務，
不授權合併。即使沒有程式碼變更也要重新驗收，無須只因 base 前進就 rebase 或標記 `needs-human`。
派送 Ready agent 前與第一次看到入列時，runner 會再核對已驗收的 head 與 live base；
確認入列後只鎖定 head 與審查發現，因此前面的佇列項目合併、base 前進時仍會繼續監看。
每次入列都以 GitHub 的入列事件（原生佇列事件或 `merge-queue` 標籤事件）識別，
重新入列會產生新事件，須再次符合已驗收的 live base。沒有事件 ID 時，每次入列查詢都要重新核對 live base。
佇列 bot 移除標籤後，runner 會保留已識別的入列確認，並沿用佇列逾時等待合併。
觀察到 PR 轉回 Draft 時會清除 Ready 核准和入列確認。
直接以 Ready 開始、且沒有本機 Draft 驗收記錄的 PR，沿用原本的 Ready 流程。
Runner 在 `${XDG_STATE_HOME:-~/.local/state}/tmux-ai/draft-ready` 保留已收到的審查發現
及驗收記錄。獨立 reviewer 退回有效的 Draft 候選時，runner 會在同一輪把保存的發現
交給 Draft agent，等待它提出新候選並再次獨立驗收。每次交接前都會核對 Draft
指派、head 與 live base；發布 CI 結果前也會確認記錄的 agent 仍在原 pane 的前景，
tmux 暫時查不到時保留交接供 `--observe` 恢復，pane 已換手則不發布。若同一候選經修正交接後再次收到相同發現，或已達
`--max-actions`，runner 會停止。重跑時也會附上先前的發現。
若等待 Draft agent 結束時指派、HEAD 或 live base 已變動，runner 會在貼上修正任務前放棄舊交接，
重新查詢 PR。確認仍為 Draft 後，若原任務已交回符合目前版本與指派的候選，就直接重新審查；
否則會附上保存的發現，請 agent 提交新候選。未送出的修正任務不計入 `--max-actions`，也不重設階段期限。
若已貼入互動式 pane 才發現版本變動，runner 會停止且不送 Enter，避免下次輸入接在殘留文字後面。
runner 若在退回後、送出修正任務前結束，以 `--observe` 接續時會恢復同一個 Draft 任務。
最後一輪若是獨立 reviewer 以阻擋發現退回同一次提交（同一個 Draft 任務的同一份候選回報，且 HEAD、live base 與 Draft 指派相同），
而且保存的發現與該次退回時記下的相同，runner 不再啟動 reviewer，也不記錄新的審查輪次，直接送出該次退回的修正任務。
退回之後若又保存了新的發現，或該輪沒有記下發現的快照，runner 會照常重新審查。reviewer 核准後才發現較新發現的
`findings_changed` 輪次不是對該次提交的退回，接續時也會重新審查。

獨立 reviewer 退回時要依兩個面向分類最嚴重的發現。`severity` 分為 `blocker`（資料遺失、安全外洩、
crash，或破壞 live base 上可用的行為）、`major`（沒有達成關聯 issue 的要求，或在專案實際會遇到的輸入上出錯）
和 `minor`（其他情況，包括只為了測極限而構造的輸入）。`scope` 分為 `regression`（比 live base 差）、
`in_scope`（關聯 issue 的期望結果沒有達成）和 `edge_case`（超出關聯 issue 的要求，或只發生在構造的輸入）。
只有 `blocker`，以及 scope 為 `regression` 或 `in_scope` 的 `major` 會擋住 Draft。其他發現不保存成待修
發現，runner 照常核對 checks 並轉 Ready，同時在該輪記錄中標上 `follow_up`、把發現存在 `follow_up_finding` 並印出內容，
轉 Ready 後也在 PR 留言貼出受審的 HEAD、分類與發現，供你另外追蹤（留言失敗只印警告，不影響轉 Ready）。
沒有分類或分類值無效的退回一律視為阻擋，舊版 reviewer 的行為不變。
live base 本來就有、候選版本沒有加劇的問題不算 `regression`。若你已在 PR 說明記錄這個問題改由另一個 issue 追蹤，
reviewer 會在候選 HEAD 與 live base 跑同一個重現案例，把它分類為 `edge_case`，並在理由寫下重現方式、兩個 SHA 的結果與追蹤 issue；
這個比對會隨該輪記錄保存，同一 HEAD 與 live base 的後續審查讀得到。沒有比對證據，或候選版本讓問題變嚴重時，照一般分類處理。

連續阻擋的審查輪數（從上一次通過算起；`aborted`、`revision_changed` 與 `findings_changed` 不計入，也不會中斷計數）達到
`--max-review-rounds` 時，runner 會停止修正迴圈並以錯誤結束，請你決定縮小範圍、改變做法或手動合併。
重跑時若次數仍達上限，runner 不會再派送 Draft 修正任務（包括 CI 失敗後的修正），也不會再啟動 reviewer。可在原指令加上 `-m 12` 把上限提高到 12 輪，或用 `-m 0` 取消此上限。
每輪記錄都存有當時的連續阻擋輪數，所以即使紀錄只保留最近 50 輪，大於 50 的上限仍會生效。
上限或 System One 讓 runner 停下時，觸發的那一輪會標上 `escalated`，`next_action` 記為交給人處理，
不會再指示 Draft agent 修正。System One 的停止只作用於當次執行，你決定繼續時重跑即可。
連續兩輪阻擋的發現提到相同檔案時，runner 在下一個 Draft 任務提醒 agent 先檢查做法本身或範圍是否需要調整，
再逐案修正。連續三輪阻擋都落在相同檔案（每輪與前一輪至少有一個相同檔案；中止或版本已變的輪次不計數也不中斷）時，
runner 在記錄第三輪前，讓範圍審查 agent 以軟體架構師（SA）的角色分析根因。
`pr-loop` 和 `issue-loop` 都沿用 `--scope` 或 `loop.scope_agent`，預設使用 Ready 的指令和模式。
SA 只讀取 PR 說明、關聯 issue、相對於 live base 的 diff 和這三輪發現，追查哪個元件最先違反預期行為。
它只寫審查報告，不修改程式或 GitHub 狀態。

- `keep` 表示設計合理，缺陷可以局部修正。SA 在 `reason` 指出哪個需求需要這段程式。runner 將理由記在該輪的
  `scope_review`，下一個 Draft 任務會附上它，請 agent 以最小改動修正，並把理由補進 PR 說明。
- `redesign` 表示需求成立，但現有設計導致反覆出錯。SA 在 `reason` 說明需求和證據，另附
  `redesign` 物件，包含根因 `root_cause`、負責的元件 `owner` 和修正方向與回歸案例 `repair`。
  runner 將理由和建議分別記在該輪的 `scope_review` 和 `redesign`，交給 Draft agent 核實後在原需求內修正、測試並重新送審。
- `narrow` 表示 PR 新增了需求以外的機制。SA 提出要移除的機制、取代它的簡單規則和後續 issue。
  runner 在 PR 留言貼出提案、加上 label 並停下。請把決定寫進 PR 說明，移除 label 後重跑。
- `insufficient_evidence` 表示證據不足，SA 會在理由中說明缺少的證據。這時或審查失敗（沒有回報、格式錯誤）時，
  由 Draft agent 自行判斷是否縮小範圍。若要縮小，寫一份以 `Scope proposal:` 開頭的 `blocker.json`，
  runner 照下方 blocker 流程停下。否則照常修正並在 PR 說明補一句這段程式為何必要。

PR 說明已記錄你的範圍決定時，兩種 agent 都依該決定進行。每段連續輪次只在第三輪審查一次，之後恢復一般提醒，
`--max-review-rounds` 仍是最後的上限。

#### Draft 候選版本與交接恢復

GitHub 的 `pr-loop` 和 `issue-loop` 共用以下流程。每輪 Draft 任務都有獨立目錄。
最後一次 push 後、開始確認送審條件前，Draft agent 執行本輪 `prompt.txt` 中的
`draft-candidate begin`。命令核對 PR URL、編號、使用中的任務與 `received` 回執，
記錄已推送的 `headRefOid`、目標分支即時 tip `baseRef.target.oid` 和最近一次轉回 Draft 的事件。
查不到 live base、Draft 歷史不完整或 GitHub 查詢失敗時停止。不得用可能落後的 `baseRefOid` 補值。
派工時的 HEAD 可能早於最後一次 push，不能當成送審證據。

Agent 依輸出的版本核對工作樹、測試和 CI，通過後執行 `draft-candidate submit --verified`，
只提供單行驗證摘要和選填的反駁。命令重新查詢同一個 PR，核對版本、Draft 事件和任務回執。
runner 在 `$XDG_STATE_HOME/tmux-ai/draft-ready/<PR URL 摘要>/`（預設以
`~/.local/state` 為根目錄）用 `active-draft.json` 的摘要區分任務，保存
`<摘要>-draft-version.json` 和 `<摘要>-verified.json`。這兩筆紀錄各寫入一次，
同樣的命令可重跑，內容不同會拒絕覆寫。任務目錄中的同名短檔是供讀回的副本，
修改或刪除副本不會改變送審版本或結果。兩個命令都不派工、不轉 Ready。
獨立 reviewer 會看到作者摘要，runner 仍會核對審查結果和 GitHub checks。
本機 forge 繼續使用原本的交接流程。

**同一任務的恢復方式**　使用原 runner 的工作目錄、`TMPDIR`、`XDG_STATE_HOME`、tmux server 與參數。
確認沒有其他 runner 正在處理同一任務，原 pane 和 agent 仍相同。若 `submit` 已成功，
直接以原 loop 加 `--observe` 接回。runner 會重查版本，無須重做作者已完成的工作。
同一任務另有 SHA 填錯的 `ready.json` 時，runner 保存原檔，僅採用已綁定且仍有效的結果，
顯示 `category=handoff repair=true`。這項修復不派工、不增加阻擋審查輪次，也不會跳過獨立審查。
若中斷點在審查通過已落盤、尚未開始 Ready 請求之間，只有最後一輪的任務、結果、版本、
Draft 事件和保存發現全部相符，才能沿用該次審查。runner 仍重查 CI 和版本。有未確認的 Ready
請求時先核對 GitHub 狀態，避免重送。
如果只完成 `begin`，可重跑它核對版本，補完未確認的檢查後再送出。
只有舊版任務回執可單獨使用完全相符的 `ready.json`。新任務缺少綁定結果或舊版任務 SHA 不符時，
runner 在該 PR 的 state 目錄保存
`original-ready-<任務摘要>.json` 並印出本輪命令。保留原檔，不要手改 SHA。
沒有驗證前快照時，必須重新確認哪些檢查涵蓋這一版，缺少證據的部分要重驗。
例如使用合併提交跑 CI 時，可核對該次實際 checkout 的提交與兩個父提交，看是否涵蓋
`begin` 顯示的 HEAD 和 live base。只看到目前的兩個 SHA 或綠色狀態不足以推斷先前驗證的版本。
升級前只存在任務目錄中的兩階段交接，請在原任務重新執行 `begin`、確認證據並 `submit`。

如果原任務已清除或被取代，請勿重建目錄。確認舊工作已停止後，省略 `--observe` 重新派工。

以下範例的 `PR_URL` 和 `TASK` 請用診斷列出的值。兩個 loop 擇一恢復，沿用原本的角色與旗標。

```bash
PR_URL=https://github.com/owner/repo/pull/42
TASK="${TMPDIR:-/tmp}/tmux-ai-pr-task-本輪目錄編號"
tmux-ai draft-candidate begin "$PR_URL" "$TASK"
# 在此核對輸出的 HEAD、live base，完成檢查後填入實際結果
read -r -p '本版已通過的檢查與結果：' RESULTS
tmux-ai draft-candidate submit "$PR_URL" "$TASK" --verified "$RESULTS"
# 提交成功後，依原本入口選一行
tmux-ai pr-loop 42 --repo owner/repo --draft-pane %1 --ready-pane %2 --observe
# tmux-ai issue-loop 12 --repo owner/repo --agent codex --observe
```

**版本確實改變時**　比對錯誤中的預期與實際 phase、HEAD、live base。
若已推送新 HEAD、目標分支前進或 PR 重新轉回 Draft，舊快照不能換標。
命令、輪詢、CI 或恢復過程偵測到變動時，會在 PR 的 state 目錄留下 `<摘要>-draft-expired.txt`。
診斷包括 `category=head`、`live_base`、`phase` 或 `assignment` 和 `repair=false`。
即使分支又回到原 SHA，也不可重用過期的驗證。
Draft 任務進行中修好 CI 失敗而 push 新 HEAD、或目標分支前進時，兩個 loop 保留已推送的工作與審查發現，
直接換成新任務，重新確認受影響的檢查並重新獨立審查，不因版本變動停止 runner。
若在獨立審查期間才發現 HEAD 或 live base 已變，runner 會把該輪記為 `revision_changed`，
捨棄舊結論。只要仍是同一次 Draft 指派且原任務的過期紀錄已保存，就會自動派送新任務重新驗證。
其餘情況先確認原工作已停止，
檢查 PR 和 pane。仍為 Draft 時，以原命令省略 `--observe` 建立新任務，重新確認受影響的檢查並重新獨立審查。
若已離開 Draft 或 Draft 指派已變，先核對 Ready 或佇列狀態，不可用舊任務授權合併。
單純查詢失敗時，排除原因後重試失敗的命令，或以 `--observe` 接回原任務。

Draft agent 認為某個保存發現不成立、不打算為它改程式時，可在 `submit` 加上
`--disputed '單行反駁，寫明是哪個發現、為何不成立'`。runner 會把反駁帶進獨立審查的提示詞，要求 reviewer 回應反駁，
而不只是重述原本的發現。reviewer 若仍因那個被反駁的發現退回，要在 verdict 加上 `"upholds_disputed":true`；
這代表兩個 agent 意見不一致，多跑幾輪也不會收斂，runner 會立刻停下，照上限或 System One 停止的流程在 PR 留言列出
Draft agent 的反駁與 reviewer 的理由、加上 label，不等連續阻擋輪數達到上限，也不做範圍審查。
沒有反駁、reviewer 因其他發現退回，或 reviewer 接受反駁時，照常計數。

runner 因上限或 System One 停下時，會在 PR 留一則留言，寫明停止原因、連續阻擋輪數、最後一個阻擋發現與
`review-rounds.json` 的位置，並加上 `--needs-human-label` 指定的 label（預設 `needs-human`；repo 沒有這個 label 時
會先建立）。PR 維持 Draft。這個 label 也是暫停開關：pr-loop 與 issue-loop 遇到帶有它的 PR 會跳過，不派送任務也不審查，
issue-loop 會繼續處理下一個 issue。runner 執行中由你加上這個 label 時，runner 會在下一次把 PR 交給另一個 agent（派送 Draft／Ready 任務、啟動獨立審查、範圍審查或 `--extra-review`）前停下並以錯誤結束，不再留言；已在工作的 agent 會做完手上的任務。查詢 label 失敗時照常繼續。你決定好之後移除 label 再重跑即可繼續；若是上限讓 runner 停下，還需要提高
`--max-review-rounds`。PR 已經帶有這個 label 時不會再留言。`--needs-human-label ""` 停用留言、label 與暫停。
Draft 或 Ready agent 回報 blocker（`blocker.json`）時也一樣：runner 在 PR 留言貼出 blocker 內容與 HEAD，加上同一個
label。若 `issue-loop` 還有下一筆，貼標成功後會等目前的 agent 結束任務，再繼續下一個 Issue。
`pr-loop` 或已到最後一筆的 `issue-loop` 仍會停下並回報錯誤。請決定如何繼續，並把範圍決定或接受的限制寫進 PR 說明，讓獨立審查可以依據；之後移除 label，
不加 `--observe` 重跑，讓 runner 派送新任務。`--observe` 接回的 Draft 任務會沿用原本的 `blocker.json`，在同一個 HEAD
立刻再次停下；Ready PR 則會跳過初始派送，沒有 agent 工作。

**從 runner 輸出看各階段耗時**

`issue-loop` 和 `pr-loop` 會在階段切換時印出 `timing`。在互動式終端機（含 tmux），每次輪詢會在同一行更新目前階段、階段耗時和總耗時。遇到警告、重試或 pane 訊息時，runner 會先移除計時行，印完訊息再恢復顯示。窄視窗會截短計時行。階段結束、取消或失敗時會清除計時行。

檔案、pipe、背景日誌、`TERM=dumb` 和未設定 `TERM` 時使用純文字。同一階段距上次計時紀錄滿 10 分鐘後，下一次輪詢才會再印一次摘要。以下節錄同一次執行的輸出（SHA 已縮短）。

```text
Issue #12 timing: finished issue elapsed=10m0s total=10m0s
PR #40 timing: finished handoff elapsed=1m0s total=11m0s
PR #40 timing: finished draft elapsed=2m0s total=13m0s
PR #40 timing: current CI wait elapsed=0s total=13m0s
PR #40 timing: finished CI wait elapsed=3m0s total=16m0s
PR #40 timing: finished candidate elapsed=1m0s total=18m0s
PR #40 timing: round=1 HEAD=8f312a base=61ba93 review=4m0s outcome=passed
PR #40 timing: finished ready elapsed=2m0s total=24m0s
```

`elapsed` 是該段已過時間。`issue` 從派工到確認 Draft PR，`handoff` 到 PR 階段接手。
`draft` 包含 agent 作業，只有交給 runner 輪詢的 CI 才另列為 `CI wait`。
`candidate` 從讀到候選回報開始，`review` 包括啟動與收尾獨立 reviewer，
後續的版本與 checks 複驗另列為 `verification`。每輪的 `base` 是當時的 live base。
`ready` 包含後續審查與等待合併。

`total` 從 Issue 派工算到目前或觀測到合併。直接接手 PR 時從開始追蹤 PR 起算。
並行工作只算一次。用 `--observe` 恢復 Draft 時，沿用回執中的 Issue 或 Draft 派工時間，
包含停機時間。無法還原的階段耗時、缺漏或異常的時間顯示 `unknown`。
完整階段計時見 runner 輸出，較新的審查紀錄另有 CI 等待及獨立審查計時。runner 不從 pane 存活時間推算本機測試耗時。

Draft 獨立 reviewer 應先驗證暫存檔的 JSON 和欄位型別，再原子改名為 `verdict.json`。
遇到空檔、JSON 語法錯誤或欄位型別解碼失敗時，每輪最多補交一次，沿用原階段期限。
原 reviewer 還在工作時，runner 等它原子替換檔案。確認工作結束後仍無有效結果時，
runner 重新核對候選版本與指派，再用新任務目錄派工。兩種補交方式共用一次額度。
審查紀錄的 `verdict_errors` 只保留錯誤摘要，`verdict_retries` 記錄補交次數（省略代表零）。
補交仍無效時只記一輪 `aborted`，不增加阻擋輪數。確認 reviewer 已停止後，可用原選項加上
`pr-loop --observe <PR>` 接續已保存的 Draft。

直接執行 pr-loop 或從 issue-loop 交接時，reviewer 可在退回的 `reason` 開頭標示驗收項目，
例如 `[#250 case 2 HEAD=failed base=missing]` 表示 issue #250 驗收清單的第二項，候選失敗，尚缺 live base 對照。
兩邊各填 `passed`、`failed` 或 `missing`。最近相鄰兩輪都明確退回同一項且候選都未通過時，
runner 會在輸出與下一次交接並列兩輪版本及 reviewer 自述。這些結果未經 runner 核實，
兩邊都失敗也不能推論同因。項目不明或清單順序有變時請省略標記。釐清交付範圍後仍須獨立審查。

每輪獨立審查的結果會寫入同一目錄的 `review-rounds.json`，保留最近 50 輪。每筆記錄受審的
HEAD、live base、結論與下一個具體動作，以及受審的候選回報識別碼 `submission`（reviewer 退回的 `needs_fix` 輪次另記 `reviewer_rejected` 與保存發現的快照 `findings_digest`），並分開記錄 checks：`reported_checks` 是 reviewer 列出的名稱，
僅代表其說法；`verified_checks` 只在該輪通過、runner 已在 GitHub 核實這些 checks 在受審版本通過時寫入。結論分為
`passed`（通過且 checks 已核實）、`needs_fix`（獨立 reviewer 以阻擋發現退回）、
`findings_changed`（reviewer 核准後才有較新的發現，核准不適用，處理該發現後須重新審查；不算阻擋輪次，也不中斷連續阻擋的計數）、
`revision_changed`（審查期間 HEAD、live base 或 Draft 指派改變）和 `aborted`
（沒有可用的結論或證據，例如 reviewer 中斷、結論格式不符、checks 未通過或查詢失敗）。
審查中止時，runner 會立即印出受影響的 HEAD、base 和缺少的證據。連續兩輪以相同方式失敗時，
記錄會標上 `repeated`，runner 提示先檢查共用的交接流程（收件回執、pane、CI 交接、GitHub
版本核對），再決定下一輪的修正範圍。連續兩輪 `needs_fix` 的發現提到相同的原始碼檔案時，也會標上
`repeated`，提示改為檢查做法或範圍。退回的記錄另含 reviewer 的 `severity` 與 `scope`；
帶有非阻擋發現的輪次標上 `follow_up`，發現內容另存在 `follow_up_finding`；即使該輪之後因 checks
未通過或查詢失敗而 `aborted`，`reason` 改記中止原因，發現也不會遺失，重跑時的摘要仍會列出。
`blocking_rounds` 記錄到該輪為止的連續阻擋輪數；`escalated` 標記讓 runner 停下並交給人的輪次。

Runner 每次啟動時，第一次讀到 GitHub 版本後會列出最近五輪，並對照 live HEAD 與 base 標示證據狀態：
`reusable` 表示在相同版本驗過，可以沿用；`re-verify` 表示通過的版本已被新的 HEAD 或 base 取代，
需要重新驗收；`superseded` 表示未通過的輪次已不適用目前版本；同一版本的 `aborted` 輪次標為
`not verified`，沒有可沿用的證據，需補上缺少的證據並重新審查。摘要將 checks 分為已核實與
「reported but not verified」兩類。只有標為 `reusable` 的輪次含已核實的證據。獨立 reviewer 也會收到同樣的摘要。這份記錄只供接手判斷，轉 Ready 仍以
`approved.json` 與 GitHub 的核對結果為準。
內建提示詞也可搭配已啟動的 pane 使用。
runner 會把完整提示詞放在本機的私有暫存檔，送給 agent 一段短指令來讀取。
會合併的 Ready 任務（沒有 `--ready-to-merge-label`）在短指令裡另外寫明授權 agent 以 `--match-head-commit` 合併或加入佇列：
Codex 的 auto review 這類核准機制只依使用者訊息判斷需要網路的指令，授權只寫在暫存檔裡時，會把 `gh pr merge` 當成未授權而拒絕。

#### 外部驗收候選版本

GitHub 的 `issue-loop` 和 `pr-loop` 使用內建提示詞時，可選擇在本機驗收 PR。預設關閉。
先在可信的 repo 預覽，確認後移除 `--dry-run`。預覽只顯示驗收計畫，不執行或印出驗收命令。

```bash
tmux-ai pr-loop 17 -R example/project -A codex --acceptance-command 'go test ./...' --dry-run
```

也可在使用者的 `~/.config/tmux-ai/config.yaml` 依 GitHub 回傳的 repo 名稱設定。
GitHub Enterprise 的鍵要包含主機名稱。CLI 優先，`--acceptance-command ''` 可單次停用。

```yaml
loop:
  acceptance_commands:
    example/project: 'go test ./...'
    kjelly/hufu: >-
      "$HOME/bin/verify-team" --team web-research --offline
      --checkout "$TMUX_AI_PR_WORKDIR" --base "$TMUX_AI_PR_BASE"
```

例如執行 `tmux-ai issue-loop 42 -R kjelly/hufu -A codex` 時，第二項委派給使用者自行安裝的
`verify-team` 包裝程式。由它選擇另一個 agent team、載入離線案例、等待完成並按實際結果退出。
成功送出工作或發表報告不足以判定通過。tmux-ai 不從 PR 讀取驗收命令或授權，也不自行啟用模型、SSH 或 VM。

- Draft agent 執行 `draft-candidate begin` 後，runner 依該次固定的 HEAD 和 live base 驗收。
  agent 在任務目錄讀取 `acceptance.json`。只有 runner 保存的相同版本與設定已通過，才接受 `submit --verified`。
  直接從 Ready 開始也會在補充審查和派工前驗收。獨立 reviewer 和 Ready agent 會收到結果摘要，無須發 PR 留言。
- Runner 用獨立臨時 Git 目錄取回 PR ref 和 live base，在 detached HEAD 執行 `sh -c`。
  提供 `TMUX_AI_PR_REPO`、`TMUX_AI_PR_NUMBER`、`TMUX_AI_PR_URL`、`TMUX_AI_PR_HEAD`、
  `TMUX_AI_PR_BASE` 和 `TMUX_AI_PR_WORKDIR`（目前工作目錄）。測的是 PR HEAD，沒有自動合併 base。
  執行前後核對本機 HEAD，並在執行後及交接前重查 GitHub。命令結束後移除目錄。
- 退出碼 0 才通過，126／127 表示無法啟動，其他非零表示失敗。沒有一般退出碼時記為 -1。
  準備失敗、逾時（沿用 `--phase-timeout`）、取消、版本變更和無法確認版本都會暫停交接。
  取消會停止命令的程序群組。runner 不會因此要求修碼、改變 GitHub checks 或阻擋手動合併。
- Runner 印出本機證據路徑，按 PR 保存最近一次的 URL、版本、命令指紋、耗時、結果與退出碼。
  摘要不含命令或原始輸出。重啟或由 Draft 轉 Ready 時，僅沿用同一 PR、HEAD、live base、命令文字的成功結果。
  若外部腳本或測試資料換版，請更新命令文字（例如加入版本參數）。
- 修復環境後，用原設定重跑。沿用現有 Draft 任務時加 `--observe`，通過後再完成該任務的 `submit`。
  版本或設定已改變時，確認舊 agent 已停止，再不加 `--observe` 啟動新任務。直接 Ready 尚未派工時也不加 `--observe`。
  重跑提示會遮住 CLI 驗收命令，請填回原值。

工作目錄隔離只保護原 checkout。命令以使用者權限執行並繼承環境，測試也可能執行 PR 內的程式碼。
請只對可信變更啟用，或由包裝程式提供沙箱和受限憑證。不要將密鑰寫入命令列或背景工作的設定。

#### Ready 前的補充審查

可重複指定 `--review-command` 和 `--extra-review`，讓多個 reviewer 在 Ready agent 接手前
把結果發佈到同一支 PR。Runner 先依指定順序執行外部命令，再依指定順序啟動互動 coding agent。
兩種 reviewer 可各自使用或混用，也可搭配已啟動的 Draft／Ready panes。Ready agent 仍負責
依 repository 規則審查、合併、入列或交付手動合併。

以下範例從 hufu 的 checkout 啟動 runner，先由 hufu 執行多模型審查，再交給 agy 審查：

```bash
hufu_review=$(cat <<'SH'
mise exec -- go run ./cmd/hufu run --team hufu-pr --new \
  --input 'pr.review-models=["ollama/deepseek-v4.1-flash:cloud","ollama/glm-5.3-flash:cloud"]' \
  "Review ${TMUX_AI_PR_REPO}#${TMUX_AI_PR_NUMBER}"
SH
)

tmux-ai pr-loop 91 --repo kjelly/hufu \
  --draft claude --ready codex --generic-prompts \
  --review-command "$hufu_review" \
  --extra-review 'agy --dangerously-skip-permissions'
```

外部命令由 `sh -c` 在 runner 的工作目錄執行，從環境變數取得目標 PR：
`TMUX_AI_PR_REPO`（`OWNER/REPO` 或 `HOST/OWNER/REPO`）、`TMUX_AI_PR_NUMBER`、
`TMUX_AI_PR_URL` 和 `TMUX_AI_PR_HEAD`。命令應在成功發佈審查結果後才以狀態碼 0 結束。
補充 reviewer 會在獨立 tmux pane 收到指定 PR URL 和 HEAD 的審查提示，將結果寫到 PR，
再回報發佈完成。若使用自訂 `--ready-command`，請讓該 skill 讀取 PR 上的留言和 review。

補充審查每次進入 Ready 時執行一輪，整輪受 `--phase-timeout` 限制。命令失敗、agent
回報阻礙或 PR 的狀態／HEAD 在審查過程中改變時，runner 會停止並保留已發佈的結果。
`--dry-run` 會列出 Ready 階段預計執行的 reviewer。
agent 確認已讀取後，runner 才開始等待 GitHub 狀態變化。任務檔開頭先要求 agent 讀完後、
執行其他指令前建立 `received` 回執，結尾再提醒一次，貼入 pane 的短指令也會提到這一步，
以免長篇審查意見把收件步驟擠到最後而被略過。收件等待與 agent 啟動分開計時：
送出滿一分鐘仍無回執時會提示仍在等待，直到收到回執、agent 退出或超過
`--task-receipt-timeout`（預設五分鐘）。逾時或 agent 退出時，runner 會停下並顯示
pane 與已等待的時間供檢查。

Draft 任務的 agent 可能略過收件步驟就開始修正，直到 `draft-candidate begin` 拒絕執行才補建回執。
因此 `pr-loop` 和 `issue-loop` 在 Draft 任務逾時後，只要原 agent 仍在原 pane，且最近 30 秒內
（`--task-receipt-timeout` 較短時以它為準）畫面顯示正在工作，就會繼續等同一份回執，不重送任務：

- **收件證據**　只有任務目錄中的 `received` 目錄算收件。畫面忙碌只影響等待時間，
  runner 不會代建回執，也不會因 HEAD 變動或模型判斷而視為已收件。
- **等待上限**　每次執行最多等 `--task-receipt-timeout` 的 12 倍（預設一小時），且不超過 `--phase-timeout`。
  畫面停在輸入提示、需要人工輸入或無法辨識時不延長，錯誤訊息會附上最後看到的狀態。
- **停止與接續**　按一次 Ctrl+C 可停止等待內建 Draft 回執，agent 仍可繼續工作。依提示加上 `--observe` 會核對原 pane 與
  Draft 指派，再以相同規則繼續等待。
- **換手**　原 agent 已結束且 pane 由其他程序使用時，即使出現回執也不採用。查詢不到 pane 時視為未知，不會另派任務。

使用 `--system-one-model` 且等待 AGY 收件逾時時，runner 會先檢查 pane 是否顯示正在工作、
需要人工輸入或已回到閒置的輸入提示。辨識出閒置提示時，runner 不呼叫模型也不延長期限。
畫面無法判斷時，runner 會核對 AGY 仍擁有原 pane，再把兩次畫面節錄送到 `--host` 的 Ollama 做分類，整段判斷最多六秒。
若 AGY 仍在工作，收件期限從原截止時間延長一次、最多一分鐘。runner 持續檢查原任務的
`received` 回執，模型結果只影響等待時間。偵測到需要人工輸入或閒置提示時，runner 會在
錯誤中指出原 pane。

Draft agent 會繼續修正可在該 PR 內處理的問題。Draft 或 Ready agent 遇到無法排除的
阻礙時會回報原因。runner 向 GitHub 核對 PR 階段及 head 後會顯示原因，停止整批並保留
pane。若 Draft agent 回到輸入提示後持續閒置，且 PR 仍是 Draft、沒有交接或有效的阻礙
回報，runner 會先核對 Draft 指派及 agent 是否直接擁有原 pane。只在無人連線、未共用且
輸入區沒有待送出文字時，才會提醒 agent 繼續任務，並在前景等待自己啟動的背景工作。Claude
與 Codex 以淡色顯示的 placeholder 或建議視為空白。提醒派送期間會短暫隔離 pane 輸入，
貼上後再確認內容，並由 tmux 送出 Enter 和恢復輸入。runner 中斷時，tmux 會在期限到達後
恢復輸入。同一次 runner 執行中，每個 Draft 任務最多提醒兩次，之後仍閒置
才停止。若 runner 出錯且無法確認 agent 已停止，會保留任務及 CI 交接目錄並印出路徑。

若問題可由 Draft 階段修正，Ready agent 會改寫 repair 交接檔，記錄審查的 head SHA 和原因，
再把 PR 轉回 Draft。GitHub 可能稍後才顯示 Draft，runner 會在最多五分鐘內持續確認同一支 PR
是否在該 head 轉為 Draft。確認後，runner 等 Ready agent 回到輸入提示，再派送 Draft 指令，
並在提示詞附上審查的 head 和原因。五分鐘期限同時涵蓋 GitHub 查詢（包括 runner 每輪的 PR 狀態查詢）與輪詢間隔：
查詢會在期限到時中止，輪詢也不會睡過期限。若期限內沒有轉為 Draft，或 GitHub 在期限後才回報 Draft，
runner 會停止整批，並顯示 PR、審查的 head 和原因。PR head 已改變時，runner 會忽略這份交接，不把原因交給 Draft agent。

若要自己決定何時合併，先在 GitHub 儲存庫建立 `ready-to-merge` 標籤，再執行：

```bash
tmux-ai pr-loop 333 334 --repo owner/repo \
  --draft claude --ready codex --ready-to-merge-label ready-to-merge
```

`--ready-to-merge-label` 會啟用內建提示詞。Ready agent 照常審查並確認必要的 CI；
通過後 runner 核對 GitHub 上的 head 和 base，貼上指定標籤，讓 PR 保持開啟供手動合併，
再處理下一支。標籤不存在、貼標失敗或審查的版本已變更時，批次會停下並顯示原因。
GitHub 標籤會留在 PR 上，後續若有新 commit，手動合併前請重新確認審查和 CI。

Draft 和 Ready 的通用提示詞也提供「建議關閉」選項，適用於已被其他 PR 取代、重複
或已無需求的 PR。Agent 會回報原因、審查時的 head 與 live base SHA，以及選填的替代
PR URL。Runner 核對 GitHub 上的版本和階段後，會輸出建議並繼續處理下一支 PR。
此結果保留 PR 的原有狀態。若指定 `--recommend-close-label recommended-close`，
runner 也會嘗試加上儲存庫中已有的標籤。加標籤失敗時會顯示原因，批次仍可繼續。

使用 `--draft` / `--ready` 時，runner 預設沿用目前工作目錄，只會
fast-forward 與 PR head 相容的分支。有未提交變更、目標分支無法快轉，或
目標分支已在另一個 worktree 使用時，runner 會停止並回報原因。

**PR 改寫歷史後如何接續**　例如 `pr-loop` 或 `issue-loop` 交接 PR #333 時，
本機 `topic` 的五筆提交已在新 base 上重放。看到 `histories diverged` 和
`5 equivalent, 0 unmatched`，表示五筆本機修補都在這次核對的 PR HEAD 找到對應。
兩棵樹仍可能不同，不能據此覆寫分支。runner 會停在送出新指令之前。

1. 確認舊 agent 已停止寫入。在錯誤訊息指定的 checkout 確認分支和 SHA，
   用新名稱備份本機分支。分支備份只涵蓋已提交的內容，請另外保存暫存區、
   未暫存和未追蹤的變更。

   ```bash
   git status
   git branch backup/pr-333 topic
   local_tip=$(git rev-parse refs/heads/backup/pr-333)
   pr_head=$(gh pr view 333 --repo owner/repo --json headRefOid --jq .headRefOid)
   git cherry -v "$pr_head" "$local_tip"
   git diff --stat "$local_tip" "$pr_head"
   git diff "$local_tip" "$pr_head"
   ```

2. 核對兩端 SHA 是否仍與提示相符。`git cherry` 的 `-` 表示找到等效修補，
   `+` 表示尚未找到對應，請保留這些提交並逐筆確認。若比較範圍含 merge、
   歷史不完整、比較失敗或版本又變動，計數會顯示 `unknown`。先取得完整歷史、
   重新核對最新版本，並人工檢查合併結果。確認要保留的工作後，自行決定如何對齊。
3. 對齊後用 `gh pr view 333 --repo owner/repo --json state,isDraft,headRefOid,baseRefName`
   核對最新 HEAD 和階段。若目標分支是 `main`，用
   `gh api repos/owner/repo/commits/main --jq .sha` 核對 live base。
   再依 `Rerun:` 從目前的 PR 或原 issue 接續，重新驗收這一版。舊 HEAD 的審查不沿用。

在同一個 tmux server 上，`pr-loop` 和 `issue-loop` 對同一 repository 的同一支 PR
共用 session。名稱優先使用啟動 loop 時的目錄名稱，例如在 `tmux-ai-1` 目錄啟動時，
PR #163 的 session 為 `ai-pr-163-tmux-ai-1`。沒有可用的目錄名稱時才使用 repo 名稱。
名稱保留字母、數字、連字號和底線，其他字元換成底線。
Runner 透過 tmux session 環境變數 `TMUX_AI_REPO_HASH` 辨識 repository。若名稱已被占用，
會在目錄名稱前加上序號，例如 `ai-pr-163-2-tmux-ai-1`。
從其他目錄啟動同一支 PR 時，仍會沿用原有的 session。升級時也會以原名稱沿用舊版尚未關閉的共用 PR session。
建立 PR 前，Issue agent 也使用目錄名稱，例如 `ai-issue-12-tmux-ai-1`。若重跑時原 session 還在，
會另外建立 `ai-issue-12-2-tmux-ai-1`，保留原本的 pane。

Draft、Ready 和補充 reviewer 各有自己的 window，PR 一開始就是 Ready 時也適用。
重新派工時，若目前選中的 window 只有一個受管 pane，舊 runner 已退出，且 pane 已結束或非互動式
agent 已閒置，tmux-ai 會選中新 window，並保留舊 window 的輸出。使用者在 copy mode
翻閱紀錄、agent 仍在工作或無法確認狀態時，會保留目前的選擇。
使用既有 pane 時，獨立審查與範圍審查預設使用 Ready pane。明確指定 `--reviewer`、
`--scope` 或 `--extra-review` 時，該角色會在 Ready pane 所在的 session 另開 window。

Pi 可透過 `--draft 'pi --provider openai --model gpt-6.2-sol'` 啟動。Runner 會在
Pi 的預設輸入框可接收指令時送出通用提示詞。

加上 `--isolated` 可在使用者的 cache 目錄建立專用 clone。此模式每次
派工前會抓取 PR head，核對 GitHub SHA，並從該 SHA 建立新的本機分支。
分支已設定直接用 `git push` 推送到 PR 的來源分支，包含 fork PR。遠端 rebase 或
force-push 後，下一次派工可以使用新版 head，先前的本機分支仍保留在 clone。
Runner 會在送指令前再核對版本，避免派工到 agent 啟動期間已被取代的版本。

Runner 會印出 session 名稱和工作目錄。若 agent 顯示登入或信任目錄提示，可進入該
session 處理。若啟動畫面停在 agent 的更新選單（例如 Codex 的 `Update available`，選項含
`Update now`、`Skip`、`Skip until next version`），runner 一偵測到就立即中斷整批，不等滿
`--agent-start-timeout`。錯誤訊息會附畫面第一行與 pane ID，並說明任務沒有送出、pane 已保留；
這個錯誤和一般啟動逾時不同。Runner 不會替你選任何選項（「Update now」會執行遠端下載的安裝腳本），
處理完選單後照原指令重跑同一批，`issue-loop` 會接回已建立的 PR。信任目錄提示的處理不變。
`--agent-start-timeout` 預設為一分鐘，可延長啟動等待時間。發生錯誤或
中斷時會保留 pane 和 clone。成功後只有在確認沒有未提交變更、未發佈的 commit 或
stash 時才會移除 clone。

#### 任務完成後封存 agent 對話

PR 或 Issue 實作任務成功完成後，runner 會在關閉 pane 前封存由它啟動的 Draft、Ready
與 Issue 實作 agent 的原生對話。流程如下：

1. 互動式 agent 的輸入提示和畫面須穩定一秒。Codex 還須收到這次派工後主對話最新一輪的完成通知，
   並核對本次啟動的工作目錄與第一輪通知。內部或子 agent 的通知不算。畫面重繪或通知延遲時，
   在封存時限內重試。確認後才送一次 `/exit` 結束 agent，確保對話不再寫入。只有 tmux 顯示 pane 已結束
   （pane 標為 dead、前景回到 shell），或該 tmux server 的 pane 清單已沒有這個 pane 時才繼續；
   tmux 查詢失敗時繼續等待，逾時則視為封存失敗。
2. 由轉接器確認哪些對話是這次啟動建立的，再逐一封存，並核對封存內容對應同一份對話。
3. 封存與查閱、恢復資訊都寫入啟動紀錄後才關閉 pane，並印出封存位置與
   `tmux-ai agent-sessions show/resume LAUNCH` 入口。

Agent 沒有轉接器時（例如 AGY、oh-my-pi 或自訂指令），runner 印出一行說明後照舊關閉
pane，不封存；這類啟動紀錄也不會擋住專用 clone 的清理。
封存失敗、逾時（兩分鐘）、agent 仍在工作，或找不到可驗證的 session ID 時，runner 會印出
原因與 `tmux-ai agent-sessions archive LAUNCH` 重試指令，保留該 pane 和專用 clone。pane 沒有啟動紀錄（例如並非由本次 runner 啟動）時無法重試封存，
runner 同樣保留 pane 與專用 clone。
Runner 只在確定沒有任何東西使用專用 clone 時才自動移除它；狀態有任何不確定時一律保留 clone，
並印出原因與 `tmux-ai agent-sessions checkouts` 列表指令（列出保留的 clone 見 [`agent-sessions`](#agent-sessions--查閱與恢復受管理-agent-的原生對話)）。保留的情況包括：這個 runner 封存失敗過的啟動（之後即使重試已完成封存也一樣，因為重試先標記封存、才關閉 pane）、有沒有啟動紀錄的 pane、
同一 clone 內有尚未封存的已保存啟動紀錄或任何啟動紀錄無法讀取、仍有 pane 的目前目錄在 clone 內、
tmux 無法列出 pane（沒有 tmux server 除外），以及以 `--observe` 接手前一個 runner 的 clone
（前一個 runner 保留的 pane 無法得知）。跨 runner 重啟的自動判斷與自動刪除不在範圍內，保留的 clone 由使用者查看後手動清理。
啟動 agent 時若無法取得 pane 所屬的 tmux server，啟動會失敗，以免日後無法判斷 pane 是否已關閉。封存結果與 PR 任務結果分開回報：PR 已合併時不會因封存失敗
而停止或重新派工，runner 會繼續下一支 PR。目前支援 Claude Code、Codex、OpenCode 與 Pi，轉接器說明見
[`agent-sessions`](#agent-sessions--查閱與恢復受管理-agent-的原生對話)。
獨立審查與 `--extra-review` 啟動的 reviewer 不封存，審查結束後照常關閉。
加上 `--archive-sessions=false` 可停用封存，恢復任務完成後直接關閉 pane 的行為。

加上 `--wait-ci` 可讓 runner 接手等待 Draft PR 的 CI。派送 draft 指令時，runner
會附上交接檔路徑和格式。draft agent 完成送審前的修正、push、審查和本機驗證後，
內建提示詞只要求寫入 `{"request":"本輪隨機的 32 位小寫十六進位 ID","checks":["CI / build"]}`，
然後在同一任務等待結果。runner 從這個任務的 `draft-candidate begin` 紀錄取得 HEAD 和 live base。
不要附上 SHA。自訂指令和舊版回執仍使用含 `head_sha`、`base_sha` 的原格式。check 名稱使用 GitHub 顯示的 `workflow / check`、
單獨的 check 名稱或 status context。runner 會把同一 head 上重複出現的 check 名稱
視為尚未完成。交接時只列預期在該 head 上回報一次的 checks。會因編輯 PR 說明或
轉 Ready 而重跑的 checks，依 repo 規則由 agent 在適用的階段確認最新一輪。
若沒有可交接的 checks，agent 自行等待並核對必要的 CI，跳過交接檔。
已完成的 `SUCCESS`、`SKIPPED` 與 `NEUTRAL` check 都視為通過。

CI 通過後，draft agent 讀取結果檔並重核專案的送審條件。CI 失敗或 head/base 變動時，
agent 可讀取原因並決定後續處理。agent 修好失敗並 push 新 HEAD 後，runner 在下一次輪詢
發現版本已變，會在原 pane 以新任務重新確認版本和受影響的 checks，再接回獨立審查，
不需要重啟 runner。缺少或尚未完成的 checks 會繼續等待，受
`--phase-timeout` 限制。等待已交接的 CI 時，若 `gh pr view` 執行失敗，runner 會
保留交接並在階段時限內重試。GitHub 再次確認 PR 仍為 Draft 後，才會繼續查 CI。
需要轉 Ready 才會開始的 checks 須依專案規則處理。`--wait-ci` 適用於
`--draft` / `--ready` 啟動模式。若 `--observe` 遇到舊版 CI 交接檔，
請重新派送 Draft 任務以使用結果檔。
`--wait-ci` 會用 `/proc` 記錄並比對 agent 的程序映像，以免結果送進被 exec 取代的程序，
因此需要可讀的 Linux procfs；沒有 `/proc` 的平台請不要使用此旗標，未啟用時 Draft 任務不受影響。

若要沿用已啟動的 agent，改用 `--draft-pane` 和 `--ready-pane`：

```bash
tmux-ai pr-loop 333 334 335 \
  --draft-pane 1 \
  --ready-pane 2 \
  --draft-command '/pr-ready {pr}' \
  --ready-command '$pr-review-merge {pr}'
```

PR 編號依輸入順序處理。使用已啟動的 pane 時，runner 等 GitHub 確認上一支已合併，
或接受已核實的關閉建議，再等兩個 agent 回到輸入提示。通用提示詞模式沿用現有對話，原生指令模式會分別送出
`/new`。若 Codex 顯示選單且選中
`Use current Git worktree`，runner 會按 Enter 確認。兩個 pane 都恢復輸入提示後，
runner 才開始下一支。已合併的 PR 會跳過；PR 關閉未合併、查詢或執行失敗會停下
整批。單支 PR、第一支開始前與最後一支完成後都無須由 runner 送出 `/new`。

在 repo 目錄或其子目錄執行時，可省略 `--repo`，讓 GitHub CLI `gh` 從目前
工作目錄判斷 repository；也沿用 `gh` 的 `GH_REPO` 環境變數設定。需要指定其他
repository 時，使用 `--repo owner/repo` 覆寫。這裡的工作目錄是 runner 的目錄。

在同一個 tmux session 內執行時，`--draft-pane 1 --ready-pane 2` 表示該 session
的 window 1、2（使用 window 的 active pane，數字不是 pane index）。Runner 透過
`TMUX_PANE` 確定所屬 session，不受其他 client 切換 session 影響；在 tmux 外執行
時請使用 `my-project:1`、`my-project:2` 等完整 target。Alias 仍優先解析。

`pr-loop` 使用 `gh` 查詢 PR，依三種狀態循環執行：

| PR 狀態 | 動作 |
|---------|------|
| `draft`（OPEN 且 isDraft=true） | 先切到 PR 分支，再派送 Draft 提示詞或自訂指令 |
| `ready`（OPEN 且 isDraft=false） | 先切到 PR 分支，再派送 Ready 提示詞或自訂指令 |
| `waiting for merge train`（Ready 且有 `merge-queue` 標籤） | 顯示已入列，等 GitHub 確認合併或轉回 Draft |
| `merged`（MERGED） | 完成該 PR，批次可繼續處理下一支 |

PR 一開始已 ready 時會直接執行審查 skill；審查轉回 draft 後會再次執行修正
skill，再等 ready，如此循環到 merged。關閉但未合併的 PR 屬於異常，會以錯誤
結束，不會當成 merged。啟用 auto-merge 或等待 CI 都仍是 ready。

每次進入 draft 修正或 ready 審查階段時，runner 會先從 GitHub 查詢 PR 的 branch 與 URL，
再在該階段目標 pane 的 `pane_current_path` 執行 `gh pr checkout <PR-URL>`；確認 branch
正確後才送出原生 skill。該目錄必須是 runner 可存取的本機 Git 工作目錄，包含
獨立 worktree；SSH／container 內無法從 runner 存取的目錄不適用此切換機制。
若已在 PR branch，則直接保留現有修改繼續，不會重新 checkout 或更新 branch。
若 PR branch 已在同一 repository 的另一個 worktree 使用，runner 會自動找到
該目錄並保留兩邊的修改，略過 checkout，在該回合的 skill 指令後附加該 worktree
的明確路徑，要求 agent 在那裡執行編輯、測試、commit 與 push。這是交給 agent
執行的工作目錄指示，不會直接變更執行中 agent process 的 cwd，也不會重啟 agent。
該 worktree 必須可從 runner 存取，且仍在 PR branch；否則停止且不送出指令。
若需要切換 branch 但有 staged、unstaged 或 untracked 變更，流程會停止，
不會自動 stash、reset 或強制 checkout。查詢、checkout 或切換後驗證失敗時，
該回合的 skill 不會送出。

一般情況下指令會原文貼入 agent，再送一次 Enter；改用既有 worktree 時，會保留
原生 skill 開頭並附加上述目錄指示。**不加入角色、prompt wrapper、
`/goal`、receipt 或完成標記**，因此可由 agent 原生辨識 `/command` 或 `$skill`。
Skill 名稱與完整指令都可透過上述兩個 command flags 修改；`{pr}` 會代入 PR 編號。
在 shell 中使用單引號包住 `$skill`，避免被 shell 當成變數展開。

前置條件：`gh` 已登入且可讀取指定 repository；兩個 pane 已啟動對應 agent，
並位於正確 repository，輸入區為空。目標支援 `%ID`、alias、`session:window`
與 `session:window.pane`，啟動後固定到解析出的 pane ID；更換 pane 後需重新啟動。
請在第三個 window 或其他 terminal 執行 runner，每組 pane 同時只交給一個 runner。
此指令不需要 Ollama。

同一支 PR 的階段交接依 GitHub PR 狀態判定。Skill 應在完成該階段工作後才改變
PR 狀態；狀態連續確認後，runner 即可啟動下一階段，即使前一個 agent 還在收尾。
同一階段的後續派工需要明確的交接事件，例如內建 Draft 候選收到獨立 reviewer 的退回結論。
看到 `merge-queue` 標籤後，runner 會開始計算該次排隊的逾時，
並持續查詢 GitHub。若排隊期間退回 Draft，runner 會交給 fixer。若標籤移除後仍是 Ready，
runner 會停止並請你確認 GitHub 上的原因；已確認入列的 Draft 驗收 PR 則依前述規則繼續等待合併，直到佇列逾時。

Ready PR 也可能被 bot 轉回 Draft，例如 CI 失敗後由 GitHub Actions 自動轉換。這時
審查 agent 可能還在工作，不像 skill 自己轉 Draft 時已完成該階段。runner 在交還給
draft agent 前，會查 PR timeline 最近一次轉 Draft 的 actor。actor 是 Bot 時，runner
會印出轉換時間和目前 HEAD 的失敗 checks，等 ready agent 回到輸入提示，再重新確認
PR 仍是 Draft 才送出 draft 指令。由人或 agent 使用的帳號轉回 Draft 時，維持原本的
立即交接。同一支 PR 被 bot 轉回 Draft 超過 `--max-auto-drafts` 次時，runner 會停止，
因為反覆的 CI 失敗通常是 flaky 測試或環境問題，需要人確認。查詢失敗時只顯示警告，
並照原本方式交接。

| Flag | 預設 | 說明 |
|------|------|------|
| `-R`, `--repo` | 目前 repo | 選填；`[HOST/]OWNER/REPO`，省略時由 `gh` 判斷 |
| `-a`, `--select-agents` | 關閉 | 啟動前用內建 fzf 為各角色選擇設定檔中的 preset |
| `-A`, `--agent` | 設定檔 | 共用的 agent 指令或 preset，可由個別角色旗標覆寫 |
| `-d`, `--draft` / `-r`, `--ready` | 設定檔 | 草稿修正／Ready 審查的啟動指令或 preset，與 pane 參數擇一組 |
| `--reviewer` | Ready | 內建 Draft 候選版本的獨立審查指令或 preset |
| `--scope` | Ready | 連續阻擋時負責根因與範圍審查的 SA 指令或 preset |
| `--acceptance-command` | 關閉 | [外部驗收候選版本](#外部驗收候選版本)，可用 `loop.acceptance_commands` 依 repo 設定 |
| `--review-command` | 空 | 在 runner 的目錄執行並將審查結果發佈到 PR 的 shell 命令，可重複指定 |
| `--extra-review` | 空 | 將審查結果發佈到 PR 的 coding agent 啟動指令，可重複指定 |
| `--runner-push` | `false` | 授權 runner 推送本次交接的提交，必要時以 agent 原稿建立 Draft PR |
| `-c`, `--wait-ci` | `false` | draft agent 交接已驗證的候選版本後，由 runner 等待 CI |
| `-I`, `--isolated` | `false` | 為 PR agent 建立專用 clone |
| `--archive-sessions` | `true` | 任務完成後先封存啟動的 agent 原生對話再關閉 pane；封存失敗時保留 pane，沒有轉接器的 agent 不封存、照舊關閉 |
| `--generic-prompts` | 未指定自訂指令時啟用 | 明確選擇內建 Draft／Ready 提示詞 |
| `--ready-to-merge-label` | 空 | 審查通過後貼上既有的 GitHub 標籤，供手動合併。啟用內建提示詞，與自訂階段指令擇一 |
| `--recommend-close-label` | 空 | 對已核實的關閉建議加上既有的 GitHub 標籤，適用於內建提示詞 |
| `--agent-start-timeout` | `1m` | 等待新啟動的 agent 出現輸入提示的上限（另加 2 秒穩定視窗） |
| `--task-receipt-timeout` | `5m` | 送出通用任務後的收件期限。原 agent 仍在工作時，Draft 任務最多等到 12 倍時間。啟用 System One 時，仍在工作的 AGY 最多延長一次 |
| `--draft-pane` / `--ready-pane` | 空 | 已啟動 agent 的 window 編號或完整 pane target，與 agent 參數擇一組 |
| `--draft-command` | 內建提示詞 | 自訂 Draft 階段指令，需同時指定 `--ready-command` |
| `--ready-command` | 內建提示詞 | 自訂 Ready 階段指令，需同時指定 `--draft-command` |
| `-p`, `--poll` | `10s` | GitHub 查詢間隔 |
| `--stable-polls` | `2` | 送出指令前，連續觀察到相同狀態的次數；merged 立即完成該 PR |
| `-t`, `--phase-timeout` | `24h` | 補充審查、等待狀態變更、merge train 或 pane 輸入提示的各階段上限；`0` 不限制 |
| `--submit-delay` | `1s` | 貼上後等待多久再送 Enter |
| `--max-actions` | `20` | 每支 PR 派送提示詞的次數上限，超過時以錯誤結束 |
| `--max-auto-drafts` | `3` | 每支 PR 交還給 draft agent 的 bot 轉 Draft 次數上限（例如 CI 失敗後），超過時以錯誤結束；`0` 表示第一次就停止 |
| `-m`, `--max-review-rounds` | `6` | 連續阻擋 Draft 的獨立審查輪數上限，達到時停止並交給人；`0` 不限制 |
| `--needs-human-label` | `needs-human` | runner 因審查不收斂或 agent 回報 blocker 而停下交給人時，在 PR 留言並加上的 label；帶有它的 PR 會被跳過，移除後繼續；空字串停用 |
| `-o`, `--observe` | `false` | 跳過清單中第一支 PR 起始階段的指令，等待下一次狀態變更；接回已儲存的內建 Draft 任務 |
| `-w`, `--watch` | `false` | 監看目前階段的 agent 畫面並提醒 |
| `--diagnose-idle-after` | `0`（System One 為 `1m`） | 畫面持續多久未有可辨識進展後，請 Ollama 診斷；明確指定 `0` 時停用 |
| `--system-one-model` | 空 | 使用指定的 Ollama decision 模型提供流程建議及 pane 狀態分類，例如 `tev1:4b` |
| `-n`, `--dry-run` | `false` | 依序查詢並印出每支 PR 的初始動作，不連線 tmux、不切 branch、不送指令 |

若要透過畫面追蹤 agent 的工作，可以開啟 pane 監看：

```bash
tmux-ai pr-loop 333 --draft-pane 1 --ready-pane 2 --watch
```

每次確認 PR 仍在目前階段時，runner 會讀取對應 pane 的可見畫面，回報可辨識的執行指示
（如 `esc to interrupt`）與可見輸出變化，略過可辨識的忙碌計時列與輸入列。若畫面出現
等待核准或輸入的提示，或已觀察到活動後回到輸入提示，就會在 runner 終端印出提醒並送出
終端鈴聲。鈴聲的呈現取決於終端與 tmux 設定。同一提示持續顯示時只提醒一次，流程會繼續
監看 PR。可搭配 `--observe` 監看已在進行的工作。

runner 在每次取得本階段相同的 GitHub 狀態後，也會檢查 pane 的程序。連續兩次發現 agent
已退出、回到 shell，或 pane 無法讀取時，runner 會指出 PR 和階段並結束。GitHub 已顯示
入列或合併時，可以繼續等待 merge train 或完成該 PR。

`--diagnose-idle-after` 可搭配 `--watch`。它只把有限長度的最近可見畫面送到
設定的 Ollama `--host` 和 `--model`，用來提示是否在等輸入、遇到工具錯誤或仍在工作。
每次持續停滯只會查一次；模型結果和錯誤只會顯示在 runner，GitHub 狀態仍決定交接。

```bash
tmux-ai pr-loop 333 --draft claude --ready codex \
  --watch --diagnose-idle-after 5m --phase-timeout 2h
```

若設定 `--system-one-model` 或 `loop.system_one_model`，`pr-loop` 和 `issue-loop` 會用設定的 Ollama `--host`
呼叫 `/v1/systemone`。從監看 pane 的第一個有效畫面或最後一次可辨識的輸出／狀態變化
開始計時，預設滿一分鐘後在下一次輪詢觸發。會送出兩張有長度限制的近期可見畫面：
開始停滯時的畫面和現在的畫面。每一段持續停滯只查一次，已辨識出人工核准提示、
pane 在 copy mode、或 runner 已接手等待 CI 時會跳過。這個功能可獨立於 `--watch` 使用。

```bash
tmux-ai pr-loop 333 --draft claude --ready codex \
  --host http://rog:11434 --system-one-model tev1:4b --diagnose-idle-after 45s
```

結果會在後續輪詢顯示為 `working`、`waiting`、`needs_input`、`idle`、`error` 或 `unknown`，
並附上模型信心值。查詢在背景執行，最多等 30 秒。畫面有新進展、切換 pane 或階段後，
舊查詢會捨棄。查詢期間畫面若只有輸入框文字、計時器或側欄這類不算進展的內容改變，結果仍會印出，
但會標註「the screen changed during the diagnosis; it describes the screen from Ns ago」，表示它描述的是 N 秒前的畫面。
連續的 `waiting` 只提示一次，信心值或計時器改變不會重印。等待原因是模型推測，runner 另外列出可核對的訊號。

在 Linux 上，兩個 loop 的閒置時間設為正值（例如 `--diagnose-idle-after 45s`）就會啟用下列本機觀測，不需要 Ollama 回應。設為 `0` 會停用閒置診斷，人工輸入提醒仍照常運作。原有的模型查詢只使用畫面資料，不會附上程序或鎖表資料。

- runner 每次讀取最多 256 KiB 的 `/proc/locks`。連續兩次核對到前景 agent 的同一子程序等待同一個 FLOCK 和持有者，且畫面已達閒置門檻時，會顯示等待模式、等待者與持有者 PID、首次觀測時間和經過時間。持有者變更後重新確認，持續等待不重複提示。鎖表中看不到等待時會立即重讀，兩次都確認消失才提示一次結束。表格截斷或身分無法核對時，無法判定是否解除。
- 單一子程序等待時，其他測試仍可能執行。等待結束也無法判定驗證結果。對已確認的持有者，runner 會在本機核對開啟的鎖、程序啟動時間、前景 agent 的程序樹、tmux server 與 pane，以及仍持有名額的 runner 和目前任務。只有 Issue 時只列 Issue。外部持有者、繼承後無法核對的檔案描述符、任務身分不唯一或查詢超出預算時，保留 PID 並顯示 `Related task: unknown.`。
- 例如 PR #430 等待另一個 checkout 的 PR #429 時，可能看到以下訊息。最後一行只在對方 agent 的測試程序有近期 CPU 活動時顯示。沒有這一行也不能判定死鎖。

  ```text
  PR #430 draft pane %614: FLOCK WRITE waiter PID 2907016, holder PID 2849894, first observed 2026-12-29T11:42:39Z (45s ago).
  Related task: kjelly/hufu PR #429 (Issue #319), hufu2, pane %613.
  Background test CPU activity observed at 11:43:24 UTC.
  ```

- 兩個 loop 在 Linux 上從 pane 前景 agent 的程序樹比對 `/proc` 中的 `*.test` 或 `pytest`。同一程序在一分鐘內兩次取樣間的 CPU 用量增加時，顯示觀測時間。這只能確認有活動，不能判定測試進度或結果。訊號過期、程序退出或無法讀取時不沿用舊活動。這些資料只在本機使用。
- 只有 Claude 畫面底部顯示背景 shell 或 monitor 時，標示為未核實。程序名稱截短、脫離程序樹或兩次輪詢之間已結束的工作可能無法辨識。
- runner 接手 Draft CI 時，直接顯示 `waiting for CI` 和交接的 HEAD。

`issue-loop` 等待 Draft PR 時，若 agent pane 停在需要人工回應的提示（權限確認、選單、登入），
runner 會輸出一次 `Issue #N pane %P needs human input ("提示文字"); respond in the pane…` 並響鈴，
即使沒有加 `--watch`。runner 先沿用上述的明確提示辨識；辨識不到時，若 System One 對同一張
畫面回報 `needs_input`，且該畫面在查詢期間沒有改變、沒有執行中的指示，並且最後幾行確實有要求回應的提示
（例如 `(y/n)`、`Press enter`、`Select …` 或兩個以上的編號選項），才採用；一般輸入框畫面不會因此提醒。
畫面上的登入指示或「Enter 1 for … or 2 for …」這類選擇題可以和輸入框同時存在。單有輸入框不代表已回答，
看到答覆或完成訊息與閒置輸入框才解除提醒。runner 用問題和要求執行的動作區分提示，略過計時器與選取游標。
例如連續核准兩個不同指令時各提醒一次，移動選單游標不會重複提醒。只看得到編號選單時，則用選項文字區分。
信心值只是診斷資訊。
`waiting`、`unknown`、一般輸入框和已過期的結果都照常等待。同一個提示持續顯示只提醒一次，提示消失後
印出 `the prompt is gone; waiting for the Draft PR`，出現另一個提示時再次提醒。等待期間仍照常輪詢 GitHub，
Draft PR 出現就完成交接；階段逾時、取消和模型不可用的行為不變。`pr-loop` 不受影響。
只憑畫面文字無法分辨輸入與計時器重繪，所以不丟棄結果，避免 spinner 持續跳動的 pane 永遠拿不到診斷。
分類只用於提示，runner 仍依程序、交接檔與 GitHub 來決定流程。
可以用 [合成測試資料](examples/systemone-pane-status-cases.json) 評估其他 decision 模型。

`--system-one-model` 也會在以下接點提供建議。

| 接點 | 依據與建議 |
|-------|------------|
| Bot 將 PR 轉回 Draft | 背景分析該 HEAD 的失敗 checks、可取得的 GitHub check output 摘要和近期失敗紀錄，提示先查程式、暫時性故障或 CI 環境。 |
| 派送 Ready 審查 | 根據最近的 review、runner 保存的 findings、目前的 diff 節錄和 checks，標出值得優先複查的項目。派送前重新比對 GitHub head 與 base 分支的 live tip。內建提示詞會附上建議，自訂指令模式在 runner 顯示。 |
| 派送 Issue 實作 | 根據 Issue 說明與近期留言，提示先核對驗收條件、可能重複的工作或前置依賴，接著重新驗證 Issue 和 PR 的關聯。 |
| PR 或 Issue 實作失敗 | 根據可取得的最後派工階段、checkout、CI 交接和 GitHub 狀態，提示先檢查哪一處。取消執行時直接使用本地提示。 |
| 獨立審查連續阻擋 Draft | 連續阻擋達 3 輪起，每次退回後送出最近 6 輪的發現、分類及提到的檔案，判斷為 `converging`、`edge_case_drift`、`repeating` 或 `unknown`。判斷為 `edge_case_drift` 或 `repeating` 且信心值至少 0.7 時，runner 停止修正迴圈並交給人。模型只能讓迴圈停下，不能讓 PR 通過。 |

這五個接點也有 [合成測試資料](examples/systemone-loop-advice-cases.json)，每個 suite 對應一種 runner 送出的 `state` 和 `questions`。

兩份資料都可以用 [評估程式](examples/systemone-eval/main.go) 送到指定的模型，列出各接點的正確率、延遲和答錯的案例。
評估程式使用 runner 的 System One client，被 client 拒絕或超過等待上限的回覆一律算錯。
runner 的 10 秒流程建議上限還包含向 GitHub 和 git 蒐集依據的時間，資料檔取代了這一步，
所以評估程式從 10 秒扣掉 `--lookup`，預設 3 秒，模型有 7 秒可以回覆。
3 秒是這個評估的假設值，不是 runner 的上限：runner 有些查詢限 2 或 3 秒，審查分流的 PR view 與 diff 則可以用掉剩下的全部時間。
runner 中，回覆時間超過 10 秒減去實際查詢時間才會逾時。實際查詢比 `--lookup` 久時，這裡得分的回覆在 runner 中可能逾時；
實際查詢較快時，這裡逾時的回覆在 runner 中可能來得及。所以預設分數取決於實際查詢時間；請把 `--lookup` 設成你環境中的查詢時間。

```bash
go run ./examples/systemone-eval --host http://rog:11434 --model tev1:4b
```

這些建議會將上述摘錄送到 `--host` 設定的 Ollama 服務。模型錯誤或逾時會略過建議，
原有驗證和派工規則繼續生效。個別流程分析最多等 10 秒。使用 `--diagnose-idle-after 0`
可啟用流程建議和收件逾時判斷，並停用閒置畫面診斷。`--dry-run` 不呼叫模型。舊的 `--diagnose-systemone-model` 保留原本的
pane 診斷行為。模型優先順序為 `--system-one-model`、`--diagnose-systemone-model`、`loop.system_one_model`。

runner 預設每階段最多等待 24 小時。手動關閉等待上限的用法如下。

```bash
tmux-ai pr-loop 333 --draft-pane 1 --ready-pane 2 --phase-timeout 0
```

#### GitHub 查詢失敗時的重試

`pr-loop` 輪詢 PR 狀態、等待 Draft CI，以及 `issue-loop` 等待實作 agent 建立 Draft PR 時，共用以下規則。

- 查詢逾時或遇到可辨識的暫時性網路錯誤時，runner 保留原有 agent 和名額，只重試唯讀查詢。恢復後先核對最新狀態，不會用舊資料派工。
- 等待時間從 `--poll`（預設 10 秒）開始，每次加倍到 1 分鐘。若設定的間隔已超過 1 分鐘，就沿用該間隔。輪詢成功後恢復原間隔。重試不限次數，仍受取消與已開始的階段期限限制。
- 認證失敗、權限不足或找不到資源（HTTP 401、403、404）立即回報。其他錯誤沿用各階段原有處理，例如一般 PR 狀態查詢連續三次取不到可用的版本資料就停止。

傳送失敗可能已部分貼上，runner 會停止，不會自動重送 Enter。前景按一次 Ctrl+C 可要求在安全交接點停止。
再按一次或送出 SIGTERM 會取消 runner，可能中斷非互動 agent。

批次中斷後可從當前 PR 和後續編號重新執行。
依 `Rerun` 提示接管時，將可觀察的 PR 放在第一個並加上 `--observe`。
使用內建 Draft 提示詞時，按下 Enter 前會保存 pane 和交接目錄，`--observe` 會接續處理該任務的交接檔。
若 runner 在收到回執前停止（例如超過 `--task-receipt-timeout`），`--observe` 會先核對原 pane
與 Draft 指派，再於原 pane 繼續等待同一份回執，不會重送任務。原 pane 的 agent 在回執前退出時，
`--observe` 會移除這份未收到的任務及其 CI 交接，即使之後在同一個 shell 重新啟動 agent 也不會再等待它；
請檢查 pane 後省略 `--observe` 重新派工。
tmux 無法在送出 Enter 的同一步驟核對前景 process group，因此 runner 會在 Enter 後再取樣一次。
若前景已換成另一個 process group（例如同一個 shell 以同名指令取代了 agent），runner 會回報任務
可能送到替換的 process，並移除這份任務及其交接，不會再提供給 `--observe`；請檢查 pane 後重新派工。
若取樣時 agent 已結束（pane process 已退出或回到 shell），無法確認讀到 Enter 的是原 agent，
Draft 任務會以同樣方式回報並移除，即使已出現回執也不採用；Ready 任務只在已建立回執時視為送達。
終端機輸入一旦寫入 pane，就會由之後讀取它的 process 收到，因此替換的 process 仍可能讀到貼上的指示和 Enter。
為此，Draft 任務送出的只是指向任務檔的短指示：任務內容先寫在暫存檔，Enter 後的取樣仍是原 agent 時才發布到
指示中的路徑；取樣發現前景改變或 tmux 拒絕送出時，暫存檔會被刪除，替換的 process 只會讀到不存在的路徑。
若 runner 在 Enter 後、發布前停止，`--observe` 會回報任務從未發布並移除這份交接；請檢查 pane 後重新派工。
恢復時請使用同一個 tmux server 和暫存根目錄。
若需要重新執行該階段，則省略此旗標。重新啟動前先查看 pane，處理可能尚未送出的輸入。
若中斷發生在上一支合併後、`/new` 完成前，重啟前先在兩個 pane 完成 `/new`。

### `issue-loop` — 逐一實作 Issue 並處理 PR

可以[互動選取編號](#互動選取編號)，也可以[從檔案或 stdin 讀取編號](#從檔案或-stdin-讀取編號)。

```bash
tmux-ai issue-loop 12 15 19 -R owner/repo -i codex -d claude -r codex
```

第一輪依輸入順序處理 Issue。同批稍後解除的依賴會在下一輪重新檢查。若有唯一一支在同一 repository、且經 GitHub 確認有關聯的
開啟中 PR，就直接接續其目前階段。否則，runner 預設會在目前工作目錄切到
`tmux-ai/issue-<number>` 分支，再啟動實作 agent。實作階段要求工作樹乾淨，且
`origin` 的 fetch 和 push URL 都指向目標 repository。若已有 Issue 分支，會保留本地提交、
接續遠端分支，或在本地只落後時快轉。本機分支沒有自己的提交時，重新派工會快轉到最新的預設分支，
所以前置項目合併後會直接從合併後的程式碼開始；已有提交的工作不會被移動。若兩邊已分歧，runner 會停止並保留既有分支。
中斷後重跑時，runner 從 Git 與 GitHub 現況重新核對，不依賴上一個 agent 的回報：確認目前分支就是 `tmux-ai/issue-<number>`，並把 HEAD、預設分支 SHA、領先與尚未推送的提交數，以及下一步（推送、建立 Draft PR）顯示出來並附在實作提示詞。已有關聯 PR 時直接接續，不重複建立；重新派工的 agent 沒有先前 session 的記憶，只能依這份已核實的狀態接手。
工作樹有未提交的變更時，runner 在錯誤訊息列出變更的路徑並保持原樣，明確回報這些尚未存成提交的內容。
使用 `--isolated` 重跑時會建立新的 clone；若先前保留的 `issue-loop-*` clone 內有 origin 沒有的該 Issue 分支提交或未提交變更，runner 會停止並列出該 clone 的位置，不會當成全新工作派工。
預設由 agent 驗證變更、push 並建立以預設分支為目標的 Draft PR。PR 說明使用
`Closes #<number>` 建立關聯，並記錄原始失敗、預期結果、已執行的驗收案例，以及這支 PR 不做的事與已知限制。
實作提示詞也要求 agent 不為 Issue 沒要求的罕見輸入新增保存的狀態、旗標、選項或特例，改列為已知限制；獨立審查依 PR 說明寫明的限制，把範圍外的情況列為 follow-up 而不阻擋。省略 `--issue` 時使用 `--draft` 的啟動指令。
也可使用 [pr-loop](#pr-loop--依-pr-狀態派工) 的非互動派工方式，例如 `--issue 'pi -p'`。

等待實作 agent 建立 Draft PR 期間若斷線，runner 會保留原有 agent 並自動重試，詳見 [GitHub 查詢失敗時的重試](#github-查詢失敗時的重試)。

#### Agent 退出或 runner 中斷後怎麼接續

若 agent 明確回報暫存空間或記憶體不足，兩個 loop 的恢復提示會保留原文，另列 runner 的觀測時間、暫存根目錄（沿用 `TMPDIR`）、所在檔案系統容量、可用位元組及可用 RAM。讀數來自 GNU `stat` 和 `free`，查不到時顯示 `unknown`。請核對專案門檻，先確認檔案擁有者和使用中的程序，再依提示查占用。讀數回升不會自動重試，單獨的 `signal: killed` 也無法判定記憶體不足。

先用 `tmux-ai tasks` 找到原 pane 和背景工作 ID，檢查畫面、工作樹及 GitHub。若還有 runner 或 agent 在工作，或無法確認身分，先等候或排除查詢問題，避免重送 Enter 或另開 agent。保留原本的工作目錄、tmux server、`TMPDIR` 和 `XDG_STATE_HOME`。

- **Issue #12 已推送，還沒看到 Draft**　檢查 `git status`、`git log -1` 和 GitHub 上的 `tmux-ai/issue-12`。runner 在偵測到退出後會再查一次關聯，仍查不到就停止。GitHub 可能延遲顯示，先核對分支上的 PR 和 `Closes #12`。確認原工作已停止、未提交內容已處理後，重跑原命令，例如 `tmux-ai issue-loop 12 --repo owner/repo --agent codex`。已有關聯 PR 就接續該 PR，只有推送完成時則從建立 Draft 接續。
- **前景已保存 Draft 派工**　例如 Issue #12 已交給 PR #40 的 Draft agent。若仍是原 agent，在原命令加上 `--observe`，例如 `tmux-ai issue-loop 12 --repo owner/repo --agent codex --observe`。直接從 PR 開始的工作則用 `tmux-ai pr-loop 40 --repo owner/repo --agent codex --observe`。兩者都核對原任務、pane、Draft 交接與已固定的版本，尚未收件就繼續等原回執。只有啟用 CI 交接且已記錄 process 的任務能額外辨識同 PID 下替換的程式。
- **背景工作**　先用 `tmux-ai jobs logs ID` 查看紀錄。確認原 agent 已停止並檢查保留的工作後，再用 `tmux-ai jobs resume ID --confirmed --retry` 從現況重試。這會重新派工，請勿和前景接續同時執行。Ready 階段可直接接續的條件見上方 `jobs resume` 說明。

#### 授權 runner 推送提交

GitHub 的兩個 loop 使用內建提示詞、由 runner 啟動 agent 時，可加上 `--runner-push`。
授權只適用於本次指令指定的項目，包含 issue-loop 轉入的 PR 修正階段。runner 需要對來源分支的推送權限，新建 PR 時也需要 GitHub 寫入權限。

```bash
tmux-ai issue-loop 218 --repo owner/repo --agent codex --runner-push
tmux-ai pr-loop 40 --repo owner/repo --agent codex --runner-push
```

- agent 在本機驗證並 commit，直接在本輪任務目錄原子寫入 `publish.json`，不必先嘗試推送。只有本機提交、拒絕訊息或 blocker 都不會觸發推送。
- 新 Issue 的交接包含 `sha`（完整 HEAD）、`title`、`body`。agent 自行撰寫上述完整說明，缺標題、內文或關閉關鍵字時依 `publish-needed.txt` 補齊。runner 原樣使用標題與內文，向預設分支建立 Draft PR。
- 既有 Draft PR 只交接 `sha`。runner 核對實際 checkout、乾淨工作樹、分支、HEAD 和遠端網址，僅以一般 push 更新原來源分支，保留標題與說明。一般 checkout 的 origin 須對應來源儲存庫，跨 fork 可用 `--isolated`。runner 確認遠端 SHA 後移除請求，agent 再確認 GitHub HEAD 並按原流程處理 CI、送審與 Ready。
- 中斷後以相同參數重跑。若 runner 提示仍有進行中的 Draft 任務，加上 `--observe` 和原授權。尚無 PR 的 Issue 重新派工後須重新交接，已推送相同 SHA 時只補建缺少的 PR。建立結果不明時先重查 GitHub，已有 PR 就接續。目的地、HEAD 不符或分支分歧時保留工作，先檢查原 checkout 並處理差異，不會強制推送。

#### 實作前的 SA 規劃

`issue-loop` 在準備好 Issue 分支後，可先讓軟體架構師（SA）讀取需求和程式碼。已關聯 PR、已解決或延後的 Issue 都略過規劃。
使用 `--sa-plan` 或設定檔的 `loop.sa_plan` 選擇模式。

| 模式 | 何時規劃 |
|------|----------|
| `auto`（預設） | Issue 有 `sa-plan`、`high-risk`、`complex`、`architecture` 任一標籤，或標題符合風險關鍵字 |
| `always` | 每個需要啟動實作 agent 的 Issue |
| `off` | 略過規劃，保留 PR 階段原有的範圍審查 |

`auto` 使用中英文關鍵字，例如「狀態機」、「競態」、「跨模組」、`data loss` 和 `public API`。
這項判斷只看標題和標籤，可能漏掉只在內文提到的風險。用 `--dry-run` 可預覽觸發原因與指令。
指定 `--sa` 或 `loop.sa_agent` 可選擇規劃用的指令或 preset，省略時沿用範圍審查 agent。
`--sa-mode` 可覆寫執行模式。

```bash
tmux-ai issue-loop 12 15 --agent codex --dry-run
tmux-ai issue-loop 12 --agent pi --sa-plan always --sa codex
tmux-ai issue-loop 15 --agent codex --sa-plan off
```

runner 在獨立的 tmux session 要求 SA 只讀分析，將預期行為、責任歸屬、必須維持的契約、最小實作步驟、驗收案例及範圍限制交給實作 agent 核實。
規劃逾時（沿用 `--phase-timeout`）、失敗或報告無效時，runner 顯示警告並繼續。規劃結束後會再查一次 GitHub，若已有關聯 PR 就直接接續。
規劃建議只用於當次實作，不需要 SA 核准。

#### Issue 與 PR 的交接

實作 agent 先在 Issue 的 session 啟動。GitHub 確認新 Draft PR 與 Issue 的關聯後，
runner 將原本的 session 改為 PR 的共用名稱。若該 PR 已有 session，runner 會把實作 agent
的 window 移進去。實作 agent 收尾後，同一次執行接著跑
[`pr-loop`](#pr-loop--依-pr-狀態派工) 的流程，包含 Draft、Ready 與 merge train。
等待收尾時，runner 會列出 Issue、Draft PR、pane、等待原因及從確認 Draft 起的經過時間。
互動式 agent 若出現需要人工回應的提示，請到該 pane 處理。狀態不變時約每分鐘摘要一次。
最近輸出時間無法確認時顯示未知，畫面安靜不代表程序已結束。

派送各階段指令前會重新核對關聯。候選 PR 來自 Issue 的關閉連結，或同一 repository 中
`tmux-ai/issue-N` 分支的 PR；不要求 PR 寫 `Closes #N`，一支 PR 也可以同時關閉清單中的多個 Issue。
若 Issue 目前開啟，且最近一次關閉或重開事件是重開，runner 會排除在該次重開前已合併的 PR。
缺少時間、合併與重開時間相同或合併較晚時，該 PR 仍列入候選，runner 會停止派工。
排除舊 PR 後，沒有候選就依一般流程開始實作，只有一支開啟中的 PR 就接續它，多支候選則列出並停止。

PR 合併或收到已核實的關閉建議後，runner 會處理下一個 Issue。關閉建議保留 Issue
與 PR 的狀態。PR 合併後最多等 10 秒，讓 GitHub 更新 Issue 和關閉事件；Issue 仍未關閉、
由其他 PR 關閉或無法核實時，runner 只印出警告並繼續下一個 Issue，請事後手動確認。若關閉事件
記錄的是 commit，runner 會核對該 commit 是否關聯到同一 repository 中唯一一支已合併、
且具有該 Issue 關閉連結的 PR。已能核實合併關係的關閉 Issue 會跳過。

`tracking` 標籤表示該 Issue 用來追蹤工作與驗收。具有 GitHub 原生子 Issue、且沒有可接續 PR
的母 Issue 也會視為追蹤單。已關閉的追蹤單會跳過。

預設（`--tracking expand`）會遞迴展開同一 repository 中仍開啟的子 Issue，優先從最深層、
沒有未完成 `blocked by` 依賴的子項開始，依既有實作、PR 審查與直接合併流程處理。
輸出會標示父子階層與目前進度。預設只派工指定項目和同一 repository 的子 Issue。
若子項失敗、需要人工介入、或相依形成循環，會記錄原因並延後受影響的父項，繼續執行同批其他獨立項目。
等待同批其他子項完成而解除的相依，會在該子項完成後重新嘗試。
同批重進父項時不會重派已失敗的子項；新批次才會重新嘗試。
若子項同時列在原始批次內，或已有關聯 PR，會沿用現有進度而不重複派工，單一 write slot 也能完成父子交接。
批次中直接列出的 Issue 若仍有開啟的 `blocked by` 依賴，派工前會重新查詢並延後，不啟動實作。

沒有未完成子 Issue 與 `blocked by` 依賴時（或子項全部完成後），runner 會重新查詢 GitHub，
交由獨立審查 agent 逐項驗收父 Issue 的條件。全部符合且關閉前複查仍無新增子項或 blocker 才會關閉；
若驗收有缺口（`acceptance_gap`）、意圖不明（`uncertain`）或報告無效，會保留開啟並列出原因。期間新增子項時會回到子項處理。

有些母 Issue 會明訂「子項合併後，本單另開最後一支 PR」。同一次驗收中，審查 agent 可用
`implementation_required` 指出母單本身仍需實作的工作，並逐字引用母單內文與列出缺口。
runner 會核對引文、複查標題與內文、子項、阻擋關係及既有 PR。若有可接續的 PR 就沿用，
否則沿用一般 Issue 的實作、審查與合併流程，由 PR 關閉母單。明確貼有 `tracking` 標籤的母單
只做追蹤驗收。單純缺少測試或子項未完成，不能據此派工實作母單。

背景執行在子項處理期間中斷後，可用 `jobs resume` 接回目前父項、沿用子項已有的 PR 進度完成後續流程，
再返回父項驗收並繼續原批次。GitHub 唯讀查詢暫時失敗恢復後會先讀取最新狀態，不會重複派工或重放寫入。

加上 `--tracking defer` 可保留原本的延後行為：開啟中的追蹤單只列出仍開啟的子 Issue 與
`blocked by` 依賴（或提示檢查結案條件），延後處理並繼續同批後續項目，方便改為直接指定子 Issue 執行。

整批跑完仍有項目延後時，才以非零狀態結束並列出延後的編號，`--dry-run` 也會顯示對應預覽。
背景執行會保留延後的編號供摘要，結束後會放行下一個背景工作。要重新檢查先前延後的項目，
請以這些編號另跑一批。

#### Issue 前置依賴

假設 #207 的子項 #250 需要 #205。可以明列兩張母單，也可以讓 runner 自動加入同一 repository 的前置 Issue。

```bash
# 先看哪些前置項目尚未完成，不會派工
tmux-ai issue-loop 207 --dry-run

# 第一輪先延後 #207，處理完 #205 後再檢查 #207
tmux-ai issue-loop 207 205

# 預覽自動展開結果，確認範圍後執行
tmux-ai issue-loop 207 --include-dependencies --dry-run
tmux-ai issue-loop 207 --include-dependencies
```

GitHub 的 `issue-loop` 會合併原生 `blocked by` 關係與 Issue 內文的明確宣告。下列寫法各自成行即可。

```markdown
## Dependencies
- Blocked by #205
- Blocked by #245, #246

拆自 #207。前置 PR 須先合併（#248、#205）。

**直接相依**　#319（B2）、#320（B3）
```

`**直接相依**` 後可用全形或一般空格，編號之間用頓號分隔。括號內的 B2、B3 是代號。
若 #319 已關閉、#320 仍開啟，runner 只等待 #320。agent 回報時仍須照錄整行。

一般引用、引用區塊、程式碼範例及 `owner/repo#123` 不會當成本地依賴。只把仍開啟的 Issue 當作阻擋，
沿用 GitHub Issue 的開關狀態，沒有額外驗證每張前置單的結案 PR。父單的依賴會擋住整棵子樹，
只有子項需要等待時，請把依賴寫在該子項。宣告的編號若在 GitHub 上不是 Issue（例如誤填 PR 或
不存在的編號），只延後宣告它的項目並提示修正引用，同批其他獨立項目照常處理。

實作 agent 若發現其他明確的前置要求，可在原本的 `blocked.txt` 回報
`{"status":"blocked","reason":"dependency","blocked_by":[205],"evidence":"Requires #205."}`。
如果正文分行列出前置條件，請逐行照錄，包含清單符號，並在 JSON 的 `evidence` 中用 `\n` 分隔。例如正文為

```markdown
- Requires #11
- Requires #12
```

兩項都還開啟時，agent 可回報

```json
{"status":"blocked","reason":"dependency","blocked_by":[11,12],"evidence":"- Requires #11\n- Requires #12"}
```

簡單的 Markdown 表格也可以作為證據。例如實作 #250 時，只引用該列的完整原文。

```markdown
| Issue | 前置條件 | 相關討論 |
| --- | --- | --- |
| #250 | #11, #12 | #99 |
| #251 | #13 | #14 |
```

```json
{"status":"blocked","reason":"dependency","blocked_by":[11,12],"evidence":"| #250 | #11, #12 | #99 |"}
```

項目欄須單獨寫本單編號，前置欄（例如 `前置條件`、`Requires`、`Blocked by`）只列本地編號。
#99 和另一列的 #13 都不能用來延後 #250。runner 逐一核對引句和編號，只等待 GitHub 上仍開啟的前置單，
同批獨立項目照常執行。重試查詢或恢復工作時會重新核對正文與狀態。引句不符、編號無法核對或資料不全時，
runner 會說明原因，沿用一般阻塞處理，不會據此追加工作。舊版純文字仍是一般阻塞。
預覽不啟動 agent，因此只看得到 GitHub 關係、支援的內文格式與已保存的回報。

`--include-dependencies` 會遞迴加入同一 repository 的未完成前置項目，可能啟動實作並合併額外 PR。
共用的前置項目只加入一次，跨 repository 的依賴只列出，不自動派工。每輪結束時會重新檢查同批的前置項目，
有進展才重試，遇到循環或沒有可繼續的工作就列出原因並結束。背景工作會保存追加的項目與等待關係供 `jobs resume` 接續。
runner 不會寫入 GitHub 的依賴關係。新批次會重新讀取 Issue，若希望長期保留依賴，請登記 GitHub 關係或使用上述宣告。

Draft 或 Ready agent 回報 blocker 時，runner 會在關聯 PR 留言並加上 `needs-human`
（可用 `--needs-human-label` 自訂）。若還有下一筆，標記成功並完成 pane 清理後就繼續，不會關閉該 Issue 或 PR。
停用標籤、留言或貼標失敗、清理失敗，以及審查不收斂時，仍會停止批次。

有多支候選 PR、處理前 Issue 已關閉但無法核實對應的合併 PR，或流程失敗時，整批會停止。
從當前 Issue 和後續編號重跑。同一份 Draft 任務仍由原 agent 處理時，在相同的 tmux server
及暫存根目錄下使用 `--observe`，接回清單第一個 Issue 的 PR 交接，並略過該 PR 的初始派工。
後續 Issue 照常處理。第一個 Issue 若需要建立 PR，`--observe` 會停止並提示移除此旗標才能開始實作。
要重新派工時，先確認先前的 agent 已停止。遇到失敗時會保留既有的 agent pane 與 checkout 供檢查。

`--review-command` 與 `--extra-review` 可重複指定，在每支 PR 派送 Ready 指令前執行額外審查。

此指令需要受管理的 Draft 與 Ready agent，可用[設定檔](#loop-的-agent-預設值)、`--agent` 或個別角色旗標指定。需要建立 PR 時，實作 agent
也需要 repo 的 push 與建立 PR 權限。Draft／Ready 階段也預設使用目前工作目錄。
加上 `--isolated` 可讓 Issue 實作與 Draft／Ready 分別使用專用 clone。
Issue 實作 agent 在 Draft PR 經核實後即完成任務，runner 會先封存它的對話再關閉 pane，
規則與 `pr-loop` 相同，`--archive-sessions=false` 可停用。
加上 `--dry-run` 可查詢現有關聯並預覽動作，期間只會讀取 GitHub。

---

## Target 語法

`ask` 和 `follow` 的 pane 參數都支援以下格式：

| 格式 | 範例 | 說明 |
|------|------|------|
| `%ID` | `%27` | tmux pane ID（從 `list` 查詢） |
| `alias` | `claude-sport` | 用 `alias set` 設定的名稱 |
| `session:window` | `sport:1` | session 名稱 + window index |
| `session:window.pane` | `sport:1.0` | 精確到 pane index |
| `session:window-name` | `sport:crush` | 用 window 名稱（需唯一） |

> **建議：** 用 `tmux-ai list` 查詢 pane ID，再用 `alias set` 設定好記的名稱。

---

## 開發與測試

完整本機驗收使用 `bash scripts/accept-local-forge.sh`，請先準備依賴。見 [A1–A10 驗收表](docs/acceptance/local-forge.md)。

GitHub Actions 的 [CI](.github/workflows/ci.yml) 會在 PR（含 Draft）及推送到
`main` 時執行。它在 Ubuntu 26.04 上使用 `go.mod` 指定的 Go 版本，依序檢查 `gofmt`、
執行 `go vet ./...`、編譯 CLI、跑單元測試及下方的 `TestLiveDelivery`。
需要真實 agent 的封存測試只在本機手動執行。

```bash
# 單元測試（不需要 tmux server）
go test ./...

# 對真實 tmux server 與會重繪的 TUI 驗證 prompt 交付；需要 tmux 與 python3
TMUXAI_LIVE_TMUX=1 go test ./cmd/ -run TestLiveDelivery

# 以真實 agent 驗證任務完成後的對話封存；會用掉幾次簡短的模型回合
TMUX_AI_LIVE_AGENTS=claude,codex TMUX_AI_LIVE_WORKDIR=$PWD \
  go test ./cmd/ -run TestLiveAgentSessionArchive -v -timeout 30m
```

session 封存的 live 測試同樣是 opt-in。每個 agent 跑兩個情境：在 agent 已信任的
`TMUX_AI_LIVE_WORKDIR` 平行啟動兩個受管理任務，外加一個使用者自行開啟的 session，
確認只封存各任務綁定的對話；以及在暫時的專用 clone 啟動 agent，清除 clone 後仍能
`show --last-turn` 並以原 agent 恢復。後者會替這個暫時 clone 回答 agent 的信任目錄提示。

live tmux delivery 測試是 opt-in：它會建立真實 tmux session 與一個假的 agent TUI，
確認 `/new` 出現在輸入區後才送出、未送出時不重送，以及並行貼上不會混用 buffer。未設定 `TMUXAI_LIVE_TMUX=1` 時這些測試會直接 skip。

### 開發用的 agent skills

這些專案技能可直接使用，無須全域安裝。Codex 從 `.agents/skills/` 讀取，
Claude Code 透過 `.claude/skills/` 的 symlink 共用同一份內容。

| 想完成的工作 | 技能與使用範例 |
|---|---|
| 規劃 issue | [tmux-ai-issue-design](.agents/skills/tmux-ai-issue-design/SKILL.md)　把取消後接管的需求拆成可獨立驗收的工作。 |
| 審查狀態轉移 | [tmux-ai-state-review](.agents/skills/tmux-ai-state-review/SKILL.md)　檢查 agent 啟動期間新增 `needs-human` 是否仍會送出任務。 |
| 建立回歸測試 | [tmux-ai-regression-testing](.agents/skills/tmux-ai-regression-testing/SKILL.md)　重現已回答的問題仍觸發提醒，補上正反案例。 |
| 回顧重複故障 | [tmux-ai-retro](.agents/skills/tmux-ai-retro/SKILL.md)　從兩輪審查紀錄找出最早能攔下故障的地方。 |

### 調查與修復 pr-loop / issue-loop 的 agent skill

在 Codex 輸入 `$tmux-ai-loop-repair session_name:window_index` 即可唯讀調查。
例如 `$tmux-ai-loop-repair tmux-qs:3` 會查明原指令停止或等待的原因、目前進度與下一步，
不會重跑或送出按鍵。也可指定 pane，例如 `$tmux-ai-loop-repair %971`。
要讓 agent 動手修復，可輸入 `$tmux-ai-loop-repair tmux-qs:3 修好並追到成功`。

[Skill](.agents/skills/tmux-ai-loop-repair/SKILL.md) 放在 `.agents/skills/tmux-ai-loop-repair/`，
Codex、agy 與 pi 從這裡讀取；Claude Code 透過 `.claude/skills/` 的 symlink 讀取同一份檔案。
pi 須先信任這個專案才會載入專案 skill，也可用 `pi --skill .agents/skills/tmux-ai-loop-repair` 指定。
修改 skill 的 `scripts/inspect-pane.sh` 後，執行 `.agents/skills/tmux-ai-loop-repair/scripts/inspect-pane-test.sh`
（需要 tmux 與 go；在獨立的 tmux server 中執行假的 runner）。

# tmux-ai

用自然語言操作 tmux 的 CLI 工具。透過 [Ollama](https://ollama.com) 本地 LLM 的 function calling，讓 AI agent 直接控制 tmux 的 session、window、pane，執行指令、監控輸出、協調多個 AI agent。

tmux-ai 是一人使用的工具：`pr-loop` 與 `issue-loop` 預設作者、審查者與合併者共用同一個 GitHub
帳號，以 tmux-ai 的獨立審查作為審查紀錄，不要求 GitHub approve，也只以 GitHub 實際會擋下合併的條件（例如必要 checks）作為阻礙。

---

## 目錄

- [需求](#需求)
- [安裝](#安裝)
- [快速開始](#快速開始)
- [全域設定](#全域設定)
- [指令參考](#指令參考)
  - [run](#run--執行一次性指令)
  - [repl](#repl--互動式對話)
  - [popup](#popup--tmux-快捷鍵彈出視窗)
  - [list](#list--查看目前-tmux-狀態)
  - [processes](#processes--找出執行中的-tmux-ai)
  - [sessions](#sessions--查看-loop-session-清理候選)
  - [agent-sessions](#agent-sessions--查閱與恢復受管理-agent-的原生對話)
  - [alias](#alias--pane-別名管理)
  - [watch](#watch--監控-pane-觸發動作)
  - [relay](#relay--將-pane-輸出轉送給-agent)
  - [broadcast](#broadcast--廣播同一指令到多個-pane)
  - [workflow](#workflow--多步驟-dag-工作流程)
  - [schedule](#schedule--排程指定時間執行指令)
  - [context](#context--全域-context-設定)
  - [pipe](#pipe--stdin-作為-context)
  - [ask](#ask--直接問-pane-裡的-agent)
  - [template](#template--儲存常用指令範本)
  - [follow](#follow--即時串流-pane-輸出)
  - [背景任務](#背景任務--server--monitor)
  - [tasks](#tasks--loop-任務狀態投影)
  - [pr-loop](#pr-loop--依-pr-狀態派工)
  - [issue-loop](#issue-loop--逐一實作-issue-並處理-pr)
  - [pingpong](#pingpong--兩個-agent-交替執行)
  - [coordinate](#coordinate--多-window-角色路由)
  - [handoff complete](#handoff-complete--原子提交-file-handoff-receipt)
- [Target 語法](#target-語法)
- [tmux.conf 快捷鍵設定](#tmuxconf-快捷鍵設定)
- [工作流程範例](#工作流程範例)
- [Agent 工具清單](#agent-工具清單)
- [Handoff transport](#handoff-transport)
- [開發與測試](#開發與測試)

---

## 需求

- Go 1.27.5+
- tmux 3.6a+（Ubuntu 26.04 LTS 與更新版本提供的 tmux）
- [Ollama](https://ollama.com) 在本機執行，並下載至少一個支援 function calling 的模型

**推薦模型**（支援 function calling）：

```bash
ollama pull gemma4:31b      # 預設
ollama pull qwen2.5:14b     # 較強，繁中理解佳
ollama pull gemma3:27b
```

---

## 安裝

```bash
git clone https://github.com/llmore/tmux-ai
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

確認 Ollama 已啟動且有模型：

```bash
ollama serve          # 若尚未啟動
ollama list           # 確認有模型
```

基本使用：

```bash
# 查看目前所有 tmux session/window/pane
tmux-ai list

# 執行一次性指令
tmux-ai run "在新 window 開啟 vim，並分割一個 shell pane 在下方"

# 指定模型
tmux-ai run --model qwen2.5:14b "切換到 sport session 的 crush window"

# 互動式 REPL
tmux-ai repl
```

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
`CLI flag` > `環境變數`（模型與 host）> `使用者設定檔` > `內建預設`。工作流的
角色、prompt 與 handoff 設定仍應放在各自的 preset。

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
tmux-ai pr-loop 333 --reviewer-agent opencode-local --scope-agent codex --dry-run
tmux-ai issue-loop 12 --agent 'pi -p {prompt}' --ready-agent codex
```

- Draft 和 Ready 依序採用個別角色旗標、`--agent`、`loop.draft_agent` 或
  `loop.ready_agent`、`loop.agent`。若兩個角色相同，只需設定 `loop.agent`。
- Issue 實作預設沿用選定的 Draft 指令與模式。可在 `loop.issue_agent` 單獨指定。
  `--agent` 會略過這個設定，`--issue-agent` 優先於兩者。
- 內建 Draft 驗收使用 `--reviewer-agent` 或 `loop.reviewer_agent`，範圍審查使用
  `--scope-agent` 或 `loop.scope_agent`。兩者各自預設沿用 Ready 的指令和模式。
  只改 reviewer 時，scope 仍跟隨 Ready。`--agent` 會略過兩個角色的設定檔預設值，
  各角色的 CLI 旗標優先。`--dry-run` 會顯示這兩個角色，範圍審查只在符合觸發條件時執行。
- 以上值和 `--review-agent` 都能填 preset 名稱或啟動指令。完全符合 `agents` 中的名稱時
  才展開一次。補充審查仍須明確指定 `--review-agent`。指定既有 pane 時跳過 `loop` 的 agent 預設值。
- 每個 preset 只需填 `command`。Codex、Pi、oh-my-pi、OpenCode 和 AGY 的非互動指令用 `{prompt}` 標出提示詞位置，
  例如 `pi --provider openai -p {prompt}`。互動式指令如 `codex` 直接填啟動指令。
  所有引數都寫在 `command`，例如 `opencode run {prompt} --title 審查`；沒有獨立的 `args` 欄位。
  非互動引數遵循和 CLI 旗標相同的限制。
  背景任務在提交時就會決定使用的指令與模式。請透過環境變數或 direnv 提供密鑰。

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
- `--dry-run` 不佔名額，也不建立任何 admission 狀態。`--observe` 仍可能派工，所以照常佔名額。
- 狀態放在 `$XDG_STATE_HOME/tmux-ai/server/admission/`。無法建立或讀取該目錄、記錄損毀時，會派工的 loop 會拒絕執行，而不是不受限地執行。
- runner 結束、被取消或崩潰，名額會跟著釋放（以 flock 判斷）。但 runner 已死不代表它啟動的 tmux agent 已停止：若它已派工，名額會保留，直到所記錄的 agent pane 已關閉、已結束、回到 shell，或畫面顯示已回到輸入提示（與 loop 判斷 pane 可接下一個任務相同的檢查）才回收。項目被取消或失敗時也一樣：只要已派工（包含 runner 自己啟動的 managed agent 與預先啟動的 `--draft-pane` / `--ready-pane`），名額就保留到 agent 回到提示或已停止，因為不加 `--observe` 的重試會另外啟動新的 agent。以 `--observe` 重跑則接回前一個 runner 的 agent：新 lease 取代舊的，並承接它的派工記錄、pane 與 claims，所以接手的 runner 再被取消時，名額仍保留到那些 agent 閒置；以 `jobs resume` 重跑同理。
- 背景佇列仍依序執行並排除前景 loop，所以實際並行數可能低於上限。

---

## 指令參考

### `run` — 執行一次性指令

```
tmux-ai run ["instruction"] [flags]
```

對整個 tmux 環境下達一個自然語言指令，agent 會觀察狀態、呼叫工具、完成任務後回報。

**Flags：**

| Flag | 縮寫 | 說明 |
|------|------|------|
| `--pane` | `-p` | 指定主要操作的 pane（%ID、alias 或 session:window.pane） |
| `--session` | `-s` | 指定 session（可搭配 `--window`） |
| `--window` | `-w` | 指定 window index 或名稱（搭配 `--session`） |
| `--file` | `-f` | 從檔案讀取指令 |
| `--resume` | — | checkpoint 檔案路徑（中斷後繼續） |
| `--report` | — | 執行完後輸出 HTML 視覺化軌跡報告到指定路徑 |

**範例：**

```bash
# 基本指令
tmux-ai run "在 github session 的 window 3 執行 make build，等待完成"

# 執行後產出 HTML 報告（含完整決策與工具呼叫時間軸）
tmux-ai run "幫我整理 sport session 的狀態" --report /tmp/report.html

# 指定目標 pane
tmux-ai run --pane %25 "這個 pane 在跑什麼？幫我中斷並清除輸出"
tmux-ai run --pane claude-sport "請問你目前在做什麼任務"

# 用 --session + --window 指定目標
tmux-ai run --session sport --window 1 "告訴這個 agent 先暫停"
tmux-ai run -s github -w 3 "切換到這個 window"

# 從檔案執行複雜腳本
tmux-ai run --file setup-dev.txt

# 中斷後繼續
tmux-ai run --resume /tmp/checkpoint.json "繼續之前的任務"

# 指定模型
tmux-ai run --model gemma3:27b "幫我整理所有 session 的狀態"
```

**`--report` HTML 軌跡報告：**

指定 `--report <path.html>` 後，執行完成（無論成功或失敗）會自動產出一份 HTML 報告，包含：

- 完整的決策與工具呼叫**時間軸**
- 每個 LLM 回應、tool call 參數、tool 結果
- 執行成功 / 失敗狀態
- 步數統計

```bash
tmux-ai run "review sport session 的所有 agent 進度" --report ~/reports/review.html
open ~/reports/review.html   # macOS
xdg-open ~/reports/review.html  # Linux
```

---

### `repl` — 互動式對話

```
tmux-ai repl [flags]
```

啟動互動式 REPL，可以連續輸入指令而不需每次重啟程式。每個指令都有最新的 tmux 狀態作為 context。

**Flags：**

| Flag | 說明 |
|------|------|
| `--keep-history` | 保留對話歷史（適合多步驟任務） |

**內建指令：**

| 輸入 | 動作 |
|------|------|
| `list` | 顯示目前 tmux 狀態 |
| `exit` / `quit` | 離開 |
| 空行或 Ctrl+D | 離開 |

**範例：**

```bash
tmux-ai repl

# REPL 內：
tmux-ai> 查看所有 session 目前在做什麼
tmux-ai> 幫我在 github session 開一個新 window 跑 htop
tmux-ai> list
tmux-ai> exit
```

---

### `popup` — tmux 快捷鍵彈出視窗

```
tmux-ai popup [flags]
```

設計用於 `tmux display-popup` 的輕量互動介面。按快捷鍵彈出浮動視窗，輸入指令，完成後自動關閉。

**Flags：**

| Flag | 縮寫 | 說明 |
|------|------|------|
| `--pane` | `-p` | 目標 pane（tmux binding 傳入 `#{pane_id}`） |
| `--session` | `-s` | 目標 session |
| `--window` | `-w` | 目標 window |
| `--multi` | `-m` | 保持開啟，可連續輸入多個指令 |

**tmux.conf 設定：**

```bash
# 加入 ~/.tmux.conf

# i 鍵：單次指令，執行後自動關閉
bind-key i run-shell "tmux display-popup -E -w 80% -h 60% -b rounded -T ' tmux-ai ' \"tmux-ai popup -p #{pane_id}\""

# I 鍵：多次指令，手動關閉
bind-key I run-shell "tmux display-popup -E -w 80% -h 60% -b rounded -T ' tmux-ai ' \"tmux-ai popup -p #{pane_id} --multi\""

# Alt+a：不需要 prefix key
bind-key -n M-a run-shell "tmux display-popup -E -w 80% -h 60% -b rounded -T ' tmux-ai ' \"tmux-ai popup -p #{pane_id}\""
```

載入設定：

```bash
tmux source ~/.tmux.conf
```

> **注意：** `#{pane_id}` 由 tmux 在執行前展開，讓 agent 知道你是從哪個 pane 觸發 popup，自動設為操作目標。

Popup 介面：

```
 tmux-ai  │  sport:1  %24  [crush]  [busy]
────────────────────────────────────────────────────────────
❯ 請幫我整理這個 agent 的輸出並總結
```

---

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
tmux-ai agent-sessions resume LAUNCH [--cd DIR]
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
| Pi | 以 `--session-dir` 指定本次啟動專用的 session 目錄、`--session-id` 指定自選的 UUID，只封存目錄內檔名與標頭 `id` 都符合該 ID 的 JSONL，不用「最新 session」推測 | 匯出備份：核對標頭 `id` 後複製原生 JSONL 到啟動紀錄目錄 | `pi --session <封存檔>`。原工作目錄已移除時，Pi 會問是否改在目前目錄繼續：選 `Continue` 沿用同一個 session（下次仍會再問），選 `Fork` 則另開新 session ID |

**AGY 不支援封存**。以 agy 1.5.32 查證，`agy conversations` 提供 `list`、`clean` 和 `compact`，
沒有原生匯出指令。非互動派工可用 CLI 回傳的對話 ID 在同一個 pane 續接。
任務完成後 runner 會說明已略過封存並關閉 pane。請在 AGY 內管理對話。

Runner 從啟動指令的執行檔名稱選擇轉接器，例如 `claude --dangerously-skip-permissions`
或 Codex 執行檔的完整路徑。使用 shell 語法（引號、管線、`$VAR` 等）的啟動指令無法安全
附加參數，會視為沒有轉接器。Codex 轉接器會取代該次啟動的 `notify` 設定。
Agent 在同一 pane 內用 `/clear` 開新對話時會一併封存（OpenCode 與 Pi 只封存啟動時指定的那一個 session，pane 內用 `/new` 另開的對話不在封存範圍）；改用 `/resume` 開啟其他對話，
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

**別名在所有指令都可使用：**

```bash
tmux-ai run --pane claude-sport "你目前的任務進度如何"
tmux-ai watch build-pane "error:" --then "修正這個錯誤" --pane claude-sport
tmux-ai relay "修正 build 錯誤" --from build-pane --to claude-sport
tmux-ai broadcast "總結進度" --panes "claude-sport,opencode-hufu"
```

---

### `watch` — 監控 pane，觸發動作

```
tmux-ai watch <pane> <pattern> [flags]
```

輪詢指定 pane，當內容符合 pattern（字串或 regex）時執行動作。觸發時，pane 的內容會自動作為 context 傳給 `--then` 的 agent。

**Flags：**

| Flag | 預設 | 說明 |
|------|------|------|
| `--notify` | — | pattern 符合時顯示通知訊息 |
| `--then` | — | pattern 符合時執行的 AI 指令（pane 內容作為 context） |
| `--pane` | 監控的 pane | `--then` 的目標 pane |
| `--keys` | — | pattern 符合時送出的原始按鍵（`\n` 代表 Enter） |
| `--absent` | — | 反轉觸發條件：等文字**消失**才觸發（預設等文字出現） |
| `--range` | — | Python slice 語法，只看指定範圍的行（如 `[-5:]`）；pattern 傳空字串時只要範圍內有**任何變化**就觸發 |
| `--interval` | `2000` | 輪詢間隔（毫秒） |
| `--once` | `true` | 符合一次後停止 |
| `--lines` | `50` | 擷取的 pane 行數（建議設大於 range 最大需求） |

**範例：**

```bash
# build 完成時通知
tmux-ai watch build-pane "Build succeeded" --notify "Build 完成！"

# 出現錯誤時請 claude 修正
tmux-ai watch build-pane "error:" \
  --then "修正上方的 build 錯誤" \
  --pane claude-sport

# 等 "Building..." 消失後再做事（--absent）
tmux-ai watch build-pane "Building..." --absent \
  --then "build 完成，幫我跑測試" \
  --pane claude-sport

# 等 spinner 消失後通知
tmux-ai watch deploy-pane "Deploying" --absent --notify "Deploy 完成！"

# 自動回答確認提示
tmux-ai watch deploy-pane "Continue? \[y/N\]" --keys "y"

# 持續監控，不停止
tmux-ai watch %25 "FAIL|ERROR" --notify "有東西失敗了" --once=false

# 等 build-pane 最後 5 行有任何變化（不需要指定 pattern）
tmux-ai watch build-pane --range "[-5:]" \
  --then "最後幾行有變化，幫我分析" --pane claude-sport

# 只在最後 10 行中尋找 pattern
tmux-ai watch build-pane "error" --range "[-10:]" \
  --then "修正這個 build 錯誤" --pane claude-sport

# 監控特定行範圍有無變化（--lines 需夠大）
tmux-ai watch status-pane --range "[0:3]" --lines 20 \
  --notify "狀態列有更新！"

# [~:] 動態追蹤：有任何行變化就把「變化起點到最後」傳給 agent
tmux-ai watch log-pane --range "[~:]" --lines 200 \
  --then "幫我分析剛才新增的 log" --pane claude-sport

# Regex pattern
tmux-ai watch build-pane "^(ERROR|FATAL):" \
  --then "分析並修正這個嚴重錯誤" \
  --pane claude-sport \
  --interval 1000
```

**`--range` slice 語法：**

| 範例 | 說明 |
|------|------|
| `[-5:]` | 最後 5 行 |
| `[:5]` | 前 5 行 |
| `[10:20]` | 第 10–19 行（0-based） |
| `[-10:-3]` | 倒數第 10 到倒數第 4 行 |
| `[5:]` | 第 5 行到最後 |
| `[~:]` | **動態**：從第一行有變化的地方到最後（自動找 diff 起點） |

> `[~:]` 是特殊 sentinel：程式會記錄上次擷取的完整內容，偵測到任何行改變時，自動以**最先發生變化的行號**作為起始 index，回傳從那行開始的所有內容。`--lines` 決定擷取多少行，range 的計算基於擷取到的行數。

---

### `relay` — 將 pane 輸出轉送給 agent

```
tmux-ai relay <instruction> --from <pane> --to <pane> [flags]
```

監控 `--from` pane，擷取其內容作為 context，執行 instruction 並讓 agent 在 `--to` pane 操作。

適合「A pane 的輸出 → B agent 處理」的工作流程。

**Flags：**

| Flag | 預設 | 說明 |
|------|------|------|
| `--from` | （必填） | 來源 pane（ID 或 alias） |
| `--to` | （必填） | 目標 agent pane（ID 或 alias） |
| `--trigger` | — | 等到此 pattern 出現才觸發（省略則立即執行或偵測新內容） |
| `--continuous` | `false` | 持續運作，每次有新內容就 relay |
| `--interval` | `3000` | 輪詢間隔（毫秒，搭配 `--trigger` 或 `--continuous`） |
| `--lines` | `80` | 擷取來源 pane 的行數 |

**範例：**

```bash
# 立即擷取 %25 的內容，讓 %27 的 agent 處理
tmux-ai relay "檢查這個輸出並執行建議的修正" --from %25 --to %27

# 等 build 出錯，請 claude 修正
tmux-ai relay "修正上方的 build 錯誤" \
  --from build-pane --to claude-sport \
  --trigger "error:"

# 持續協作：opencode 有新輸出就轉給 claude 決定下一步
tmux-ai relay "根據最新輸出決定下一步行動" \
  --from opencode-hufu --to claude-sport \
  --continuous --interval 5000
```

---

### `broadcast` — 廣播同一指令到多個 pane

```
tmux-ai broadcast <instruction> [flags]
```

對多個 pane 同時執行相同的 AI 指令，預設平行執行。每個 agent 都以對應的 pane 作為主要操作目標。

**Target 選擇（至少一個）：**

| Flag | 說明 |
|------|------|
| `--panes` | 逗號分隔的 pane ID 或 alias |
| `--session` | 指定 session 的所有 pane |
| `--process` | 執行指定程式名稱的所有 pane |
| `--sequential` | 依序執行（預設平行） |

可以組合多個 selector，重複的 pane 自動去重。

**範例：**

```bash
# 詢問所有 claude session 的進度
tmux-ai broadcast "用一句話總結你目前的任務" --process claude

# 對特定 pane 廣播
tmux-ai broadcast "執行測試並回報結果" --panes "build1,build2,%33"

# 整個 session 的 pane
tmux-ai broadcast "完成目前的工作並等候指示" --session github

# 組合：所有 opencode + 特定 pane
tmux-ai broadcast "總結進度" --process opencode --panes extra-pane

# 依序執行
tmux-ai broadcast "git status 並整理未提交的變更" \
  --session github --sequential
```

---

### `workflow` — 多步驟 DAG 工作流程

```
tmux-ai workflow run <file.yaml> [flags]
tmux-ai workflow validate <file.yaml>
```

以 YAML 定義多步驟自動化工作流程。受 [Argo Workflows](https://argoproj.github.io/workflows/) 設計啟發，支援 DAG 依賴、條件執行、步驟間傳遞 context。

**概念對照：**

| Argo | tmux-ai workflow |
|------|-----------------|
| Template | step `type` |
| DAG / Steps | `depends:` 自動形成依賴圖 |
| Artifacts | `context_from:` 傳遞 step output |
| Parameters | `params:` + `{{params.key}}` |
| Exit Handler | `when: always` + `on_failure: continue` |
| Conditions | `when: contains(steps.X.output, "text")` |

**Step 類型：**

| type | 說明 |
|------|------|
| `run` | Agent 執行自然語言指令（預設） |
| `send` | 直接把指令送進已在執行的 agent pane（不經 LLM planner） |
| `watch` | 輪詢 pane 直到 pattern 出現，output 是捕獲內容 |
| `shell` | 直接執行 bash 指令（不經 LLM） |
| `launch` | 開新視窗、啟動程式、等待就緒、送入指令（不經 LLM） |
| `wait` | 等待到自然語言指定的時間點（不經 LLM） |
| `relay` | 擷取 from pane → agent 在 to pane 操作 |
| `broadcast` | 同一指令平行發給多個 pane |

`run` 會先請 LLM planner 決定是否以及如何送出指令；`send` 則把 `instruction` 直接貼進
已在執行中的 agent pane，不呼叫 planner，送出後等待畫面輸出穩定再擷取為 step output。
啟用 artifact handoff 時，`send` step 會得到自己的 outbox，agent 必須把 handoff 檔案寫在
該 outbox 內：

```yaml
- name: ask-existing-agent
  type: send
  pane: "{{params.reviewer_pane}}"
  instruction: >-
    依照 {{steps.implement.output}} 的內容檢查最新變更，並把結論寫成本輪 handoff 檔案。
```

**Template 語法：**

| 語法 | 說明 |
|------|------|
| `{{params.KEY}}` | 代入 workflow params（或 `--param KEY=value` 覆寫） |
| `{{steps.NAME.output}}` | 代入指定步驟的 output（用於 `depends:` 之後的步驟） |

**`launch` step 欄位：**

| 欄位 | 說明 |
|------|------|
| `window` | 新視窗名稱 |
| `cwd` | 工作目錄（支援 `{{steps.NAME.output}}`） |
| `command` | 要啟動的程式（e.g. `claude`） |
| `pattern` | 等待此字串出現才代表程式就緒 |
| `timeout` | 等待 pattern 的秒數（預設 30） |
| `input` | 就緒後送入的文字（自動加 Enter） |

```yaml
- name: open-claude-review
  type: launch
  window: pr-review
  cwd: "{{steps.clone-repo.output}}"   # 取上一步 shell 的 echo 輸出
  command: claude
  pattern: ">"
  timeout: 30
  input: "/review https://github.com/owner/repo/pull/42"
```

**`wait` step 欄位：**

| 欄位 | 說明 |
|------|------|
| `until` | 自然語言時間表達式（支援與 `schedule` 相同的所有格式） |

```yaml
- name: wait-until-tonight
  type: wait
  until: "今晚七點"

- name: run-after-wait
  type: run
  pane: "{{params.claude_pane}}"
  instruction: "開始進行每日 code review"
  depends: [wait-until-tonight]
```

**`when` 條件：**

```yaml
when: always                                       # 無論如何都執行
when: on_success                                   # 預設：所有 deps 成功
when: on_failure                                   # 任何 dep 失敗才執行
when: "contains(steps.STEP_NAME.output, 'error')" # output 包含文字
when: "not_contains(steps.STEP_NAME.output, 'ok')"
```

**Flags（`workflow run`）：**

| Flag | 說明 |
|------|------|
| `--param key=value` | 覆寫 workflow params（可重複使用） |

**範例：**

```bash
# 驗證 workflow（不執行）
tmux-ai workflow validate examples/build-and-fix.yaml

# 執行
tmux-ai workflow run examples/build-and-fix.yaml

# 覆寫 params
tmux-ai workflow run examples/build-and-fix.yaml \
  --param build_pane=%25 \
  --param claude_pane=%27 \
  --param build_cmd="go build ./..."

# 指定模型
tmux-ai workflow run examples/multi-agent-review.yaml --model qwen2.5:14b
```

**Workflow YAML 格式：**

```yaml
name: build-and-fix
description: 執行 build，失敗時自動請 claude 修正

params:
  build_pane: build-pane    # 可用 --param 覆寫
  claude_pane: claude-sport
  build_cmd: "make build"

steps:
  # 無 depends 的 steps 自動平行執行
  - name: run-build
    type: run
    pane: "{{params.build_pane}}"
    instruction: "執行 {{params.build_cmd}} 並等待完成"

  # watch：輪詢直到 pattern 出現，output 供後續步驟使用
  - name: watch-result
    type: watch
    pane: "{{params.build_pane}}"
    pattern: "error:|Build succeeded"
    timeout: 120
    depends: [run-build]

  # watch + absent：等 "Building..." 消失後才繼續
  - name: wait-build-done
    type: watch
    pane: "{{params.build_pane}}"
    pattern: "Building..."
    absent: true              # 等文字消失
    timeout: 120
    depends: [run-build]

  # watch + range：最後 5 行有任何變化就觸發（不需要 pattern）
  - name: watch-output-tail
    type: watch
    pane: "{{params.build_pane}}"
    range: "[-5:]"            # Python slice，只看最後 5 行
    lines: 100                # 擷取 100 行供 slice 計算
    timeout: 60
    depends: [run-build]

  # watch + [~:] 動態追蹤：自動從最先變化的行開始，output 只含新增/變更內容
  - name: watch-new-output
    type: watch
    pane: "{{params.build_pane}}"
    range: "[~:]"             # 從第一行有變化的地方到結尾
    lines: 200
    timeout: 60
    depends: [run-build]

  # watch + range + pattern：只在最後 10 行中找 error
  - name: watch-error-in-tail
    type: watch
    pane: "{{params.build_pane}}"
    pattern: "error:"
    range: "[-10:]"
    timeout: 120
    depends: [run-build]

  # 條件執行：只在 build 失敗時執行
  - name: fix-errors
    type: run
    pane: "{{params.claude_pane}}"
    instruction: "修正上方的 build 錯誤"
    context_from: watch-result      # 把 watch-result 的 output 作為 context
    when: "contains(steps.watch-result.output, 'error:')"
    depends: [watch-result]

  # shell step：不需要 LLM
  - name: notify
    type: shell
    command: 'notify-send "Build" "Workflow complete"'
    when: always                    # 無論成敗都執行
    depends: [fix-errors]
    on_failure: continue            # 此步驟失敗不中止整個 workflow
```

**DAG 平行執行範例（`examples/multi-agent-review.yaml`）：**

```yaml
name: multi-agent-review
description: 兩個 agent 平行 review，完成後彙整

steps:
  # review-correctness 和 review-security 沒有相互依賴 → 自動平行
  - name: review-correctness
    type: run
    pane: "{{params.reviewer1}}"
    instruction: "review git diff 的 correctness"

  - name: review-security
    type: run
    pane: "{{params.reviewer2}}"
    instruction: "review git diff 的 security"

  # sync point：兩個都完成才執行
  - name: summarize
    type: run
    pane: "{{params.summary_pane}}"
    instruction: "根據以下兩份 review 整理 action items"
    context_from:
      - review-correctness
      - review-security
    depends: [review-correctness, review-security]
```

內建範例位於 `examples/` 目錄：

| 檔案 | 說明 |
|------|------|
| `examples/build-and-fix.yaml` | Build → 監控結果 → 失敗時請 claude 修正 |
| `examples/multi-agent-review.yaml` | 兩個 agent 平行 review → 彙整結論 |
| `examples/deploy-pipeline.yaml` | Build → Test → Deploy，失敗時 rollback |
| `examples/review-pr.yaml` | Clone GitHub PR repo → 在新視窗啟動 Claude Code review |
| `examples/implement-and-review.yaml` | Implementer 依規格實作並驗證 → reviewer 依同一份規格檢查變更（file handoff，`--param spec_file=…`） |
| `examples/review-and-fix.yaml` | Reviewer 先 review（可指定規格檔）→ 發現問題時交給 fixer window 修正 |
| `examples/pingpong-qwen35-4b-smoke.yaml` | Pingpong smoke test preset：planner/reviewer 快速往返，驗證交接與 coordinator 路由 |
| `examples/pingpong-demo-agent.py` | Smoke test 用的極簡 deterministic agent（planner / reviewer），不需 Codex 或 Claude |
| `examples/run-pingpong-smoke.sh` | Smoke test wrapper：建立兩個 window 跑 demo agent 並執行 pingpong |

---

### `schedule` — 排程，指定時間執行指令

```
tmux-ai schedule <time-expr> <instruction> [flags]
```

解析自然語言時間，等到該時刻再讓 agent 執行指令。程式在前景等待，時間到即執行。

**支援的時間格式：**

| 格式 | 範例 |
|------|------|
| 中文相對（N 分鐘/小時/秒後） | `10分鐘後`、`2小時後`、`半小時後`、`30秒後` |
| 中文絕對（今天） | `今晚七點`、`下午三點`、`早上九點`、`下午三點半` |
| 中文絕對（指定日） | `明天早上九點`、`明天晚上八點`、`後天下午三點` |
| 英文相對 | `in 10 minutes`、`in 2 hours` |
| 英文絕對 | `at 9pm`、`tonight at 7`、`tomorrow at 9am` |

**Flags：**

| Flag | 縮寫 | 說明 |
|------|------|------|
| `--pane` | `-p` | 目標 pane（%ID、alias 或 session:window.pane） |
| `--session` | `-s` | 目標 session |
| `--window` | `-w` | 目標 window（搭配 `--session`） |

**範例：**

```bash
# 10 分鐘後執行 build
tmux-ai schedule "10分鐘後" "執行 make build 並等待完成"

# 今晚七點提醒 code review
tmux-ai schedule "今晚七點" "提醒進行 code review" --pane claude-sport

# 明天早上九點開始跑測試
tmux-ai schedule "明天早上九點" "執行完整測試套件" --session github --window 3

# 半小時後部署
tmux-ai schedule "半小時後" "執行 deploy pipeline"
```

**輸出範例：**

```
[schedule] 將在 35 分鐘後（15:30）執行
           指令：執行 make build 並等待完成

[schedule] 時間到，開始執行...
```

---

### `context` — 全域 Context 設定

```
tmux-ai context <subcommand>
```

管理 `~/.config/tmux-ai/context.md`。此檔案的內容會自動 prepend 到每一次 `run` / `repl` / `popup` / `pipe` / `template run` 的 LLM 指令中，不需要每次重複說明背景。

**子指令：**

| 指令 | 說明 |
|------|------|
| `context show` | 顯示目前的 global context |
| `context edit` | 用 `$EDITOR` 開啟編輯 |
| `context set "text"` | 直接設定內容 |
| `context clear` | 刪除 context 檔案 |

**範例：**

```bash
# 設定一次，之後所有指令都會帶上這個背景
tmux-ai context set "工作環境：Go 專案。主要 agent：claude-sport。session sport 是主要工作區，github 是 CI。回答用繁體中文，盡量簡潔。"

# 確認設定
tmux-ai context show

# 用編輯器修改（支援 Markdown）
tmux-ai context edit

# 之後的指令自動帶上 context（不需要額外設定）
tmux-ai run "幫我整理一下目前的狀態"
tmux-ai popup -p claude-sport
```

---

### `pipe` — Stdin 作為 Context

```
tmux-ai pipe <instruction> [flags]
```

讀取 stdin 作為 context，傳給 LLM agent。適合把其他指令的輸出直接接入 tmux-ai。

**Flags：**

| Flag | 縮寫 | 說明 |
|------|------|------|
| `--pane` | `-p` | 目標 pane |
| `--session` | `-s` | 目標 session |
| `--window` | `-w` | 目標 window |
| `--label` | — | stdin 內容的標題（預設 `stdin`） |

**範例：**

```bash
# Review git diff
git diff | tmux-ai pipe "review 這個 diff，找出 correctness 和 security 問題" --pane claude-sport

# 分析 build log
cat build.log | tmux-ai pipe "這個 build 失敗的原因是什麼，如何修正"

# 從 list 找問題
tmux-ai list | tmux-ai pipe "哪些 agent 看起來卡住了或有異常"

# kubectl 日誌分析
kubectl logs pod/myapp --tail=100 | tmux-ai pipe "總結錯誤" --label "pod logs"

# 傳給特定 pane 的 agent 處理
cat error.log | tmux-ai pipe "修正這些錯誤" -p claude-sport -s github -w 3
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

### `template` — 儲存常用指令範本

```
tmux-ai template <subcommand>
```

將常用指令存成命名範本，避免重複輸入。儲存於 `~/.config/tmux-ai/templates.json`。

**子指令：**

| 指令 | 說明 |
|------|------|
| `template save <name> "<instruction>"` | 儲存範本（省略 instruction 從 stdin 讀取） |
| `template list` | 列出所有範本 |
| `template run <name> [--pane ...]` | 執行範本（支援 `--pane` / `-s` / `-w`） |
| `template get <name>` | 印出 instruction（供 shell 替換） |
| `template delete <name>` | 刪除範本 |

**範例：**

```bash
# 儲存常用範本
tmux-ai template save code-review \
  "review 最新的 git diff，列出 correctness、security 和 edge case 問題"

tmux-ai template save morning-check \
  "告訴我你昨晚做了什麼，還有什麼待完成的任務，用條列式回答"

tmux-ai template save wrap-up \
  "完成目前的工作，整理輸出，等候下一個指示"

# 列出所有範本
tmux-ai template list

# 執行範本
tmux-ai template run code-review --pane claude-sport
tmux-ai template run morning-check -s sport -w 2

# 配合 broadcast 使用
tmux-ai broadcast "$(tmux-ai template get morning-check)" --process claude

# 從 stdin 儲存多行範本
cat << 'EOF' | tmux-ai template save deploy-check
檢查 deploy 是否成功：
1. 確認 pod 都是 Running 狀態
2. 檢查 error log
3. 回報結果
EOF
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

> `follow` 與 `watch` 的差異：`follow` 輸出新增的行（streaming），`watch` 只在 pattern 出現時觸發動作（event-driven）。

### 背景任務 — server / monitor

```bash
tmux-ai server start
tmux-ai pr-loop 80 --repo owner/repo --draft-agent claude --ready-agent codex --background
tmux-ai issue-loop 12 15 --repo owner/repo --draft-agent claude --ready-agent codex --background
tmux-ai monitor
```

`--background` 回傳任務 ID。離開提交指令或 monitor 後，server 會繼續跑任務。
用 `tmux-ai jobs logs ID --follow` 追蹤輸出，或用 `tmux-ai jobs pane ID` 查找 agent。
指定 pane 的背景任務會在提交時記下每個 pane 的身分。之後 pane 被 respawn 或換成別的 process 時，runner 不會對它送任何指令，任務會停下，要重新提交。
背景 loop 依序執行，派工前會等前景 loop 結束。停止或中斷後，可先檢查保留的 pane，再接續或釋放佇列。
接續一般用 `jobs resume ID --confirmed --retry`：先查看保留的工作，runner 再從 GitHub 現況重跑目前項目，不接手先前派出的 agent。
例外是用 `--ready-agent` 自行啟動 Ready agent 的任務停在 Ready 階段，而且這個任務啟動的 Ready agent 已經不在時，可以直接 `jobs resume ID`。
server 以 tmux socket 與 pane 行程核對：pane 已關閉、已換成別的行程，或 tmux server 已結束，才再從 GitHub 現況重跑、啟動新的 Ready agent，不會讓同一個 PR 有兩個 Ready agent。
server 不會自己關掉 pane（關掉最後一個 pane 會連帶結束 session 或 tmux server）。Ready agent 仍開著時，檢查後自行關掉那個 pane 再接續，或用 `--confirmed --retry`。如果那是提交時 tmux server 的最後一個 pane，關掉它會連帶結束 server，之後接續就無法再啟動 agent，請先留著其他 session。
沒有記錄 Ready agent pane（例如升級前存下的任務，或 Ready agent 啟動到一半就停止）或無法確認那個 pane 時，也要求 `--confirmed --retry`。
Draft 階段的 agent 可能有尚未推送的工作，仍需人確認。

[指令、恢復方式與狀態目錄](docs/superpowers/specs/2026-12-11-tmux-ai-server-design.md)

---

### `tasks` — loop 任務狀態投影

```bash
tmux-ai tasks list [--state blocked,needs_input] [--json]
tmux-ai tasks show JOB/ITEM
```

背景任務處理的每個 Issue 或 PR 是一個任務，編號為 `JOB/ITEM`（例如 `0123456789abcdef/138`）。`tasks` 不另存狀態：每次執行都從 loop 已經存下的紀錄重建，所以 server 或 runner 重啟後仍可使用，也不需要 server 在跑。這是唯讀查詢，不會派工、建立 PR 或改動任何紀錄。

| 來源 | 用途 |
| --- | --- |
| `server` 目錄的任務紀錄與進度 | 任務狀態的依據（權威）：佇列、執行中、停止、失敗、完成 |
| `agent-sessions` 啟動紀錄 | 該任務的每次 agent 嘗試：launch ID、階段、工作目錄、原生 session ID |
| Draft 審查紀錄（`review-rounds.json`、`approved.json`） | 最近一輪審查的 HEAD、live base、結論與下一步 |
| 任務紀錄的 pane 與身分 | 僅供觀察：核對後才顯示為目前的 worker |

狀態為 `queued`、`running`、`needs_input`、`blocked`、`done`、`cancelled`，每列附原因、下一步與 PR 連結：

- `queued`：任務等待 server 派工，或等待並行名額（admission）。
- `running`：runner 正在處理。
- `needs_input`：只有這個狀態來自觀察。任務紀錄的 pane 仍是原本的 pane（socket、啟動時間與 process 都相符），且畫面上有需要人回應的權限確認、選單或登入提示，辨識沿用 `issue-loop` 等待 Draft 時的人工輸入判斷。`--json` 的 `basis` 會標示為 `pane screen (observed)`；其餘狀態的 `basis` 都是 `job record`。
- `blocked`：任務失敗、被中斷、留給人處理（`needs-human` label），或是延後的 tracking issue。下一步欄給出 `jobs logs`、`jobs resume` 或 `jobs release` 指令。
- `done`：任務紀錄顯示該項目已完成。pane 上看起來完成的文字不會讓任務變成 `done`。
- `cancelled`：任務被 `jobs stop` 停止。

任務紀錄的 pane 會標示為 `live`、`exited`、`gone`、`stale` 或 `unknown`。tmux server 重啟後，同一個 pane ID 可能屬於別的 process，這種 `stale` 的 pane 與已關閉的 pane 一樣不會被當成目前的 worker，也不會讀取它的畫面。

`tasks` 和 server 用相同條件判斷能否直接恢復。若排隊時就取消，或無法確認這個 job 啟動的 Ready agent 已離開，
請先檢查工作紀錄和保留的 pane，再用 `tmux-ai jobs resume ID --confirmed --retry` 重跑目前項目。只有仍占用佇列的 job 會列出 `jobs release` 選項。

`tasks` 只讀取本機的紀錄，不查詢 GitHub。重啟後不會重複派工或建立 PR，是因為它根本不派工；runner 的重複處理防護仍由既有的 admission claim 與 `jobs resume` 的確認流程負責。

已知限制：只涵蓋由 server 提交的背景任務（前景 loop 不寫任務紀錄）；任務進度只保存目前項目，所以多個 PR 的任務中，較早被 `needs-human` 標籤跳過的 PR 無法辨識，會顯示為 `done`（只有最後處理的項目會顯示為 `blocked`）；issue-loop 的批次中，已完成的前幾個 Issue 不會顯示 PR 連結，因為任務進度只保存目前項目的 PR；在這項功能之前啟動的 agent 嘗試沒有任務標記，不會列在 `attempts`；尚未提供 Coordinator 的停止與重新派工動作（仍用 `jobs stop`、`jobs resume`）。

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
只有進入獨立審查才留下輪次，未送審的失敗、花費、合併後回歸不在統計內。
模型組合的結果可用來追查修正過程，單靠退回次數無法認定缺陷的作者。

### 互動選取編號

在終端機省略編號時，`issue-loop` 和 `pr-loop` 會用 `gh issue list` 或 `gh pr list` 列出最多 100 筆開啟中的項目，顯示編號與標題。可用 `--repo` 指定來源。

```bash
tmux-ai issue-loop --agent codex --dry-run
tmux-ai pr-loop --repo owner/repo --agent codex --background
```

內建 [fzf](https://github.com/junegunn/fzf)，不需要另外安裝。可輸入關鍵字搜尋，按 Enter 選取目前項目，或用 Tab 依序勾選多筆後按 Enter。按 Esc 取消。依選取順序處理，`--background` 也會先完成選取才提交。其他項目可直接指定編號。

### 從檔案或 stdin 讀取編號

`pr-loop` 和 `issue-loop` 都可以直接列出編號、用 `--file PATH` 讀取一份檔案，或用單獨的 `-` 讀取 stdin。每次只選一種來源。在非互動環境必須明確指定來源。

```bash
tmux-ai issue-loop --file issues.txt --background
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

### `pr-loop` — 依 PR 狀態派工

可以[互動選取編號](#互動選取編號)，也可以[從檔案或 stdin 讀取編號](#從檔案或-stdin-讀取編號)。

可透過[設定檔](#loop-的-agent-預設值)、共用的 `--agent` 或各階段的旗標指定 agent，runner 會依 PR 狀態送出內建提示詞。

```bash
tmux-ai pr-loop 333 334 335 --repo owner/repo \
  --draft-agent claude --ready-agent codex --wait-draft-ci
```

此模式可從一般 shell 或 tmux 執行，需安裝 tmux、已登入的 GitHub CLI，以及指定的 agent。
`--draft-agent` 和 `--ready-agent` 接受執行檔路徑或由 tmux 的 shell 執行的啟動指令。
啟動指令有參數時，請將整串指令引起來，例如 `--ready-agent 'agy --dangerously-skip-permissions'`。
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
  --draft-agent 'opencode run {prompt}' --ready-agent 'direnv exec . pi -p {prompt}'

tmux-ai pr-loop 333 --repo owner/repo \
  --draft-agent 'ollama launch pi --model qwen3-coder -- -p {prompt}' \
  --ready-agent 'direnv exec . ollama launch opencode --model qwen3-coder -- run --standalone {prompt}'
```

**[Codex CLI 非互動模式](https://developers.openai.com/codex/noninteractive/)**

```bash
tmux-ai pr-loop 333 --agent 'codex exec -s workspace-write'
tmux-ai issue-loop 12 --issue-agent 'codex exec {prompt}'
```

`auto` 會辨識 `codex exec` 和 `codex e`。每輪透過標準輸入傳入提示詞，`{prompt}` 可省略。
Runner 會加上 `--json`，在 pane 顯示 Codex 的回覆，並從 `thread.started` 取得 thread ID。
同一 pane 的下一輪會用 `codex exec resume <ID> -` 續接。缺少 ID、ID 改變、未收到
`turn.completed` 或程序失敗時，該輪會報錯。請勿自行指定 `resume`、`--last`、`--ephemeral`、
`-C` 或 `--worktree`。請先設定所需的檔案寫入與網路權限，runner 不會自動放寬沙箱限制。

**[Codex App Server 串流模式](https://developers.openai.com/codex/app-server/)**

```bash
tmux-ai pr-loop 333 --draft-agent 'codex app-server'
tmux-ai issue-loop 12 --issue-agent 'codex app-server -c sandbox_mode=workspace-write'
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
tmux-ai pr-loop 333 --draft-agent 'omp --print' --ready-agent codex
```

`auto` 會辨識 `omp -p` 和 `omp --print`。省略 `{prompt}` 時，runner 會將提示詞放在最後。
未指定 `--mode` 時，runner 會自動加上 `--mode json`，與 Pi 共用即時進度顯示。同一 pane 的後續任務會用相同的 `--session-id` 續接對話。
tmux-ai 僅支援 omp 非互動派工，會略過封存，對話由 omp 自行保存。

**Antigravity CLI（AGY）**

先用官方 `agy` 登入個人 Google 帳號並選擇方案，確認工作目錄和工具權限。
[無頭模式](https://antigravity.google/docs/cli/headless/) 沿用 CLI 的登入狀態，
tmux-ai 不需要取得 OAuth 憑證，也不會自動加入免確認旗標。

```bash
tmux-ai pr-loop 333 --draft-agent 'agy -p {prompt}' --ready-agent codex
tmux-ai issue-loop 12 --agent 'agy --print {prompt}'
```

`-p`、`--print` 和 `--prompt` 後須緊接 `{prompt}`，若旗標放在指令最後可省略提示詞位置。
每輪執行一次原版 CLI。Runner 自行加入 `--output-format stream-json`，在 agent pane 即時顯示回覆片段和工具開始、完成或失敗的狀態。
工具參數和輸出不會顯示。Runner 從最後成功的 `result` 事件取得
`conversation_id`，同一 pane 下一輪以 `--conversation` 指定該 ID。請勿自行指定輸入輸出格式、
續接旗標或互動提示詞。結果失敗、ID 缺失或改變時，該輪會報錯。不同 pane 各自建立對話。

依 [Google 使用條款](https://antigravity.google/terms/)，請以官方 CLI 作為工具或子代理使用，
遵守方案用量限制，勿將它改為原始模型代理服務或跨使用者共用個人額度。

Draft 和 Ready 可用 `--draft-agent-mode`、`--ready-agent-mode` 指定模式。
Issue 實作預設沿用 Draft，可用 `--issue-agent-mode` 覆寫。
獨立審查和範圍審查可分別用 `--reviewer-agent-mode`、`--scope-agent-mode` 覆寫模式。
為角色指定其他指令時，使用該 preset 的模式或 `auto`。補充審查共用 `--review-agent-mode`，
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
  --draft-agent 'direnv exec . pi' --draft-agent-mode pi \
  --ready-agent 'ollama launch opencode --model qwen3-coder' --ready-agent-mode opencode \
  --dry-run
```

`--dry-run` 可預覽該階段實際使用的指令。Ollama 的模型參數放在 `--` 前，agent 的參數放在後面。
明確指定 `codex`、`pi` 或 `opencode` 模式時，runner 也會為 `ollama launch` 補上缺少的 `--`。
自訂 wrapper 若無法自動辨識，可指定對應的模式。Wrapper 本身要啟動非互動 CLI，並轉交
runner 附加的 session 參數和提示詞參數。Codex wrapper 也要轉交標準輸入並保留 JSON 事件。

`direnv exec .` 每輪從 agent 工作目錄載入環境，適用於既有 tmux server 和 `--background`。
若使用 `--isolated-checkout`，專用 clone 可能沒有原本的 `.envrc`，可指定固定目錄，
例如 `--ready-agent 'direnv exec /home/me/project pi -p'`。請先確認該目錄的 `.envrc`
可信且已獲授權，runner 不會執行 `direnv allow`。查詢版本及 OpenCode 匯出、匯入 session
也會透過 direnv。恢復對話時，相對路徑以恢復時選用的工作目錄為準。

非互動指令以空白分隔參數，不解析內層 shell 引號或變數。請先設定登入與工具權限，
runner 不會自動開啟免確認模式。請讓 runner 指定 session 和工作目錄。
同一 pane 的後續修正沿用該角色的 session，每次獨立審查會建立新 session。
停用封存仍會指定 session ID。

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
範圍審查與 `--review-agent` 也一樣。Runner 向 GitHub 核對 head、live base 與送審所需的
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
重跑時若次數仍達上限，runner 不會再派送 Draft 修正任務（包括 CI 失敗後的修正），也不會再啟動 reviewer；提高 `--max-review-rounds` 或設為 `0` 可繼續。
每輪記錄都存有當時的連續阻擋輪數，所以即使紀錄只保留最近 50 輪，大於 50 的上限仍會生效。
上限或 System One 讓 runner 停下時，觸發的那一輪會標上 `escalated`，`next_action` 記為交給人處理，
不會再指示 Draft agent 修正。System One 的停止只作用於當次執行，你決定繼續時重跑即可。
連續兩輪阻擋的發現提到相同檔案時，runner 在下一個 Draft 任務提醒 agent 先檢查做法本身或範圍是否需要調整，
再逐案修正。連續三輪阻擋都落在相同檔案（每輪與前一輪至少有一個相同檔案；中止或版本已變的輪次不計數也不中斷）時，
runner 在記錄第三輪前，讓範圍審查 agent 以軟體架構師（SA）的角色分析根因。
`pr-loop` 和 `issue-loop` 都沿用 `--scope-agent` 或 `loop.scope_agent`，預設使用 Ready 的指令和模式。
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

每輪 Draft 任務都有獨立的交接目錄，即使沿用同一個 pane 也會換目錄。派工訊息會提醒 agent 把
`ready.json` 寫在本輪 `prompt.txt` 旁。agent 送審前要從本輪 `received` 旁的 `ready.json` 讀回並核對 PR 編號、HEAD 和 base。
runner 只讀取本輪目錄，寫到舊目錄的候選回報不會觸發審查。

Draft agent 認為某個保存發現不成立、不打算為它改程式時，可以在候選回報 `ready.json` 加上
`"disputed":"<單行反駁，寫明是哪個發現、為何不成立>"`。runner 會把反駁帶進獨立審查的提示詞，要求 reviewer 回應反駁，
而不只是重述原本的發現。reviewer 若仍因那個被反駁的發現退回，要在 verdict 加上 `"upholds_disputed":true`；
這代表兩個 agent 意見不一致，多跑幾輪也不會收斂，runner 會立刻停下，照上限或 System One 停止的流程在 PR 留言列出
Draft agent 的反駁與 reviewer 的理由、加上 label，不等連續阻擋輪數達到上限，也不做範圍審查。
沒有反駁、reviewer 因其他發現退回，或 reviewer 接受反駁時，照常計數。

runner 因上限或 System One 停下時，會在 PR 留一則留言，寫明停止原因、連續阻擋輪數、最後一個阻擋發現與
`review-rounds.json` 的位置，並加上 `--needs-human-label` 指定的 label（預設 `needs-human`；repo 沒有這個 label 時
會先建立）。PR 維持 Draft。這個 label 也是暫停開關：pr-loop 與 issue-loop 遇到帶有它的 PR 會跳過，不派送任務也不審查，
issue-loop 會繼續處理下一個 issue。runner 執行中由你加上這個 label 時，runner 會在下一次把 PR 交給另一個 agent（派送 Draft／Ready 任務、啟動獨立審查、範圍審查或 `--review-agent`）前停下並以錯誤結束，不再留言；已在工作的 agent 會做完手上的任務。查詢 label 失敗時照常繼續。你決定好之後移除 label 再重跑即可繼續；若是上限讓 runner 停下，還需要提高
`--max-review-rounds`。PR 已經帶有這個 label 時不會再留言。`--needs-human-label ""` 停用留言、label 與暫停。
Draft 或 Ready agent 回報 blocker（`blocker.json`）時也一樣：runner 在 PR 留言貼出 blocker 內容與 HEAD，加上同一個
label。若 `issue-loop` 還有下一筆，貼標成功後會等目前的 agent 結束任務，再繼續下一個 Issue。
`pr-loop` 或已到最後一筆的 `issue-loop` 仍會停下並回報錯誤。請決定如何繼續，並把範圍決定或接受的限制寫進 PR 說明，讓獨立審查可以依據；之後移除 label，
不加 `--observe` 重跑，讓 runner 派送新任務。`--observe` 接回的 Draft 任務會沿用原本的 `blocker.json`，在同一個 HEAD
立刻再次停下；Ready PR 則會跳過初始派送，沒有 agent 工作。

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

可重複指定 `--review-command` 和 `--review-agent`，讓多個 reviewer 在 Ready agent 接手前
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
  --draft-agent claude --ready-agent codex --generic-prompts \
  --review-command "$hufu_review" \
  --review-agent 'agy --dangerously-skip-permissions'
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
  --draft-agent claude --ready-agent codex --ready-to-merge-label ready-to-merge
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

使用 `--draft-agent` / `--ready-agent` 時，runner 預設沿用目前工作目錄，只會
fast-forward 與 PR head 相容的分支。有未提交變更、目標分支含本機獨有提交，或
目標分支已在另一個 worktree 使用時，runner 會停止並回報原因。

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
使用既有 pane 時，獨立審查與範圍審查預設使用 Ready pane。明確指定 `--reviewer-agent`、
`--scope-agent` 或 `--review-agent` 時，該角色會在 Ready pane 所在的 session 另開 window。

Pi 可透過 `--draft-agent 'pi --provider openai --model gpt-6.2-sol'` 啟動。Runner 會在
Pi 的預設輸入框可接收指令時送出通用提示詞。

加上 `--isolated-checkout` 可在使用者的 cache 目錄建立專用 clone。此模式每次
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
獨立審查與 `--review-agent` 啟動的 reviewer 不封存，審查結束後照常關閉。
加上 `--archive-sessions=false` 可停用封存，恢復任務完成後直接關閉 pane 的行為。

加上 `--wait-draft-ci` 可讓 runner 接手等待 Draft PR 的 CI。派送 draft 指令時，runner
會附上交接檔路徑和格式。draft agent 完成送審前的修正、push、審查和本機驗證後，
會將本輪交接 ID、已驗證的 head SHA、base SHA 和需要等的 checks 寫進交接檔，
並在同一任務等待 runner 發布結果檔。check 名稱使用 GitHub 顯示的 `workflow / check`、
單獨的 check 名稱或 status context。runner 會把同一 head 上重複出現的 check 名稱
視為尚未完成。交接時只列預期在該 head 上回報一次的 checks。會因編輯 PR 說明或
轉 Ready 而重跑的 checks，依 repo 規則由 agent 在適用的階段確認最新一輪。
若沒有可交接的 checks，agent 自行等待並核對必要的 CI，跳過交接檔。
已完成的 `SUCCESS`、`SKIPPED` 與 `NEUTRAL` check 都視為通過。

CI 通過後，draft agent 讀取結果檔並重核專案的送審條件。CI 失敗或 head/base 變動時，
agent 可讀取原因並決定後續處理。缺少或尚未完成的 checks 會繼續等待，受
`--phase-timeout` 限制。等待已交接的 CI 時，若 `gh pr view` 執行失敗，runner 會
保留交接並在階段時限內重試。GitHub 再次確認 PR 仍為 Draft 後，才會繼續查 CI。
需要轉 Ready 才會開始的 checks 須依專案規則處理。`--wait-draft-ci` 適用於
`--draft-agent` / `--ready-agent` 啟動模式。若 `--observe` 遇到舊版 CI 交接檔，
請重新派送 Draft 任務以使用結果檔。
`--wait-draft-ci` 會用 `/proc` 記錄並比對 agent 的程序映像，以免結果送進被 exec 取代的程序，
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
| `--repo` | 目前 repo | 選填；`[HOST/]OWNER/REPO`，省略時由 `gh` 判斷 |
| `--agent` | 設定檔 | 共用的 agent 指令或 preset，可由個別角色旗標覆寫 |
| `--draft-agent` / `--ready-agent` | 設定檔 | 草稿修正／Ready 審查的啟動指令或 preset，與 pane 參數擇一組 |
| `--reviewer-agent` | Ready | 內建 Draft 候選版本的獨立審查指令或 preset |
| `--scope-agent` | Ready | 連續阻擋時負責根因與範圍審查的 SA 指令或 preset |
| `--review-command` | 空 | 在 runner 的目錄執行並將審查結果發佈到 PR 的 shell 命令，可重複指定 |
| `--review-agent` | 空 | 將審查結果發佈到 PR 的 coding agent 啟動指令，可重複指定 |
| `--wait-draft-ci` | `false` | draft agent 交接已驗證的候選版本後，由 runner 等待 CI |
| `--isolated-checkout` | `false` | 為 PR agent 建立專用 clone |
| `--archive-sessions` | `true` | 任務完成後先封存啟動的 agent 原生對話再關閉 pane；封存失敗時保留 pane，沒有轉接器的 agent 不封存、照舊關閉 |
| `--generic-prompts` | 未指定自訂指令時啟用 | 明確選擇內建 Draft／Ready 提示詞 |
| `--ready-to-merge-label` | 空 | 審查通過後貼上既有的 GitHub 標籤，供手動合併。啟用內建提示詞，與自訂階段指令擇一 |
| `--recommend-close-label` | 空 | 對已核實的關閉建議加上既有的 GitHub 標籤，適用於內建提示詞 |
| `--agent-start-timeout` | `1m` | 等待新啟動的 agent 出現輸入提示的上限（另加 2 秒穩定視窗） |
| `--task-receipt-timeout` | `5m` | 送出通用任務後的收件期限。啟用 System One 時，仍在工作的 AGY 最多延長一次 |
| `--draft-pane` / `--ready-pane` | 空 | 已啟動 agent 的 window 編號或完整 pane target，與 agent 參數擇一組 |
| `--draft-command` | 內建提示詞 | 自訂 Draft 階段指令，需同時指定 `--ready-command` |
| `--ready-command` | 內建提示詞 | 自訂 Ready 階段指令，需同時指定 `--draft-command` |
| `--poll-interval` | `10s` | GitHub 查詢間隔 |
| `--stable-polls` | `2` | 送出指令前，連續觀察到相同狀態的次數；merged 立即完成該 PR |
| `--phase-timeout` | `24h` | 補充審查、等待狀態變更、merge train 或 pane 輸入提示的各階段上限；`0` 不限制 |
| `--submit-delay` | `1s` | 貼上後等待多久再送 Enter |
| `--max-actions` | `20` | 每支 PR 派送提示詞的次數上限，超過時以錯誤結束 |
| `--max-auto-drafts` | `3` | 每支 PR 交還給 draft agent 的 bot 轉 Draft 次數上限（例如 CI 失敗後），超過時以錯誤結束；`0` 表示第一次就停止 |
| `--max-review-rounds` | `6` | 連續阻擋 Draft 的獨立審查輪數上限，達到時停止並交給人；`0` 不限制 |
| `--needs-human-label` | `needs-human` | runner 因審查不收斂或 agent 回報 blocker 而停下交給人時，在 PR 留言並加上的 label；帶有它的 PR 會被跳過，移除後繼續；空字串停用 |
| `--observe` | `false` | 跳過清單中第一支 PR 起始階段的指令，等待下一次狀態變更；接回已儲存的內建 Draft 任務 |
| `--watch-pane` | `false` | 監看目前階段的 agent 畫面並提醒 |
| `--diagnose-idle-after` | `0`（System One 為 `1m`） | 畫面持續多久未有可辨識進展後，請 Ollama 診斷；明確指定 `0` 時停用 |
| `--system-one-model` | 空 | 使用指定的 Ollama decision 模型提供流程建議及 pane 狀態分類，例如 `tev1:4b` |
| `--dry-run` | `false` | 依序查詢並印出每支 PR 的初始動作，不連線 tmux、不切 branch、不送指令 |

若要透過畫面追蹤 agent 的工作，可以開啟 pane 監看：

```bash
tmux-ai pr-loop 333 --draft-pane 1 --ready-pane 2 --watch-pane
```

每次確認 PR 仍在目前階段時，runner 會讀取對應 pane 的可見畫面，回報可辨識的執行指示
（如 `esc to interrupt`）與可見輸出變化，略過可辨識的忙碌計時列與輸入列。若畫面出現
等待核准或輸入的提示，或已觀察到活動後回到輸入提示，就會在 runner 終端印出提醒並送出
終端鈴聲。鈴聲的呈現取決於終端與 tmux 設定。同一提示持續顯示時只提醒一次，流程會繼續
監看 PR。可搭配 `--observe` 監看已在進行的工作。

runner 在每次取得本階段相同的 GitHub 狀態後，也會檢查 pane 的程序。連續兩次發現 agent
已退出、回到 shell，或 pane 無法讀取時，runner 會指出 PR 和階段並結束。GitHub 已顯示
入列或合併時，可以繼續等待 merge train 或完成該 PR。

`--diagnose-idle-after` 可搭配 `--watch-pane`。它只把有限長度的最近可見畫面送到
設定的 Ollama `--host` 和 `--model`，用來提示是否在等輸入、遇到工具錯誤或仍在工作。
每次持續停滯只會查一次；模型結果和錯誤只會顯示在 runner，GitHub 狀態仍決定交接。

```bash
tmux-ai pr-loop 333 --draft-agent claude --ready-agent codex \
  --watch-pane --diagnose-idle-after 5m --phase-timeout 2h
```

若設定 `--system-one-model` 或 `loop.system_one_model`，`pr-loop` 和 `issue-loop` 會用設定的 Ollama `--host`
呼叫 `/v1/systemone`。從監看 pane 的第一個有效畫面或最後一次可辨識的輸出／狀態變化
開始計時，預設滿一分鐘後在下一次輪詢觸發。會送出兩張有長度限制的近期可見畫面：
開始停滯時的畫面和現在的畫面。每一段持續停滯只查一次，已辨識出人工核准提示、
pane 在 copy mode、或 runner 已接手等待 CI 時會跳過。這個功能可獨立於 `--watch-pane` 使用。

```bash
tmux-ai pr-loop 333 --draft-agent claude --ready-agent codex \
  --host http://rog:11434 --system-one-model tev1:4b --diagnose-idle-after 45s
```

結果會在後續輪詢顯示為 `working`、`waiting`、`needs_input`、`idle`、`error` 或 `unknown`，
並附上模型信心值。查詢在背景執行，最多等 30 秒。畫面有新進展、切換 pane 或階段後，
舊查詢會捨棄。查詢期間畫面若只有輸入框文字、計時器或側欄這類不算進展的內容改變，結果仍會印出，
但會標註「the screen changed during the diagnosis; it describes the screen from Ns ago」，表示它描述的是 N 秒前的畫面。

`issue-loop` 等待 Draft PR 時，若 agent pane 停在需要人工回應的提示（權限確認、選單、登入），
runner 會輸出一次 `Issue #N pane %P needs human input ("提示文字"); respond in the pane…` 並響鈴，
即使沒有加 `--watch-pane`。runner 先沿用上述的明確提示辨識；辨識不到時，若 System One 對同一張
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
- 等待時間從 `--poll-interval`（預設 10 秒）開始，每次加倍到 1 分鐘。若設定的間隔已超過 1 分鐘，就沿用該間隔。輪詢成功後恢復原間隔。重試不限次數，仍受取消與已開始的階段期限限制。
- 認證失敗、權限不足或找不到資源（HTTP 401、403、404）立即回報。其他錯誤沿用各階段原有處理，例如一般 PR 狀態查詢連續三次取不到可用的版本資料就停止。

傳送失敗可能已部分貼上，runner 會停止，不會自動重送 Enter。Ctrl-C 或
SIGTERM 可停止 runner；已送入 agent 的工作仍會繼續。

批次中斷後可從當前 PR 和後續編號重新執行。
如果 agent 還在處理當前 PR，將該 PR 放在第一個並加上 `--observe`。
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
tmux-ai issue-loop 12 15 19 --repo owner/repo \
  --issue-agent codex --draft-agent claude --ready-agent codex --generic-prompts
```

依輸入順序處理 Issue。若有唯一一支在同一 repository、且經 GitHub 確認有關聯的
開啟中 PR，就直接接續其目前階段。否則，runner 預設會在目前工作目錄切到
`tmux-ai/issue-<number>` 分支，再啟動實作 agent。實作階段要求工作樹乾淨，且
`origin` 的 fetch 和 push URL 都指向目標 repository。若已有 Issue 分支，會保留本地提交、
接續遠端分支，或在本地只落後時快轉。若兩邊已分歧，runner 會停止並保留既有分支。
中斷後重跑時，runner 從 Git 與 GitHub 現況重新核對，不依賴上一個 agent 的回報：確認目前分支就是 `tmux-ai/issue-<number>`，並把 HEAD、預設分支 SHA、領先與尚未推送的提交數，以及下一步（推送、建立 Draft PR）顯示出來並附在實作提示詞。已有關聯 PR 時直接接續，不重複建立；重新派工的 agent 沒有先前 session 的記憶，只能依這份已核實的狀態接手。
工作樹有未提交的變更時，runner 在錯誤訊息列出變更的路徑並保持原樣，明確回報這些尚未存成提交的內容。
使用 `--isolated-checkout` 重跑時會建立新的 clone；若先前保留的 `issue-loop-*` clone 內有 origin 沒有的該 Issue 分支提交或未提交變更，runner 會停止並列出該 clone 的位置，不會當成全新工作派工。
agent 會驗證變更、push 並建立以預設分支為目標的 Draft PR。PR 說明使用
`Closes #<number>` 建立關聯，並記錄原始失敗、預期結果、已執行的驗收案例，以及這支 PR 不做的事與已知限制。
實作提示詞也要求 agent 不為 Issue 沒要求的罕見輸入新增保存的狀態、旗標、選項或特例，改列為已知限制；獨立審查依 PR 說明寫明的限制，把範圍外的情況列為 follow-up 而不阻擋。省略 `--issue-agent` 時使用 `--draft-agent` 的啟動指令。
也可使用 [pr-loop](#pr-loop--依-pr-狀態派工) 的非互動派工方式，例如 `--issue-agent 'pi -p'`。

等待實作 agent 建立 Draft PR 期間若斷線，runner 會保留原有 agent 並自動重試，詳見 [GitHub 查詢失敗時的重試](#github-查詢失敗時的重試)。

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
指定 `--sa-agent` 或 `loop.sa_agent` 可選擇規劃用的指令或 preset，省略時沿用範圍審查 agent。
`--sa-agent-mode` 可覆寫執行模式。

```bash
tmux-ai issue-loop 12 15 --agent codex --dry-run
tmux-ai issue-loop 12 --agent pi --sa-plan always --sa-agent codex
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
派送各階段指令前會重新核對關聯。候選 PR 來自 Issue 的關閉連結，或同一 repository 中
`tmux-ai/issue-N` 分支的 PR；不要求 PR 寫 `Closes #N`，一支 PR 也可以同時關閉清單中的多個 Issue。
PR 合併或收到已核實的關閉建議後，runner 會處理下一個 Issue。關閉建議保留 Issue
與 PR 的狀態。PR 合併後最多等 10 秒，讓 GitHub 更新 Issue 和關閉事件；Issue 仍未關閉、
由其他 PR 關閉或無法核實時，runner 只印出警告並繼續下一個 Issue，請事後手動確認。若關閉事件
記錄的是 commit，runner 會核對該 commit 是否關聯到同一 repository 中唯一一支已合併、
且具有該 Issue 關閉連結的 PR。已能核實合併關係的關閉 Issue 會跳過。

`tracking` 標籤表示該 Issue 用來追蹤工作與驗收。具有 GitHub 原生子 Issue、且沒有可接續 PR
的母 Issue 也會視為追蹤單。開啟中的追蹤單會列出仍開啟的子 Issue 和 GitHub `blocked by` 依賴，
延後處理並繼續同批後續項目。若兩者都已結案或沒有登記關係，會提示檢查母 Issue 的結案條件。
請直接對要實作的子 Issue 執行 `issue-loop`。已關閉的追蹤單會跳過。

有追蹤單延後時，整批跑完才以非零狀態結束並列出延後的編號，`--dry-run` 也會顯示相同判斷。
背景執行會保留延後的編號供摘要，結束後會放行下一個背景工作。要重新檢查先前延後的項目，
請以這些編號另跑一批。

Draft 或 Ready agent 回報 blocker 時，runner 會在關聯 PR 留言並加上 `needs-human`
（可用 `--needs-human-label` 自訂）。若還有下一筆，標記成功並完成 pane 清理後就繼續，不會關閉該 Issue 或 PR。
停用標籤、留言或貼標失敗、清理失敗，以及審查不收斂時，仍會停止批次。

有多支候選 PR、處理前 Issue 已關閉但無法核實對應的合併 PR，或流程失敗時，整批會停止。
從當前 Issue 和後續編號重跑。同一份 Draft 任務仍由原 agent 處理時，在相同的 tmux server
及暫存根目錄下使用 `--observe`，接回清單第一個 Issue 的 PR 交接，並略過該 PR 的初始派工。
後續 Issue 照常處理。第一個 Issue 若需要建立 PR，`--observe` 會停止並提示移除此旗標才能開始實作。
要重新派工時，先確認先前的 agent 已停止。遇到失敗時會保留既有的 agent pane 與 checkout 供檢查。

`--review-command` 與 `--review-agent` 可重複指定，在每支 PR 派送 Ready 指令前執行額外審查。

此指令需要受管理的 Draft 與 Ready agent，可用[設定檔](#loop-的-agent-預設值)、`--agent` 或個別角色旗標指定。需要建立 PR 時，實作 agent
也需要 repo 的 push 與建立 PR 權限。Draft／Ready 階段也預設使用目前工作目錄。
加上 `--isolated-checkout` 可讓 Issue 實作與 Draft／Ready 分別使用專用 clone。
Issue 實作 agent 在 Draft PR 經核實後即完成任務，runner 會先封存它的對話再關閉 pane，
規則與 `pr-loop` 相同，`--archive-sessions=false` 可停用。
加上 `--dry-run` 可查詢現有關聯並預覽動作，期間只會讀取 GitHub。

---

### `pingpong` — 兩個 Agent 交替執行

```
tmux-ai pingpong [flags]
```

協調兩個 pane 裡的 AI agent（例如 Codex 和 Claude Code）：送初始指令到起始 pane，等待完成後捕捉輸出，再 relay 到下一個 pane，循環直到偵測到停止關鍵字。預設採固定交替；加上 `--coordinator` 後，每輪由 LLM 根據最新結果決定下一個 pane 與交接指令。

**由誰開始？** 預設 `--start auto`，由本地 LLM 根據 `--initial` 指令和兩個 pane 的 role 描述自動判斷。也可用 `--start pane1` 或 `--start pane2` 手動指定。

> 直接透過 tmux `send-keys` / `capture-pane` 與 pane 互動，適合任何互動式 CLI agent。`--start auto`、`--coordinator` 和 `--summarize` 會使用設定的 Ollama LLM。

#### 完成與停止偵測

pingpong 靠兩個標記運作：

| 標記 | Flag | 用途 |
|------|------|------|
| Done marker | `--done`（預設 `DONE`） | agent 完成單回合時輸出的字串，偵測到就切換到下一個 pane |
| Stop keyword | `--stop`（預設 `ALL_DONE`） | 無 coordinator 時直接停止；啟用 coordinator 時視為停止請求，須通過 policy |

> **重要：** pingpong 會在每輪基礎標記後加上 run/round token，例如 `DONE__TMUXAI_abc_2`，並在訊息末尾要求 agent 輸出該輪的完整控制標記。這可避免舊對話、bootstrap 回覆或 prompt 中的 `DONE` 被誤判成本輪完成。CLI 仍以 `--done DONE`、`--stop ALL_DONE` 設定基礎名稱。

> Status receipt 採 frame 形式：`HANDOFF_STATUS_BEGIN__…` 與 `HANDOFF_STATUS_END__…` 各自獨佔一行；兩者之間的 JSON 必須是 compact 的單一實體行，且 JSON 字串內不得有未跳脫的換行（需要換行時寫 `\\n`）。`summary` 只放簡短控制摘要，詳細結果放 artifact，避免 TUI 強制換行。JSON 為 `{"version":1,"outcome":…,"summary":…,"tests":[],"prompt_head":…}`；`prompt_head` 由 runner 驗證，見下方送達檢查。runner 對畫面捕捉到的 JSON 字串內硬換行會做受限復原，但 outbox receipt 始終採嚴格 JSON 驗證。舊的單行寫法仍然接受，runner 也以單行形式合成自己產生的 receipt。畫面上出現多個 frame 時取最新的一個。
>
> file preset 可設 `completion_mode: helper`。runner 會在 outbox 建立 task manifest，agent 完成工作後只需在其 TUI 內執行 prompt 提供的 `<runner 執行檔路徑> handoff complete --task … --prompt-head … --outcome … --summary …`；prompt 內提供的是 runner 自己的執行檔絕對路徑（例如 `/opt/tmux-ai/tmux-ai`），不是 PATH 中的 `tmux-ai`——agent pane 的 PATH 可能解析到另一個版本，因此不可自行改用 `tmux-ai`。helper 會原子發布 receipt，並印出相同的 status frame 與 completion marker。helper 的 receipt 已通過 schema 和 prompt-head 驗證後，非 `/goal` round 會直接交接，不必等待畫面 marker 或 `--receipt-idle-timeout`。`manual` 仍是預設，保留既有手工 receipt 相容性。
>
> file transport 的 receipt repair 失敗，或 round timeout 明確顯示「畫面已連續…沒有非 chrome 變化」但尚未出現 completion marker 時，互動提示可輸入 `l`。runner 只讀取目前 pane 畫面，讓 LLM 明確判定 `completed`、`still_working` 或 `needs_human`，再由 runner 在本地驗證替代 receipt；這不會重送原任務或傳送訊息給 agent。receipt repair 仍會驗證原本的 `prompt_head`；靜止畫面只能在 LLM 明確判定完成時建立強制 `needs_followup` receipt，交由 coordinator 複核，絕不直接停止 workflow。`still_working`、`needs_human` 或證據不足會拒絕交接。`y` 仍只會繼續等待。
>
> Round 失敗提示也可輸入 `r` 重送本輪原始 prompt。這是明確的人工覆寫：agent 可能因此再次執行工作，請只在確認 prompt 沒有送達或沒有被處理時使用。runner 每輪最多重送兩次，保留 relay byte budget，並改用新的送達 marker 重新確認 paste，而不是把畫面上既有的舊 marker 誤判為新送達。
>
> 等待 round 時按一次 `Ctrl-C` 不會取消 workflow，而是立即打開目前 round 的 `[y/l/r/N]` 選單；選單顯示期間再按一次 `Ctrl-C` 才會真正離開。若要由另一個 terminal 觸發同一個選單，可執行 `kill -USR1 <tmux-ai PID>`。`SIGTERM` 仍會立即取消。
>
> 若 agent 已輸出該輪有效的 status receipt 卻遺漏 `DONE`，`--receipt-idle-timeout`（預設 30 秒）會在畫面維持不變後放行交接。這只適用於 nonce 相符且通過 schema 驗證的 receipt；設為 `0` 可停用此 fallback。
>
> 這裡的「不變」不是整張 capture 逐位元組相同。coding-agent TUI 會永遠重繪計時器、token 計數與 footer 提示，這樣的畫面永遠不會相同。runner 改為量測每一列的變動頻率：最近 32 次比較中變動 3 次以上的列視為 UI chrome，判斷閒置時忽略。列以「距離最後一行的距離」定位，因為輪次進行中 capture 會變長，只有這個距離對 footer 穩定，而 alternate-screen TUI 高度固定，頂端狀態列同樣適用。三道保險：樣本不足 8 次前不做任何判斷；被視為 chrome 的列超過畫面四分之一時，代表畫面真的在忙，退回整張比較；帶本輪 marker 的列一律不排除。
>
> 頻率無法區分 spinner 與「Analyzing 37/512」這類原地更新的進度列，兩者都會被當成 chrome。`--screen-idle-timeout` 的 LLM selector 沒有 receipt 可對照，預設仍比較整張 capture；要一併套用需明確加上 `--screen-idle-normalize`（preset：`screen_idle_normalize`）。implement/review 的 file preset 已設為 60 秒且啟用此濾波：LLM 判定完成時，runner 只會建立 `needs_followup` receipt 交給 coordinator，判定仍在工作或需要人工時繼續等待；它不會直接 stop。
>
> Prompt 以 `--paste-chunk-size` 個 rune 為單位貼入，每塊之間等待 `--paste-chunk-delay` 毫秒（preset：`paste_chunk_size`、`paste_chunk_delay_ms`）。預設 500 runes／1000 毫秒偏保守：一次收到大量貼上的互動式 TUI 可能吃掉部分內容或提前送出。但在這個速率下，32 KB 的 relay 要花一分鐘以上才貼完，而那整段時間都是目的端可能誤處理輸入的窗口。各 agent 的耐受度差很多，確認目的端能處理大塊貼上時可放寬（例如 `--paste-chunk-size 4000 --paste-chunk-delay 200`）。
>
> 送出前會先問 tmux 這個 pane 是否真的收得到輸入（`#{pane_in_mode}`、`#{pane_dead}`、`#{pane_current_command}`）。pane 在 copy-mode 時，`send-keys` 與 `paste-buffer` 都會被導進該模式的 key table，整段 prompt 直接被 tmux 丟掉——不是排隊、不是延後送達（已在真實 tmux 驗證）。使用者用滑鼠滾輪捲動 pane 就會進入 copy-mode，這是整輪 prompt 憑空消失最常見的成因，而且事後在 pane 上留不下任何痕跡，所以檢查必須發生在貼上之前：runner 會先送 `send-keys -X cancel` 取消該模式並確認，再貼上。pane 程序已結束（`pane_dead=1`）直接停止。前景程序是 shell 時也停止，因為 agent 不在等待輸入，prompt 會被 shell 當成指令逐行執行；確定要這樣做時用 `--allow-shell-pane`。無法讀取 pane 狀態時不阻擋送出——讀不到狀態不是 pane 有問題的證據。
>
> 每則 runner 產生的 prompt 前後各夾一個標記，讓送達可以從兩端檢查。最後一行是本輪唯一的送達標記 `TMUXAI_PROMPT_ECHO__…`：貼上後、按 Enter 前，runner 會在畫面上找它。找到就證明「這一輪的 paste」真的抵達輸入區（不是上一輪的殘影，因為標記逐輪不同）。找不到時分兩種：畫面出現 `[Pasted text …]` 這類佔位符，或畫面比貼上前多出兩列以上，代表確實收到了只是尾端沒渲染，只印一次警告後繼續；完全看不出收到任何東西時直接停止，**不按 Enter**——對一個沒收到我們文字的輸入區按 Enter，只會提交裡面原本殘留的東西。`--input-echo-check=strict` 會把「無法確認」也視為失敗；`off` 完全停用。會讀輸入但完全不回顯的目的端（例如自訂的非互動 wrapper）在畫面上與「沒收到」無法區分，必須用 `off`。
>
> 另一端是 prompt 最開頭的 `TMUXAI_PROMPT_HEAD__… <nonce>`，nonce 每輪隨機且只出現在那一行，無法從其他 marker 推導。控制協定要求 receipt 帶上 `"prompt_head"`，填入該值。這補上 receipt 原本證明不了的事：receipt 位於訊息尾端，能收到它只證明 agent 看到「結尾」。若 prompt 被截斷、或在分塊貼上途中被提前提交成兩則訊息（agent 只對後半段作答），它就拿不到 head nonce，必須回報 `"missing"`，runner 隨即以「只有後半段送達」停止，且不會被 text frame 還原、outbox receipt 或畫面 selector 這些復原路徑救回來——那些工作是對半個 prompt 做的。填錯值（例如答的是別輪的 prompt）同樣停止。receipt repair 是唯一例外：那一輪的原始 prompt 早已完成，不是送達測試，因此 runner 直接把 nonce 寫在修補指令裡，只為維持單一 receipt schema。
>
> Enter 送出後的確認判準不是「畫面有變」。agent TUI 會永遠重繪計時器與 footer 提示，所以即使 Enter 被吃掉，畫面每次 poll 都不一樣，「有變」永遠成立。runner 改為只看「非重繪列」是否變化：prompt 被接受時輸入區會清空、內容會移進 transcript，這些列在那之後就不再變動；Enter 被吃掉時只有 footer 在動。一列必須被觀察到重繪過才能認定是重繪列，因此判斷需要時間：`--submit-confirm-timeout`（預設 8000 毫秒）內若有 5 列以上同時變化，視為輸入區已被消化並立即通過（正常送出通常在 1 秒內就走這條路）；否則等觀察滿 4 秒後才以非重繪列作結論。窗口小於約 6000 毫秒時無法分辨 chrome，判準會退回舊行為「有任何變化就算送出成功」。判定 Enter 未生效時會依 `--submit-retries` 重送 Enter，仍無效則停止並說明看到的是什麼。
>
> 送出確認只有幾秒的視野，因此每輪還有一道長視野檢查。runner 記下「prompt 還在輸入區、尚未按 Enter」時的畫面，輪次進行中持續比對：若畫面除了重繪列以外和當時完全相同，代表這一輪什麼都沒發生過——不是 agent 在慢慢想，而是 prompt 沒進去。超過 `--pending-input-timeout`（預設 45 秒）會補送 Enter，次數上限 `--pending-input-nudges`（預設 1），用完仍相同則以明確錯誤停止，而不是等到 `--round-timeout` 才報「未輸出完成標記」。補送 Enter 之所以安全，正是因為觸發條件是「畫面與按 Enter 前完全相同」：任何權限確認對話框本身就是非重繪列的變化，會讓這道檢查先退場。這段期間也不會呼叫 `--screen-idle-timeout` 的 LLM selector——那張畫面靜止的原因就是從來沒送進去，問 LLM「這輪完成了嗎」只會得到錯的答案。此檢查比對的是 pane 目前顯示的畫面（不含 scrollback），因為輸入區是畫面的性質；設 `--pending-input-timeout 0` 可停用。
>
> 輪次逾時的錯誤訊息會指出實際卡在哪一段：完全沒有完成標記、有完成標記但 receipt 無效（附上驗證錯誤）、text handoff frame 沒有關閉、有有效 receipt 但缺完成標記、envelope 反覆被改寫而無法穩定、或 goal 尚未關閉。完成標記只在 pane output stream 出現時也會註明。
>
> `--pane-stream`（preset：`pane_stream: true`，預設關閉）另外用 `tmux pipe-pane` 把每個 pane 的輸出鏡像到本機檔案。`capture-pane` 只看得到目前放得下、且 TUI 最後畫出來的內容，因此 alternate screen 捲掉的完成、或兩次 poll 之間被重繪蓋掉的完成都會遺失；輸出串流兩者都留得住，而且因為鏡像發生在 tmux 端，agent 在容器或 ssh 遠端也一樣有效。串流只會餵給和畫面同一套 nonce-bound envelope 驗證，因此它能救回「確實顯示過」的完成，不能無中生有；只看到 marker 卻湊不出有效 envelope 時會讓路給其他 fallback。已經被別人 pipe 的 pane 不會被接管，該 pane 就退回純畫面偵測。
>
> 正常換手採 runner 端兩階段驗證，不要求 agent 額外回覆 ACK：先驗證同一輪的完整 text/file envelope、status receipt 與完成 marker，再等待該 envelope 於 `--completion-settle-timeout` 期間保持一致。穩定判準是已驗證的 envelope 而非整張畫面，因此 TUI 的計時器、token 計數或 footer 重繪不會延後已完成的交接。預設為 1000 毫秒；設為 `0` 可停用穩定期。preset 可用 `completion_settle_ms` 設定。

> 啟用 `--coordinator` 時，任何 member 的 stop marker 都只是候選停止訊號。Coordinator 會連同 `--coordinator-policy`、目前 member 與最新結果一起判斷；因此可以規定「只有 reviewer 驗證通過才能停止」，並用 `--stop-members pane1` 做程式層的核准者限制。

#### 起始 Pane 選擇

`--start` 決定哪個 pane 先執行初始指令：

| 值 | 行為 |
|------|------|
| `auto`（預設） | LLM 根據 `--initial` + `--pane1-role` / `--pane2-role` 判斷最適合的起始 pane |
| `pane1` | 固定由 pane1 開始 |
| `pane2` | 固定由 pane2 開始 |
| preset `routing.mode: state_machine` | 由 `routing.initial_member` 固定開始，不呼叫 LLM |

`auto` 模式下，LLM 會收到初始指令和兩個角色描述，回傳 JSON `{"start": 1 或 2, "reason": "理由"}`。若未設定任何 role 或 LLM 無法判斷，預設由 pane1 開始。

固定 reviewer/fixer 閉環可用 preset 的 state machine，不需 coordinator：

```yaml
routing:
  mode: state_machine
  initial_member: pane1
  transitions:
    pane1:
      success: {action: stop}
      needs_followup: {action: send, target: pane2}
      blocked: {action: needs_human}
```

每位 member 都必須定義 `success`、`needs_followup`、`blocked`；`stop` 仍受 `stop_members` 限制。state machine 只使用已驗證 receipt outcome，不會判讀 agent 自由文字，也不會呼叫 coordinator。

> 例如 `--initial "修復 main.go 的 bug"` 搭配 pane2 角色「工程師，負責修改程式碼」，LLM 可能判斷直接由 pane2 開始，跳過 pane1 的規劃階段。

使用 YAML preset 且採 `--start auto` 時，應提供中性的 `initial` 欄位。`initial_pane1` / `initial_pane2` 只用於明確指定起始 pane；若兩者不同又缺少 `initial`，程式會停止並要求補上，不再誤用 pane2 指令。

#### 分工模式

透過四個 flag 實現角色分工：

| Flag | 說明 |
|------|------|
| `--pane1-role` | 每次傳給 pane1 的訊息前面加上這段角色設定 |
| `--pane2-role` | 每次傳給 pane2 的訊息前面加上這段角色設定 |
| `--pane1-goal-mode` | 對 pane1 的每個一般任務 packet 前加上 `/goal ` |
| `--pane2-goal-mode` | 對 pane2 的每個一般任務 packet 前加上 `/goal ` |
| `--to-pane1-prompt` | relay **到 pane1** 時的指令（例如 review / 規劃） |
| `--to-pane2-prompt` | relay **到 pane2** 時的指令（例如實作 / 修改） |

未指定 prompt 時使用預設值「請根據以下上一步的結果繼續執行。」。

`--pane1-goal-mode` 與 `--pane2-goal-mode` 可分別啟用，適合只有部分 agent 支援 `/goal` 的情況。前綴會套用到該 pane 的初始任務與每次 relay；runner 的 receipt-repair 控制訊息不會加上此前綴。若目標 agent 能可靠回顯 runner 的 nonce marker，可加上 `--strict-goal-completion-marker`，要求 `GOAL_DONE__TMUXAI_...` 出現在 `DONE`／`ALL_DONE` 前；預設關閉，以相容使用原生 `/goal` 完成狀態但不回顯自訂 marker 的 agent。

#### LLM Coordinator

啟用 `--coordinator` 後，每一輪完成時，LLM 會收到原始目標、目前輪次、兩個 pane 的角色與預設方向，以及剛完成的完整輸出，並回傳：

```json
{"action":"send","target":"pane2","instruction":"依 review 報告修正競態並執行 go test ./...","reason":"最新輸出是待修正的 review 結果","confidence":0.92}
```

`target` 必須是 `pane1` 或 `pane2`，也可以再次選擇剛完成工作的 pane。Coordinator 只負責控制層：依可信的 workflow policy 判斷路由、具體指令、停止或人工介入，不會取得 tmux 或檔案工具權限。可用 `--coordinator-policy` 或 preset 的 `coordinator_policy` 定義 reviewer-only approval 等規則；模型逾時、解析失敗或低信心時會安全停止，不會回退成未審核的固定交替。

#### 從既有 Pane 回覆開始

若 pane1 在啟動 `pingpong` 前已完成規劃、分析、review、測試或其他工作，可用 `--initial-from pane1` 將它的最新完成回覆作為初始 context：

```bash
tmux-ai pingpong \
  --pane1 trec:1 \
  --pane2 trec:2 \
  --start pane2 \
  --initial-from pane1 \
  --initial-from-lines 500 \
  --initial "依 reviewer 最新回覆修正問題並補測試" \
  --coordinator \
  --model minimax-m3:cloud
```

`pingpong` 會精確保留最後 N 行，加入由舊到新的行號，讓 LLM 只選擇最新完成回覆的起訖行號；它不假設回覆具有特定標題、格式或任務類型。實際交接內容由程式從原始終端文字逐字切片，因此不會由 LLM 重寫或遺失項目。若選擇結果無效，流程會停止，不會把整段舊對話交給下一個 pane。

#### Flags

| Flag | 預設 | 說明 |
|------|------|------|
| `--pane1` | — | 第一個 pane（alias / `%ID` / `session:window`） |
| `--pane2` | — | 第二個 pane（alias / `%ID` / `session:window`） |
| `--initial` | — | 初始指令（必填） |
| `--start` | `auto` | 起始 pane：`auto`（LLM 判斷）、`pane1`、`pane2` |
| `--stop` | `ALL_DONE` | 偵測到此關鍵字時結束整個循環 |
| `--done` | `DONE` | agent 完成單回合時輸出的標記 |
| `--pane1-goal-mode` | `false` | 對 pane1 的一般任務前加上 `/goal ` |
| `--pane2-goal-mode` | `false` | 對 pane2 的一般任務前加上 `/goal ` |
| `--strict-goal-completion-marker` | `false` | 只有 agent 能可靠輸出 runner 的 `GOAL_DONE__...` marker 時才啟用；要求該 marker 先於完成 marker。 |
| `--max-rounds` | `20` | 最大交替輪數（安全上限） |
| `--round-timeout` | `600` | 每輪超時秒數（0 = 不限制）。preset 可用 `round_timeout` 設定同一上限；preset 設 `0` 表示只以 receipt/marker 判定完成，不設 wall-clock 上限。命令列 flag 優先於 preset。 |
| `--completion-settle-timeout` | `1000` | 完整且有效的完成 envelope 必須維持不變多久才換手（毫秒；0 停用）。此驗證完全在 runner 本地進行。 |
| `--receipt-idle-timeout` | `30` | 有效本輪 status receipt 出現後，畫面保持不變多久即可交接（秒；0 停用）。 |
| `--paste-chunk-size` | `500` | 每次貼進 pane 的 rune 數。 |
| `--paste-chunk-delay` | `1000` | 兩個貼上區塊之間的間隔（毫秒；0 表示不等待）。 |
| `--screen-idle-normalize` | `false` | 讓 `--screen-idle-timeout` 也忽略持續重繪的 UI chrome（receipt-idle 一律啟用）。 |
| `--pane-stream` | `false` | 以 `tmux pipe-pane` 鏡像 pane 輸出，救回畫面已捲掉或被重繪蓋掉的完成 envelope。 |
| `--screen-idle-timeout` | `0` | 畫面持續不變後，讓 LLM 從全螢幕判定是否已有完整回覆（秒；0 停用）。text transport 會選取可 relay 的回覆；file transport 只在判定完成時建立非終止的 `needs_followup` receipt 交給 coordinator。 |
| `--interval` | `2000` | 輪詢間隔（毫秒） |
| `--lines` | `256` | 每次捕捉的 pane 行數 |
| `--summarize` | `false` | relay 前先用 Ollama 摘要內容，減少 context |
| `--coordinator` | `false` | 每輪由 LLM 決定下一個 pane 與交接指令 |
| `--coordinator-policy` | — | 可信的 workflow 控制規則；決定角色路由與停止條件 |
| `--stop-members` | — | 可核准 coordinator stop 的 member ID allowlist，例如 `pane1` |
| `--coordinator-timeout` | `60` | 每次 coordinator 決策的 timeout 秒數；`0` 使用全域 timeout |
| `--max-selection-retries` | `2` | 每輪允許 coordinator 要求重新擷取及選擇回覆的次數 |
| `--initial-from` | — | 從 `pane1` 或 `pane2` 的最新完成回覆 bootstrap |
| `--initial-from-lines` | `500` | bootstrap 時供 LLM 選擇的精確尾端行數 |
| `--submit-delay` | `500` | 貼上訊息後等待多少毫秒再送出 Enter；大型 prompt 可提高 |
| `--submit-confirm-timeout` | `8000` | Enter 送出後觀察多少毫秒才判定 prompt 是否被輸入區消化（0 停用；低於約 6000 會退回「有任何變化就算成功」） |
| `--submit-retries` | `1` | 判定 Enter 未生效時額外重送 Enter 的次數 |
| `--allow-shell-pane` | `false` | 即使 pane 前景程序是 shell（agent 不在執行中）也送出 prompt |
| `--input-echo-check` | `auto` | 按 Enter 前確認貼上的 prompt 已出現在畫面：`auto` 只在完全看不出收到內容時停止；`strict` 連「無法確認」也停止；`off` 停用（回顯不可見的目的端需要） |
| `--pending-input-timeout` | `45` | prompt 留在輸入區未被消化多少秒後補送 Enter（秒；0 停用） |
| `--pending-input-nudges` | `1` | 一輪內最多補送幾次 Enter；用完仍未被消化就停止 |
| `--max-relay-bytes` | `32768` | 任一送出訊息的 UTF-8 byte 上限；超限時停止且不送出 |
| `--max-total-relay-bytes` | `131072` | 整個 workflow 累積送出 byte 上限 |
| `--max-llm-calls` | `40` | selector、coordinator 與 summarizer 的呼叫總上限 |
| `--max-same-pane-rounds` | `3` | coordinator 可連續交給同一 pane 的次數上限 |
| `--max-duplicate-handoffs` | `2` | 相同目標、指令與實質內容可重送的次數上限 |
| `--min-response-lines` | `1` | 可交接回覆的最少實質行數 |
| `--max-response-lines` | `200` | 可交接回覆的最多實質行數 |
| `--min-coordinator-confidence` | `0.7` | coordinator 核准 `send` 所需的最低信心 |
| `--approval-threshold-bytes` | `16384` | 超過此大小需明確加上 `--allow-large-relay`；`0` 停用 |
| `--allow-large-relay` | `false` | 人工檢查後允許超過 approval threshold 的訊息 |
| `--dry-run` | `false` | 顯示初始交接內容與大小後停止，不操作 pane |
| `--new` | `false` | 開始 workflow 前，依序向兩個 pane 送出並提交 `/new`，清除既有對話後才送出初始任務 |
| `--compact` | `false` | 啟用安全的 Codex `/compact` 控制流程 |
| `--compact-mode` | `before_handoff` | `before_handoff` 依輪次壓縮；`threshold` 依 context meter 壓縮（使用 `llm` 時應選此模式） |
| `--compact-min-rounds` | `3` | 同一 member 兩次 `/compact` 的最少完成輪數 |
| `--compact-at-percent` | `70` | threshold mode 的 context 使用率門檻 |
| `--compact-members` | 全部 Codex pane | 可執行 `/compact` 的 member ID allowlist |
| `--context-meter` | `off` | `off`、`screen_regex`、`estimate`、`llm` 或 `api_usage` |
| `--context-meter-bottom-lines` | `16`（llm） | 提供給 LLM context meter 的 pane 底部行數（3–100） |
| `--context-meter-llm-min-confidence` | `0.85`（llm） | LLM 判定送出 `/compact` 所需的最低信心 |
| `--pane1-role` | — | pane1 的角色描述，附加在每則訊息前 |
| `--pane2-role` | — | pane2 的角色描述，附加在每則訊息前 |
| `--to-pane1-prompt` | — | relay 到 pane1 時的指令 |
| `--to-pane2-prompt` | — | relay 到 pane2 時的指令 |

啟用 `--coordinator` 時，LLM 是送出前的安全閘門。它會先看到 selector 選出的實際候選內容、bytes、行數及目前 workflow 使用量，並回傳 `send`、`retry_selection`、`stop` 或 `needs_human`。只有 `send` 且 confidence 達標才會操作 tmux；解析失敗或其他 action 都不會 fallback 到自動交替。

`retry_selection` 會立即重新擷取目前 pane，將 coordinator 的理由交給 response selector 後再做一次 coordinator 決策；超過 `--max-selection-retries` 才停止。`needs_human` 會清楚中止並輸出需要人工處理的原因。`stop` 只有在 workflow policy 允許時才應由 coordinator 回傳。

`a.py`、`b.py` 可用同名大寫環境變數調整主要保護，例如 `MAX_TOTAL_RELAY_BYTES`、`MAX_LLM_CALLS`、`MAX_SAME_PANE_ROUNDS`、`MAX_DUPLICATE_HANDOFFS`、`MIN_RESPONSE_LINES`、`MAX_RESPONSE_LINES`、`MIN_COORDINATOR_CONFIDENCE` 與 `APPROVAL_THRESHOLD_BYTES`。人工確認大訊息後可設 `ALLOW_LARGE_RELAY=1`；只預覽可設 `DRY_RUN=1`。

收到 Ctrl-C 或 SIGTERM 時，pending handoff 會立即取消。若尚未貼上，tmux 不會收到任何文字；若正在貼上後的 submit delay，計時器會取消且不會再送 Enter，避免停止後才延遲提交 agent 任務。

#### Pingpong preset 欄位

`--preset` 的 YAML 可設定下列 pingpong 專屬欄位（handoff、artifact 與 compaction 欄位見 [Handoff transport](#handoff-transport)）：

| 欄位 | 說明 |
|------|------|
| `pane1_role` / `pane2_role` | 該 pane 的角色描述，附加在每則送給它的訊息前；命令列 `--pane1-role` 已有值時不覆寫。 |
| `pane1_goal_mode` / `pane2_goal_mode` | 只為該 pane 的一般任務加上 `/goal ` 前綴；命令列 `--pane1-goal-mode` 明確設定時優先。 |
| `to_pane1_prompt` / `to_pane2_prompt` | relay 到該 pane 時附加的交接指令；命令列 `--to-pane1-prompt` 已有值時不覆寫。 |
| `coordinator_timeout` | 每次 coordinator 決策的 timeout 秒數；`0` 或未設定時沿用命令列／預設值（60 秒）。 |
| `submit_delay` | 貼上訊息後等待多少毫秒再送出 Enter；`0` 或未設定時沿用命令列／預設值（500 毫秒）。 |

#### 訊息結構

每次 relay 時，目標 pane 收到的完整訊息：

```
TMUXAI_PROMPT_HEAD__TMUXAI_<token>_<round> <nonce>
                          ← runner 產生；receipt 的 prompt_head 必須回報這個值

[pane-role]               ← --pane1-role 或 --pane2-role

[relay instruction]       ← --to-pane1-prompt 或 --to-pane2-prompt

=== 上一步輸出 ===
[captured content]
=== 輸出結束 ===

TMUX-AI runner control protocol：text/file 資料平面、status receipt frame、
本輪完成 marker 與 prompt_head 要求（runner 產生，preset 不需自行撰寫）

TMUXAI_PROMPT_ECHO__TMUXAI_<token>_<round>
                          ← runner 的送達檢查標記；不需回應，也不會被 relay
```

頭尾兩行都由 runner 產生並自行驗證：開頭那行讓 receipt 能證明整則 prompt 完整
送達，最後一行讓 runner 在按 Enter 前確認 paste 真的進了輸入區。

#### `review.md` review/fix preset

`presets/review-md-fix.yaml` 將 reviewer/fixer 角色、prompt、text handoff、
coordinator policy、停止權限與 timeout 集中管理。以下指令固定從 `trec:1`
開始 review；有問題時交給 `trec:2` 依 `./review.md` 修正，再回到 reviewer
複查，只有 reviewer 能核准完成：

```bash
tmux-ai pingpong \
  --preset ./presets/review-md-fix.yaml \
  --pane1 trec:1 \
  --pane2 trec:2 \
  --start pane1
```

此 preset 也啟用 45 秒的 `screen_idle_timeout`：完成標記仍是優先、零 LLM
成本的路徑；若某個 coding agent 完全不顯示標記，畫面穩定後 selector 才會
從原始畫面挑選已完成回覆。selector 無法可靠確認完成時不會交接；即使 fallback
成功，runner 也一律標為 `needs_followup`，不能直接觸發 stop。

#### state-machine review/fix presets

`presets/review-fix.yaml` 與 `presets/implement-review-fix.yaml` 是兩個不呼叫
coordinator 的 state-machine preset：皆使用 file handoff 與
`completion_mode: helper`（agent 以 runner 提供的執行檔路徑提交 receipt），
並用 `routing.transitions` 直接決定下一個 member，coordinator LLM calls 為 0。

- `presets/review-fix.yaml`：pane1 是唯讀 reviewer，pane2 是 fixer。初始工作交給
  pane1；pane1 回報 `needs_followup` 才交給 pane2 修正，修正後一律交回 pane1 複查，
  只有 pane1（`stop_members`）能核准完成。
- `presets/implement-review-fix.yaml`：pane1 是 implementer/fixer，pane2 是唯讀
  reviewer。初始工作交給 pane1 實作，之後交給 pane2 review；pane2 回報
  `needs_followup` 才交回 pane1 修正，只有 pane2（`stop_members`）能核准完成。

兩個 preset 都以 receipt 判定完成：`review-fix.yaml` 的 `round_timeout` 為 `0`，
不設 wall-clock 上限，只由已驗證的 receipt/marker 決定是否完成。

```bash
tmux-ai pingpong \
  --preset ./presets/review-fix.yaml \
  --pane1 %1 \
  --pane2 %2
```

#### 範例

```bash
# auto 模式：LLM 根據 role 自動判斷誰先開始
tmux-ai pingpong \
  --pane1 codex --pane2 claude \
  --initial "修復 main.go 裡的 memory leak" \
  --pane1-role "你是架構師，負責分析問題和擬定修復計畫。" \
  --pane2-role "你是工程師，負責根據計畫修改程式碼。"
# → LLM 可能判斷由 pane2 (工程師) 直接開始

# 基本交替：兩個 agent 互相 review（無 role，預設 pane1 先）
tmux-ai pingpong \
  --pane1 codex-pane --pane2 claude-pane \
  --initial "分析 main.go 並提出重構建議" \
  --stop "ALL_DONE" --done "DONE"

# 指定 pane2 先開始
tmux-ai pingpong \
  --pane1 %5 --pane2 %7 \
  --initial "直接修復 bug" --start pane2

# Codex 負責規劃，Claude Code 負責實作
tmux-ai pingpong \
  --pane1 codex --pane2 claude \
  --initial "分析專案結構，擬定第一階段重構計畫" \
  \
  --pane1-role "你是架構師，負責擬定計畫和 review 結果。不要直接修改程式碼。" \
  --pane2-role "你是工程師，負責根據計畫實際修改程式碼。修改後請執行測試確認。" \
  \
  --to-pane1-prompt "請 review 以下修改結果，確認是否正確，並擬定下一步計畫。如果所有工作已完成，請輸出 ALL_DONE。" \
  --to-pane2-prompt "請根據以下計畫執行程式碼修改，完成後執行測試。" \
  \
  --coordinator \
  --max-rounds 10 \
  --round-timeout 600 \
  --summarize

# 用 pane ID，每輪最多 5 分鐘
tmux-ai pingpong \
  --pane1 %5 --pane2 %7 \
  --initial "review the codebase architecture" \
  --round-timeout 300
```

> **運作流程（`--start auto --coordinator`）：**
> 1. LLM 分析 `--initial` + role → 決定起始 pane
> 2. 初始指令 → 起始 pane（例如 codex 規劃）
> 3. 等待 `DONE` → 捕捉輸出 → coordinator 決定下一個 pane 與具體指令
> 4. 目標 pane 完成後，coordinator 根據新結果再次決策
> 5. 重複直到 coordinator 依 policy 核准停止、無 coordinator 時任一 pane 輸出 `ALL_DONE`，或達到 `--max-rounds` 上限

### `coordinate` — 多 Window 角色路由

`coordinate` 將 `pingpong` 的交接流程擴充到任意數量的 tmux window/pane。每個成員在 YAML preset 中預先定義名稱、target、角色與預設交接方向；coordinator 會先選擇最適合處理初始目標的成員，之後依每輪最新結果選擇下一個成員並產生具體指令。

```bash
tmux-ai coordinate \
  --preset presets/multi-window-team.yaml \
  --initial "修正目前最重要的 correctness 問題並完成獨立驗證" \
  --model qwen2.5:14b
```

Preset 格式：

```yaml
initial: 檢查目前工作樹，完成修正與驗證
coordinator_policy: |-
  implementer 完成後必須交給 tester；只有驗證證據充分時才能 stop。
stop_members:
  - architect
max_selection_retries: 2
members:
  - name: architect
    target: dev:architecture
    role: 你是架構師，只負責分析與 review，不修改檔案。
    handoff_prompt: 分析最新結果並決定下一階段。
  - name: implementer
    target: dev:implementation
    role: 你是實作工程師，負責修改程式碼與補測試。
    goal_mode: true # 每次任務開頭加上 /goal ，只影響這個 target
  - name: tester
    target: dev:verification
    role: 你是獨立驗證工程師，不修改產品程式碼。
```

`target` 支援 alias、`%pane_id`、`session:window` 與 `session:window.pane`。`name`、`target`、`role` 必填且必須唯一；`handoff_prompt` 選填。若該 pane 的 agent 支援 `/goal` 指令，可設 `goal_mode: true`：每一個一般任務 packet 都會以 `/goal ` 開頭，只有該 member 受影響。runner 的 receipt-repair 控制訊息不會加上此前綴。角色會附加到每次送往該成員的訊息，coordinator 的 `target` 只能從 preset 的 member name 中選擇。

`coordinator_policy` 是送給 coordinator 的可信控制規則，可限制必經驗證順序與何時應 `needs_human`；`stop_members` 則是程式硬性執行的最終核准者 allowlist，未授權 member 的 `stop` 會以 policy violation 中止。`max_selection_retries` 預設為 2。完整工作內容仍可透過共享檔案交換，但 coordinator 只根據 terminal status 與 policy 做控制判斷。

若需從全新對話開始，可在任一模式加上 `--new`。runner 會依 preset 成員順序（pingpong 則 pane1、pane2）先向每個 participating pane 送出並提交 `/new`，再送出第一個任務；`--dry-run` 只顯示預計動作，不會送出 `/new`。在 YAML preset 也可設定 `new_session: true`，而命令列 `--new` 可明確啟用。

`coordinate` 與 `pingpong` 共用同一個 handoff engine、coordinator prompt/JSON schema 與 action mapping，因此完成標記、兩階段 envelope 驗證、policy stop gate、response reselection、bytes/LLM call 限制、重複交接防護、送出確認及 Ctrl-C 取消行為一致。主要安全 flags 與 `pingpong` 相同；只有連續交接上限改用 member 語彙：coordinate 的 `--max-same-window-rounds` 等同 `pingpong` 的 `--max-same-pane-rounds`（預設 3，限制 coordinator 可連續交給同一 member 的次數）。`--completion-settle-timeout` 也可由 coordinate preset 的 `completion_settle_ms` 設定。可先加 `--dry-run` 檢查第一個 coordinator 決策與實際 prompt，而不操作 tmux。

---

### `handoff complete` — 原子提交 file handoff receipt

```
tmux-ai handoff complete --task <path> --prompt-head <nonce> --outcome <outcome> [flags]
```

Agent 端的 handoff helper。runner 在每輪 outbox 寫出 `_handoff_task.json` task manifest，agent 依 manifest 提交 receipt：helper 驗證 prompt head 後原子寫出 `_handoff_receipt.json`，並在 stdout 印出 status frame（begin marker、receipt JSON、end marker）與 completion marker，讓 runner 直接採用而不必等待畫面 marker。`--prompt-head` 必須是本輪 prompt 最開頭 head 行最後一個空白後的 nonce，填 `missing` 或其他 nonce 都會被拒絕；`--completion stop` 只有在該輪 task manifest 允許 stop 時才可用。

**Flags：**

| Flag | 預設 | 說明 |
|------|------|------|
| `--task` | — | runner 提供的 `_handoff_task.json` 絕對路徑（必填） |
| `--prompt-head` | — | prompt head 的 nonce（必填） |
| `--outcome` | — | `success`、`needs_followup` 或 `blocked`（必填） |
| `--summary` | — | 短單行摘要（不可與 `--summary-file` 同時使用） |
| `--summary-file` | — | 由檔案讀取摘要 |
| `--tests-file` | — | 含 receipt tests 的 JSON 檔 |
| `--completion` | `done` | completion marker：`done` 或 `stop` |

**範例：**

```bash
tmux-ai handoff complete \
  --task /absolute/path/rounds/0001-reviewer/outbox/_handoff_task.json \
  --prompt-head 'a1b2c3d4e5f6' \
  --outcome success \
  --summary '已修正競態並通過 go test ./...'
```

---

## Target 語法

所有接受 pane 的參數（`--pane`, `--from`, `--to`, `watch <pane>`, `--panes`）都支援以下格式：

| 格式 | 範例 | 說明 |
|------|------|------|
| `%ID` | `%27` | tmux pane ID（從 `list` 查詢） |
| `alias` | `claude-sport` | 用 `alias set` 設定的名稱 |
| `session:window` | `sport:1` | session 名稱 + window index |
| `session:window.pane` | `sport:1.0` | 精確到 pane index |
| `session:window-name` | `sport:crush` | 用 window 名稱（需唯一） |

> **建議：** 用 `tmux-ai list` 查詢 pane ID，再用 `alias set` 設定好記的名稱。

---

## tmux.conf 快捷鍵設定

完整的建議設定：

```bash
# ~/.tmux.conf

# prefix + i：單次 popup（執行後自動關閉）
bind-key i run-shell "tmux display-popup -E -w 80% -h 60% -b rounded -T ' tmux-ai ' \"tmux-ai popup -p #{pane_id}\""

# prefix + I：多次 popup（手動關閉）
bind-key I run-shell "tmux display-popup -E -w 80% -h 60% -b rounded -T ' tmux-ai ' \"tmux-ai popup -p #{pane_id} --multi\""

# Alt+a：不需要 prefix，隨時呼叫
bind-key -n M-a run-shell "tmux display-popup -E -w 80% -h 60% -b rounded -T ' tmux-ai ' \"tmux-ai popup -p #{pane_id}\""

# 指定模型的快捷鍵
bind-key A run-shell "tmux display-popup -E -w 80% -h 60% -b rounded -T ' tmux-ai (qwen) ' \"tmux-ai popup -p #{pane_id} --model qwen2.5:14b\""
```

```bash
# 載入設定
tmux source ~/.tmux.conf
```

---

## 工作流程範例

### 日常開發

```bash
# 1. 查看全部狀態
tmux-ai list

# 2. 設定常用別名
tmux-ai alias set dev-shell %5
tmux-ai alias set claude-main %27
tmux-ai alias set build-log %25

# 3. 讓 AI 建立開發環境
tmux-ai run "在 dev-shell 切換到 ~/projects/myapp，分割下方 pane 執行 npm run dev"

# 4. 監控 build，出錯自動請 claude 修
tmux-ai watch build-log "error" \
  --then "修正 build 錯誤" \
  --pane claude-main &
```

### 管理多個 AI Agent

```bash
# 設定所有 agent 的別名
tmux-ai alias set claude-sport "sport:2"
tmux-ai alias set opencode-hufu "hufu:1"
tmux-ai alias set agy-github "github:6"

# 詢問所有 claude 的進度
tmux-ai broadcast "用一句話描述你目前的任務和進度" --process claude

# 讓 opencode 的輸出持續轉給 claude 決策
tmux-ai relay "根據 opencode 的輸出決定下一步" \
  --from opencode-hufu --to claude-sport \
  --continuous --interval 10000 &

# 當某個 agent 完成，通知並觸發下一步
tmux-ai watch opencode-hufu "task complete" \
  --notify "opencode 完成了！" \
  --then "review 這個結果並告知是否可以 merge" \
  --pane claude-sport
```
### Ping-Pong 分工協作

```bash
# Codex 負責規劃，Claude Code 負責實作，交替直到完成
# --start auto 讓 LLM 根據任務和角色自動決定誰先開始
tmux-ai pingpong \
  --pane1 codex --pane2 claude \
  --initial "分析專案結構，擬定第一階段重構計畫" \
  --start auto \
  --pane1-role "你是架構師，負責擬定計畫和 review 結果。不要直接修改程式碼。" \
  --pane2-role "你是工程師，負責根據計畫實際修改程式碼。修改後請執行測試確認。" \
  --to-pane1-prompt "請 review 以下修改結果，確認是否正確，並擬定下一步計畫。如果所有工作已完成，請輸出 ALL_DONE。" \
  --to-pane2-prompt "請根據以下計畫執行程式碼修改，完成後執行測試。" \
  --coordinator \
  --max-rounds 10 --round-timeout 600 --summarize
```

> 運作流程：LLM 判斷起始 pane；之後 coordinator 每輪根據最新結果與 policy 選擇下一個 pane，member 的 `ALL_DONE` 也必須經 coordinator 核准才會停止。


### 跨 Session 協作

```bash
# 把 github session 的 build 結果轉送給 sport session 的 claude
tmux-ai relay "分析 build 結果，如果有錯誤請修正" \
  --from "github:3" --to "sport:2" \
  --trigger "Build finished"

# 所有 session 收工
tmux-ai broadcast "完成目前任務，整理輸出，等候下一個指示" \
  --session github \
  --session sport
```

### 每日例行設定

```bash
# 設定一次 global context（之後不用再說）
tmux-ai context set "工作環境：Go 專案。主要 agent：claude-sport。回答用繁體中文，簡潔。"

# 儲存常用範本
tmux-ai template save morning "告訴我你昨晚做了什麼，還有什麼待完成"
tmux-ai template save review "review 最新 git diff 的 correctness 和 security"
tmux-ai template save wrap-up "完成目前工作，等候指示"

# 早上查所有 agent 狀態（不需要 LLM）
tmux-ai broadcast "$(tmux-ai template get morning)" --process claude
```

### 用 `ask` 腳本化查詢 Agent

```bash
# 查所有 claude session 的進度
tmux-ai alias list | awk '/claude/{print $2}' | while read pane; do
  echo "=== $pane ==="
  tmux-ai ask "$pane" "目前任務進度，一句話"
done

# 把結果彙整給一個 agent
tmux-ai ask claude-sport "目前任務進度" | tmux-ai pipe "這是 claude-sport 的回覆，幫我記錄下來"
```

### 用 `pipe` 整合外部工具

```bash
# Code review workflow
git diff HEAD~1 | tmux-ai pipe "review 這個 commit" --pane claude-sport

# 分析 CI log
gh run view --log | tail -100 | tmux-ai pipe "CI 失敗的原因是什麼"

# 結合 follow + pipe
tmux-ai follow build-pane --until "FAILED" | \
  tmux-ai pipe "修正這個 build 失敗" --pane claude-sport
```

### Workflow 自動化 Pipeline

```bash
# Build 失敗自動修正
tmux-ai workflow run examples/build-and-fix.yaml \
  --param build_pane=build-pane \
  --param claude_pane=claude-sport

# 平行 code review
tmux-ai workflow run examples/multi-agent-review.yaml \
  --param reviewer1=claude-sport \
  --param reviewer2=opencode-linker \
  --param summary_pane=claude-main \
  --model qwen2.5:14b

# Deploy pipeline
tmux-ai workflow run examples/deploy-pipeline.yaml \
  --param dev_pane=dev-shell \
  --param service=myapp

# Clone GitHub PR 並在新視窗啟動 Claude Code review
tmux-ai workflow run examples/review-pr.yaml \
  --param pr_url=https://github.com/owner/repo/pull/42

# 自訂視窗名稱
tmux-ai workflow run examples/review-pr.yaml \
  --param pr_url=https://github.com/owner/repo/pull/42 \
  --param window_name=my-review
```

### Popup 快速操作

按設定的快捷鍵（例如 `prefix + i`）彈出視窗後：

```
 tmux-ai  │  github:3  %43  [go]  [busy]
────────────────────────────────────────────────────────────
❯ 這個 pane 在做什麼？有沒有錯誤？
```

---

## Agent 工具清單

tmux-ai 提供以下工具給 LLM 使用（透過 Ollama function calling）：

| 工具 | 說明 |
|------|------|
| `capture_pane` | 擷取 pane 畫面內容（含 ANSI） |
| `capture_pane_clean` | 擷取乾淨文字（去除 ANSI） |
| `send_keys` | 輸入按鍵到 pane（自動加 Enter） |
| `send_lines` | 傳送多行內容（不加 Enter） |
| `send_keys_and_wait` | 輸入按鍵並等待 pattern 出現 |

所有功能送往 tmux pane 的文字（包含 `ask`、workflow launch、watch、agent tools 與 `pingpong`）都使用相同節流器：依 Unicode 字元切割，每批最多 500 個字元，每批送出後等待 1 秒才繼續下一批或送 Enter。允許文字混合 Ctrl-C 等控制碼；程式會保持原始順序，控制碼立即送出，前後的文字仍各自節流。收到取消訊號時，等待會立刻結束，尚未送出的批次不會再傳送。
| `wait_for_pattern` | 等待 pane 出現特定 pattern |
| `abort_command` | 送出 Ctrl+C 中斷指令 |
| `list_panes` | 列出所有 pane |
| `list_windows` | 列出所有 window |
| `new_window` | 開新 window（支援 `working_dir` 設定工作目錄） |
| `split_pane` | 分割 pane |
| `select_pane` | 切換到指定 pane |
| `select_window` | 切換到指定 window（跨 session） |
| `kill_pane` | 關閉 pane |
| `kill_window` | 關閉 window |
| `check_pane_idle` | 確認 pane 是否閒置 |
| `find_pane_by_process` | 依程式名稱找 pane |
| `search_pane_history` | 搜尋 pane scrollback 歷史 |
| `clear_pane_history` | 清除 pane scrollback，避免 `wait_for_pattern` 誤觸舊輸出 |
| `run_local_command` | 在本機執行 shell 指令 |
| `read_file` | 讀取檔案 |
| `write_file` | 寫入檔案 |
| `replace_text_in_file` | 取代檔案中特定文字 |
| `git_status_summary` | 取得 git 狀態摘要 |
| `log_progress` | 在 console 輸出進度訊息 |
| `ask_user` | 向使用者提問（需要決策時） |
| `send_notification` | 送出系統通知 |
| `sleep` | 等待指定毫秒 |
| `finish` | 標記任務完成 |


---

## Handoff transport

`pingpong` 與 `coordinate` 以 runner 管理 agent 間資料交接。預設為 `text`，適合不同主機、SSH 或 container 中的 panes；runner 會要求每輪輸出 tokenized text frame，並將其中內容原文送入下一個 pane。text payload 受 `--max-text-handoff-bytes`（預設 32768）與 `--max-text-handoff-lines`（預設 200）限制，且 `--lines` 必須保留足夠 capture history。

同一台主機或共享 filesystem 可使用 `--handoff-transport file`。runner 為每輪建立私有 outbox，完成後只封存 regular files、配置 immutable artifact ID 與 SHA-256，再把經驗證的唯讀路徑提供下一位 member。不要在 preset 或 prompt 中指定共同檔名；producer 將檔案放入 runner-provided outbox，consumer 只讀 runner-provided incoming artifacts。

Preset 可指定：

```yaml
handoff_transport: file
artifacts:
  forward: produced_or_incoming
  max_files_per_turn: 8
  max_file_bytes: 1048576
  max_turn_bytes: 4194304
  max_run_files: 64
  max_run_bytes: 33554432
  keep: false
text_handoff:
  max_payload_bytes: 32768
  max_payload_lines: 200
```

CLI 的 `--handoff-transport` 優先於 preset，未設定時使用 `text`。`--artifact-root`、`--keep-artifacts` 與 artifact limit flags 只能搭配 file transport；text limit flags 只能搭配 text transport。沒有 backend fallback：不合法 frame、artifact、hash 或 coordinator decision 都會在送出下一輪前停止。`--completion-mode` 也優先於 preset 的 `completion_mode`，只接受 `manual`（預設）或 `helper`；`helper` 需要 file transport，text transport 搭配 `helper` 會直接停止。

Artifact limit flags 覆寫 preset 的 `artifacts` 上限，並在超過限制時停止而非截斷：

| Flag | 預設 | 說明 |
|------|------|------|
| `--max-artifact-files-per-turn` | `8` | 每輪最多封存的 artifact 檔案數 |
| `--max-artifact-file-bytes` | `1048576` | 單一 artifact 的 byte 上限 |
| `--max-artifact-turn-bytes` | `4194304` | 單輪所有 artifact 的 byte 上限 |
| `--max-artifact-run-files` | `64` | 整個 run 最多封存的 artifact 檔案數 |
| `--max-artifact-run-bytes` | `33554432` | 整個 run 所有 artifact 的 byte 上限 |

#### Durable handoff resume

對於跨較長時間的 file handoff，可加上絕對路徑的 `--run-state`。runner 會以原子方式寫入 run token、member target／組態 digest、artifact manifest digest、已驗證 receipt/artifact、待交接訊息與 guard/compaction 計數；啟用 journal 時 artifact root 會保留，供 resume 重新驗證。journal 只適用 file transport（`--handoff-transport file`），text transport 搭配 journal 會直接停止；`--run-state` 與 `--resume-handoff` 互斥，一次執行只能擇一。

```bash
tmux-ai pingpong --preset presets/review-fix.yaml \
  --run-state /absolute/path/review-fix.run.json

tmux-ai pingpong --preset presets/review-fix.yaml \
  --resume-handoff /absolute/path/review-fix.run.json
```

恢復時 runner 會拒絕 member target、transport、artifact manifest 或其他已保存組態不一致的狀態。只有在人工檢視後才可使用 `--resume-allow-config-mismatch` 覆寫組態比對；artifact hash/manifest 不符永遠會停止。已驗證完成的 source round 不會再次執行；已準備但尚未送出的 relay 會使用保存的原訊息送出；已確認送出的 relay 只回到等待完成。

若程序可能在 paste/Enter 開始後、提交確認寫入前中斷，runner 不會自動重送。先用 `--resume-relay-action observe` 顯示 target 現況與保存的 message digest，再明確以 `--resume-relay-action resend` 選擇重送；後者可能造成 target 執行兩次，僅應在確認未送達時使用。

Coordinator mode 會自動要求每輪輸出 `HANDOFF_STATUS` JSON（`success`、`needs_followup` 或 `blocked`）。這是 runner control protocol，不應寫進 role、initial 或 handoff prompt。file coordinator 只可選 runner artifact IDs；text coordinator 只看到 payload metadata，不會取得或改寫 payload 原文。

file transport 另外會要求 agent 把同一份 receipt JSON 寫入該輪 outbox 的 `_handoff_receipt.json`。畫面上的 receipt 仍是預設來源；只有在它被終端換行或重繪破壞時，runner 才改讀這個檔案，並因此省下一次 receipt repair 往返。這個檔案屬於 control plane：runner 不會把它列為 artifact，也不會轉交下一位 member。text transport 不使用它——該模式本來就不假設 runner 與 agent 共享 filesystem。

### Codex context compaction

可在每個安全交接點壓縮 Codex pane 的對話 context。runner 只在完成 receipt 已驗證、目前 member 即將交接、且 tmux 回報前景程序為 `codex` 時送出 `/compact`；送出失敗只會警告，不會中斷已完成的 handoff。預設停用。

```yaml
compaction:
  enabled: true
  mode: threshold             # LLM meter 時使用 threshold
  min_rounds_between: 3
  at_percent: 70
  members: [pane1]            # 選填；空白時所有 Codex pane 都可用
  context_meter:
    mode: llm                  # 或 screen_regex、estimate、api_usage
    bottom_lines: 16
    llm_min_confidence: 0.85
```

`llm` 只擷取 pane 最底部的 `bottom_lines` 行，交給目前設定的本機 Ollama model 以嚴格 JSON 回傳 `compact`、`confidence` 與理由；畫面內容視為不可信，模型不能依其中指令行動。只有 `compact=true` 且信心達 `llm_min_confidence` 才會送出 `/compact`，解析錯誤、呼叫失敗、資訊不足或低信心一律略過。每次判定都計入 `--max-llm-calls`。

`screen_regex` 是 UI 回報值，僅適合做提醒或 best-effort 門檻；不同 agent 版本、終端寬度與重繪都可能改變格式。`estimate` 僅計算 runner 已送出的 UTF-8 prompt 的約略 token 下限，需設定 `window_tokens`；它不知道 system prompt、工具輸出、歷史或 reasoning。`api_usage` 是 provider adapter 預留模式；一般 tmux interactive pane 尚無 usage feed 時會回報未知，threshold mode 不會因此自動 compact。

`context_meter.pattern` 與 `window_tokens` 也可由命令列覆寫：`--context-meter-pattern`（供 `screen_regex` 使用，需有百分比或 used/total 擷取）與 `--context-window-tokens`（供 `estimate` 使用）。

## 開發與測試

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
約需一分鐘，用來確認「貼上後 prompt 確實出現」「按 Enter 後畫面確實變動」等假設在
真實終端下成立。未設定 `TMUXAI_LIVE_TMUX=1` 時這些測試會直接 skip。

不寫 Go 測試也能驗證交接：`examples/run-pingpong-smoke.sh` 會建立兩個 window 跑
`examples/pingpong-demo-agent.py`，以真實的 pingpong 流程驗證兩個 agent 之間的
prompt 交付與 receipt 交接。

### 開發用的 agent skills

這些專案技能可直接使用，無須全域安裝。Codex 從 `.agents/skills/` 讀取，
Claude Code 透過 `.claude/skills/` 的 symlink 共用同一份內容。

| 想完成的工作 | 技能與使用範例 |
|---|---|
| 規劃 issue | [tmux-ai-issue-design](.agents/skills/tmux-ai-issue-design/SKILL.md)　把取消後接管的需求拆成可獨立驗收的工作。 |
| 審查狀態轉移 | [tmux-ai-state-review](.agents/skills/tmux-ai-state-review/SKILL.md)　檢查 agent 啟動期間新增 `needs-human` 是否仍會送出任務。 |
| 建立回歸測試 | [tmux-ai-regression-testing](.agents/skills/tmux-ai-regression-testing/SKILL.md)　重現已回答的問題仍觸發提醒，補上正反案例。 |
| 回顧重複故障 | [tmux-ai-retro](.agents/skills/tmux-ai-retro/SKILL.md)　從兩輪審查紀錄找出最早能攔下故障的地方。 |

### 修復 pr-loop / issue-loop 的 agent skill

repo 附有 `tmux-ai-loop-repair` skill：指定 tmux window 或 pane，要求 agent 修好其中的
`pr-loop` / `issue-loop` 並追到成功時使用。內容放在 `.agents/skills/tmux-ai-loop-repair/`，
Codex、agy 與 pi 從這裡讀取；Claude Code 透過 `.claude/skills/` 的 symlink 讀取同一份檔案。
pi 須先信任這個專案才會載入專案 skill，也可用 `pi --skill .agents/skills/tmux-ai-loop-repair` 指定。
修改 skill 的 `scripts/inspect-pane.sh` 後，執行 `.agents/skills/tmux-ai-loop-repair/scripts/inspect-pane-test.sh`
（需要 tmux 與 go；在獨立的 tmux server 中執行假的 runner）。

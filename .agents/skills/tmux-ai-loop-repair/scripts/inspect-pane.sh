#!/usr/bin/env bash
# 蒐集修復 tmux-ai pr-loop / issue-loop 所需的證據。只讀取，不會送出按鍵或修改狀態。
#
# 用法：inspect-pane.sh <tmux-target> [--lines N] [--pr PR-URL]...
#   <tmux-target>  %ID、session:window 或 session:window.pane
#   --lines N      擷取的 scrollback 行數，預設 200
#   --pr PR-URL    列出該 PR 在 runner state 目錄中的紀錄，可重複指定
#                  （URL 取自 `gh pr view N --repo OWNER/REPO --json url -q .url`）
set -euo pipefail

usage() {
	sed -n '2,9p' "$0" | sed 's/^# \{0,1\}//' >&2
	exit 2
}

(($# >= 1)) || usage
target=$1
shift
lines=200
pr_urls=()
while (($#)); do
	case $1 in
	--lines) lines=${2:?}; shift 2 ;;
	--pr) pr_urls+=("${2:?}"); shift 2 ;;
	*) usage ;;
	esac
done

section() { printf '\n== %s ==\n' "$1"; }

# 印出執行檔的建置 commit 與工作樹是否有未提交修改。
build_info() {
	if ! command -v go >/dev/null; then
		echo "  (找不到 go，無法讀取建置資訊)"
		return
	fi
	go version -m "$1" 2>/dev/null | grep -E 'vcs\.(revision|time|modified)' | sed 's/^[[:space:]]*/  /' ||
		echo "  (沒有 vcs 建置資訊)"
}

descendants() {
	local child
	for child in $(pgrep -P "$1" || true); do
		echo "$child"
		descendants "$child"
	done
}

section "pane"
# 對不存在的 target，display-message 仍可能以 0 結束並輸出空值，所以檢查 pane_id。
pane_id=$(tmux display-message -p -t "$target" '#{pane_id}' 2>&1) || pane_id=
if [[ $pane_id != %* ]]; then
	echo "無法讀取 tmux target：$target${pane_id:+（$pane_id）}。若在沙箱中執行，請申請存取 tmux socket 的權限後重跑。" >&2
	exit 1
fi
target=$pane_id
tmux display-message -p -t "$target" \
	'#{pane_id} #{session_name}:#{window_index}.#{pane_index} dead=#{pane_dead} pid=#{pane_pid} cmd=#{pane_current_command} cwd=#{pane_current_path}'
pane_pid=$(tmux display-message -p -t "$target" '#{pane_pid}')
echo "執行者所在 pane：${TMUX_PANE:-（不在 tmux 中）}"
[[ ${TMUX_PANE:-} != "$pane_id" ]] || echo "警告：目標 pane 就是執行者自己。"

section "pane 內的 process"
mapfile -t pids < <(echo "$pane_pid"; descendants "$pane_pid")
ps -o pid=,ppid=,stat=,etime=,args= -p "$(IFS=,; echo "${pids[*]}")" || true

section "pane 內的 tmux-ai runner"
found=0
for pid in "${pids[@]}"; do
	exe=$(readlink "/proc/$pid/exe" 2>/dev/null || true)
	[[ $(basename "${exe% (deleted)}") == tmux-ai ]] || continue
	found=1
	mapfile -d '' argv <"/proc/$pid/cmdline"
	echo "pid $pid"
	printf '  argv: '
	printf '%q ' "${argv[@]}"
	echo
	echo "  cwd: $(readlink "/proc/$pid/cwd")"
	echo "  exe: $exe"
	build_info "/proc/$pid/exe"
	# 只列出影響 repo 判斷與任務恢復的變數，避免印出憑證。
	tr '\0' '\n' <"/proc/$pid/environ" | grep -E '^(GH_REPO|GH_HOST|XDG_STATE_HOME|XDG_CACHE_HOME|XDG_CONFIG_HOME|TMPDIR|TMUX|TMUX_AI_CONFIG|OLLAMA_HOST|OLLAMA_MODEL)=' |
		sed 's/^/  env: /' || true
done
((found)) || echo "(沒有執行中的 tmux-ai；原指令請從下方 scrollback 取得)"

section "這台機器上所有 pr-loop / issue-loop runner"
pgrep -a -f '(^|/)tmux-ai (pr-loop|issue-loop)( |$)' || echo "(無)"

section "PATH 上的 tmux-ai"
if bin=$(command -v tmux-ai); then
	echo "$bin -> $(readlink -f "$bin")"
	build_info "$(readlink -f "$bin")"
else
	echo "(PATH 上沒有 tmux-ai)"
fi

state_root=${XDG_STATE_HOME:-}
[[ $state_root == /* ]] || state_root=$HOME/.local/state
for url in "${pr_urls[@]}"; do
	dir=$state_root/tmux-ai/draft-ready/$(printf '%s' "$url" | sha256sum | cut -d' ' -f1)
	section "runner state：$url"
	if [[ ! -d $dir ]]; then
		echo "(沒有紀錄：$dir)"
		continue
	fi
	echo "$dir"
	ls -la "$dir"
	if [[ -f $dir/active-draft.json ]]; then
		echo "active-draft.json:"
		cat "$dir/active-draft.json"
		echo
		if command -v python3 >/dev/null; then
			task_dir=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("Dir",""))' "$dir/active-draft.json")
			if [[ -n $task_dir ]]; then
				[[ -d $task_dir ]] && echo "任務目錄存在：$task_dir" || echo "任務目錄不存在：$task_dir"
				[[ -e $task_dir/received ]] && echo "已有 received 回執" || echo "尚無 received 回執"
			fi
		fi
	fi
done

section "scrollback（最後 $lines 行）"
tmux capture-pane -p -J -t "$target" -S "-$lines"

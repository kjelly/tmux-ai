#!/usr/bin/env bash
# 蒐集修復 tmux-ai pr-loop / issue-loop 所需的證據。只讀取，不會送出按鍵或修改狀態。
#
# 用法：inspect-pane.sh <tmux-target> [--lines N] [--pr PR-URL]... [--state-root DIR]
#   <tmux-target>     %ID、session:window 或 session:window.pane
#   --lines N         擷取的 scrollback 行數，預設 200
#   --pr PR-URL       列出該 PR 在 runner state 目錄中的紀錄，可重複指定
#                     （URL 取自 `gh pr view N --repo OWNER/REPO --json url -q .url`）
#   --state-root DIR  runner 使用的 state root（runner 的 XDG_STATE_HOME，未設定時為它的
#                     $HOME/.local/state），須為絕對路徑。預設從 pane 中 runner 的環境取得；
#                     pane 中沒有 runner 或無法判斷時，--pr 必須搭配此參數，否則以 3 結束。
#
# 結束碼：0 完成；1 讀不到 tmux target；2 參數錯誤；3 無法判斷 state root；
#         4 看不到所有 process（/proc 的 hidepid、沙箱或不同的 PID namespace、讀不到的 cmdline），
#           此時「沒有 runner」不可信，不要據此重新派工。
#         5 runner state 的路徑無法存取（權限或沙箱），此時「沒有紀錄」不可信。
#         同時發生時依 4、5、3 的順序取第一個。
set -euo pipefail

usage() {
	sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//' >&2
	exit 2
}

# 只供測試替換 /proc，以模擬看不到部分 process 的環境。
proc=${INSPECT_PANE_PROC:-/proc}

(($# >= 1)) || usage
target=$1
shift
lines=200
pr_urls=()
state_root_arg=
while (($#)); do
	case $1 in
	--lines) lines=${2:?}; shift 2 ;;
	--pr) pr_urls+=("${2:?}"); shift 2 ;;
	--state-root) state_root_arg=${2:?}; shift 2 ;;
	*) usage ;;
	esac
done
if [[ -n $state_root_arg && $state_root_arg != /* ]]; then
	echo "--state-root 必須是絕對路徑：$state_root_arg" >&2
	exit 2
fi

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

# 依 tmux-ai 的規則（cmd/pr_draft_ready.go）從 runner 的環境推算 state root：
# 絕對路徑的 XDG_STATE_HOME，否則為 $HOME/.local/state。讀不到環境或沒有 HOME 時回傳 1。
runner_state_root() {
	local entry xdg= home=
	{
		while IFS= read -r -d '' entry; do
			case $entry in
			XDG_STATE_HOME=*) xdg=${entry#*=} ;;
			HOME=*) home=${entry#*=} ;;
			esac
		done <"$proc/$1/environ"
	} 2>/dev/null || return 1
	if [[ $xdg == /* ]]; then
		echo "$xdg"
	elif [[ -n $home ]]; then
		echo "$home/.local/state"
	else
		return 1
	fi
}

# 讀取 pid 的 cmdline 到全域陣列 argv。回傳 0：成功；1：process 已結束；2：process 還在但讀不到。
read_argv() {
	argv=()
	{ mapfile -d '' argv <"$proc/$1/cmdline"; } 2>/dev/null && return 0
	[[ -e $proc/$1 ]] && return 2
	return 1
}

# 判斷 pid 是不是 tmux-ai，是的話印出它的子命令（無子命令時印空字串）。
# 回傳 1：不是 tmux-ai 或已結束；2：讀不到 cmdline 或執行檔，無法確認。
# 子命令可能出現在 root 的全域旗標之後（例如 `tmux-ai --verbose pr-loop 42`），所以依 cobra
# 的規則略過旗標：cmd/root.go 中需要值的全域旗標以 `--flag value` 形式出現時，也略過它的值。
tmux_ai_subcommand() {
	local exe arg i rc
	read_argv "$1" || { rc=$?; return "$rc"; }
	((${#argv[@]})) || return 1 # kernel thread 或 zombie
	exe=$(readlink "$proc/$1/exe" 2>/dev/null) || exe=
	exe=${exe% (deleted)}
	# exe 與 argv[0] 都要看：經由名為 tmux-ai 的 symlink 執行另一個名稱的建置時，只有 argv[0] 是
	# tmux-ai；讀不到 exe（例如其他使用者的 process）時也只能看 argv[0]。兩者都不是 tmux-ai 時
	# （例如修復時建置成其他檔名的執行檔），argv 含 loop 子命令才以 Go build info 確認。
	if [[ ${exe##*/} != tmux-ai && ${argv[0]##*/} != tmux-ai ]]; then
		has_loop_token "${argv[@]:1}" || return 1
		is_tmux_ai_build "$proc/$1/exe" || { rc=$?; return "$rc"; }
	fi
	for ((i = 1; i < ${#argv[@]}; i++)); do
		arg=${argv[i]}
		case $arg in
		--) echo "${argv[i + 1]:-}"; return 0 ;;
		--config | --model | --host | --max-iterations | --timeout) ((i++)) || true ;;
		-*) ;;
		*) echo "$arg"; return 0 ;;
		esac
	done
	echo
}

# 參數中是否有 pr-loop / issue-loop。只用 builtin，掃描整台機器時不會 fork。
has_loop_token() {
	local arg
	for arg; do
		[[ $arg == pr-loop || $arg == issue-loop ]] && return 0
	done
	return 1
}

# 執行檔的 Go build info 的 main module 是否為 tmux-ai（go.mod 的 module path）。
# 回傳 1：不是；2：讀不到執行檔（例如其他使用者的 process），無法確認。
is_tmux_ai_build() {
	{ : <"$1"; } 2>/dev/null || return 2
	if command -v go >/dev/null; then
		# 不用 pipe 到 grep -q：pipefail 下 grep 提早結束可能讓 go 收到 SIGPIPE 而誤判。
		local info
		info=$(go version -m "$1" 2>/dev/null) || return 1
		[[ $info$'\n' == *$'\n\tpath\tgithub.com/llmore/tmux-ai\n'* ]]
	else
		grep -aqE $'path\tgithub\\.com/llmore/tmux-ai$' "$1" 2>/dev/null
	fi
}

# 回傳 0：是 pr-loop / issue-loop runner（argv 留在全域陣列）；1：不是；2：無法確認。
is_loop_runner() {
	local sub rc
	read_argv "$1" || { rc=$?; return "$rc"; }
	has_loop_token "${argv[@]:1}" || return 1
	sub=$(tmux_ai_subcommand "$1") || { rc=$?; return "$rc"; }
	[[ $sub == pr-loop || $sub == issue-loop ]]
}

# 判斷路徑狀態。回傳 0：存在；1：確定不存在；2：無法存取，不能判斷是否存在。
# `[[ -e ]]` 在不存在與沒有權限時都是 false，所以往上找到最近的存在的目錄：
# 它是可搜尋（x）的目錄時，下一層不存在才是真的不存在。
path_state() {
	local path=$1 parent rc
	[[ -e $path ]] && return 0
	parent=${path%/*}
	parent=${parent:-/}
	[[ $parent != "$path" ]] || return 2
	path_state "$parent" && rc=0 || rc=$?
	((rc == 0)) || return "$rc"
	[[ -d $parent && ! -x $parent ]] && return 2
	return 1
}

# 依 4（process 可見性）、5（state 無法存取）、3（無法判斷 state root）的優先順序設定結束碼。
raise_status() {
	local rank
	rank() { case $1 in 4) echo 3 ;; 5) echo 2 ;; 3) echo 1 ;; *) echo 0 ;; esac; }
	(($(rank "$1") > $(rank "$status"))) && status=$1
	return 0
}

# 列出最多 10 個 pid。
pid_list() {
	local more=
	(($# > 10)) && more=" 等 $# 個"
	echo "${*:1:10}$more"
}

# 檢查這個環境是否看得到所有 process，把問題加到 visibility_issues。
check_proc_visibility() {
	local opts gid server_pid comm self_ns server_ns
	# /proc 以 hidepid 掛載時，看不到（或讀不到）其他使用者的 process；root 與 gid= 指定的群組例外。
	opts=$(awk '$2 == "/proc" && $3 == "proc" { o = $4 } END { print o }' "$proc/mounts" 2>/dev/null) || opts=
	if [[ ,$opts, =~ ,hidepid=(1|2|noaccess|invisible), ]] && ((EUID != 0)); then
		gid=
		[[ ,$opts, =~ ,gid=([0-9]+), ]] && gid=${BASH_REMATCH[1]}
		if [[ -z $gid || " $(id -G) " != *" $gid "* ]]; then
			visibility_issues+=("/proc 以 hidepid 掛載（$opts），看不到其他使用者的 process")
		fi
	fi
	# 在沙箱或不同的 PID namespace 中，看不到 tmux server 或 pane 的 process。
	server_pid=$(tmux display-message -p -t "$target" '#{pid}' 2>/dev/null) || server_pid=
	comm=
	[[ -n $server_pid ]] && comm=$(cat "$proc/$server_pid/comm" 2>/dev/null) || true
	if [[ $comm != tmux* ]]; then
		visibility_issues+=("看不到 tmux server process（pid ${server_pid:-?}），可能在沙箱或不同的 PID namespace 中")
	else
		self_ns=$(readlink "$proc/self/ns/pid" 2>/dev/null) || self_ns=
		server_ns=$(readlink "$proc/$server_pid/ns/pid" 2>/dev/null) || server_ns=
		[[ -z $self_ns || -z $server_ns || $self_ns == "$server_ns" ]] ||
			visibility_issues+=("與 tmux server 不在同一個 PID namespace（$self_ns / $server_ns）")
	fi
	[[ -e $proc/$pane_pid ]] ||
		visibility_issues+=("看不到 pane 的 process（pid $pane_pid）")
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
runner_roots=() # pane 中各 runner 的 state root（去除重複）
root_unknown=() # 讀不到 state root 的 runner pid
pane_unknown=() # pane 中無法確認是不是 tmux-ai 的 pid
visibility_issues=()
for pid in "${pids[@]}"; do
	sub=$(tmux_ai_subcommand "$pid") && rc=0 || rc=$?
	if ((rc == 2)); then
		echo "pid $pid：讀不到 cmdline 或執行檔，無法確認是不是 tmux-ai"
		pane_unknown+=("$pid")
		continue
	fi
	((rc == 0)) || continue
	read_argv "$pid" || continue
	found=1
	exe=$(readlink "$proc/$pid/exe" 2>/dev/null || true)
	echo "pid $pid（子命令：${sub:-無}）"
	printf '  argv: '
	printf '%q ' "${argv[@]}"
	echo
	echo "  cwd: $(readlink "$proc/$pid/cwd")"
	echo "  exe: $exe"
	build_info "$proc/$pid/exe"
	# 只列出影響 repo 判斷與任務恢復的變數，避免印出憑證。
	tr '\0' '\n' <"$proc/$pid/environ" | grep -E '^(GH_REPO|GH_HOST|XDG_STATE_HOME|XDG_CACHE_HOME|XDG_CONFIG_HOME|TMPDIR|TMUX|TMUX_AI_CONFIG|OLLAMA_HOST|OLLAMA_MODEL)=' |
		sed 's/^/  env: /' || true
	# 只有 pr-loop / issue-loop 會寫 draft-ready state，其他 tmux-ai 指令不參與 state root 判斷。
	[[ $sub == pr-loop || $sub == issue-loop ]] || continue
	if root=$(runner_state_root "$pid"); then
		echo "  state root: $root"
		[[ " ${runner_roots[*]} " == *" $root "* ]] || runner_roots+=("$root")
	else
		echo "  state root: (無法從環境判斷)"
		root_unknown+=("$pid")
	fi
done
((found)) || echo "(沒有執行中的 tmux-ai；原指令請從下方 scrollback 取得)"
((${#pane_unknown[@]} == 0)) ||
	visibility_issues+=("pane 中有無法確認的 process：pid $(pid_list "${pane_unknown[@]}")")

section "這台機器上所有 pr-loop / issue-loop runner"
# 不用 pgrep 比對指令字串：全域旗標可能出現在子命令前，旗標的值也可能剛好是 pr-loop。
# 讀不到的 process 不能當成「不是 runner」略過，要記下來回報可見性不完整。
any=0
unknown=()
for dir in "$proc"/[0-9]*; do
	pid=${dir##*/}
	is_loop_runner "$pid" && rc=0 || rc=$?
	if ((rc == 2)); then
		unknown+=("$pid")
		continue
	fi
	((rc == 0)) || continue
	any=1
	printf '%s ' "$pid"
	printf '%q ' "${argv[@]}"
	echo
done
((any)) || echo "(無)"
((${#unknown[@]} == 0)) ||
	visibility_issues+=("讀不到 cmdline 或執行檔、無法確認是不是 runner 的 process：pid $(pid_list "${unknown[@]}")")

section "process 可見性"
check_proc_visibility
status=0
if ((${#visibility_issues[@]})); then
	printf '不完整：%s\n' "${visibility_issues[@]}"
	echo "上面的 runner 列表可能有遺漏，不能據此判斷沒有 runner 或重新派工。" \
		"請在看得到所有 process 的環境重跑（不在沙箱中、/proc 未以 hidepid 限制，或申請對應權限）。"
	raise_status 4
else
	echo "完整"
fi

section "PATH 上的 tmux-ai"
if bin=$(command -v tmux-ai); then
	echo "$bin -> $(readlink -f "$bin")"
	build_info "$(readlink -f "$bin")"
else
	echo "(PATH 上沒有 tmux-ai)"
fi

# state 目錄屬於目標 runner，不能用執行這個 script 的環境推算：兩者的 XDG_STATE_HOME 或
# HOME 可能不同，用錯 root 會誤報「沒有紀錄」。
state_root=
state_root_error=
if [[ -n $state_root_arg ]]; then
	state_root=$state_root_arg
	state_root_source="--state-root"
	for root in "${runner_roots[@]}"; do
		[[ $root == "$state_root" ]] ||
			echo "警告：--state-root $state_root 與 pane 中 runner 的 state root $root 不同。" >&2
	done
elif ((${#pane_unknown[@]})); then
	state_root_error="pane 中有無法確認的 process（pid $(pid_list "${pane_unknown[@]}")）"
elif ((${#runner_roots[@]} == 1 && ${#root_unknown[@]} == 0)); then
	state_root=${runner_roots[0]}
	state_root_source="pane 中 runner 的環境"
elif ((${#runner_roots[@]} > 1)); then
	state_root_error="pane 中的 runner 使用不同的 state root（${runner_roots[*]}）"
elif ((${#root_unknown[@]})); then
	state_root_error="讀不到 runner（pid ${root_unknown[*]}）的環境"
else
	state_root_error="pane 中沒有執行中的 pr-loop / issue-loop runner"
fi
# 無法存取不等於沒有紀錄：回報並以 5 結束，不要讓呼叫者據此重新派工。
inaccessible() {
	echo "無法存取 $1（權限或沙箱限制），不能判斷 runner 是否有紀錄。" \
		"請以 runner 的使用者、在沙箱外或申請讀取權限後重跑。" >&2
	raise_status 5
}

for url in "${pr_urls[@]}"; do
	section "runner state：$url"
	if [[ -z $state_root ]]; then
		echo "無法判斷 runner 的 state root：$state_root_error。" \
			"請從原指令的環境變數前綴或啟動它的 shell 確認 runner 的 XDG_STATE_HOME / HOME，" \
			"再以 --state-root 指定；不要用自己的環境代替。" >&2
		raise_status 3
		continue
	fi
	echo "state root：$state_root（來源：$state_root_source）"
	dir=$state_root/tmux-ai/draft-ready/$(printf '%s' "$url" | sha256sum | cut -d' ' -f1)
	path_state "$dir" && rc=0 || rc=$?
	if ((rc == 1)); then
		echo "(沒有紀錄：$dir)"
		continue
	fi
	if ((rc == 2)) || ! listing=$(ls -la "$dir" 2>&1) || [[ ! -x $dir ]]; then
		inaccessible "$dir"
		continue
	fi
	echo "$dir"
	printf '%s\n' "$listing"
	file=$dir/active-draft.json
	path_state "$file" && rc=0 || rc=$?
	((rc == 1)) && continue
	if ((rc == 2)) || ! active=$(cat "$file" 2>/dev/null); then
		inaccessible "$file"
		continue
	fi
	echo "active-draft.json:"
	printf '%s\n' "$active"
	if ! command -v python3 >/dev/null; then
		echo "(找不到 python3，無法讀取任務目錄；請自行確認 active-draft.json 的 Dir 與其中的 received)"
		continue
	fi
	if ! task_dir=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("Dir",""))' "$file" 2>&1); then
		echo "無法解析 active-draft.json：$task_dir" >&2
		raise_status 5
		continue
	fi
	[[ -n $task_dir ]] || continue
	path_state "$task_dir" && rc=0 || rc=$?
	case $rc in
	0) echo "任務目錄存在：$task_dir" ;;
	1) echo "任務目錄不存在：$task_dir"; continue ;;
	*) inaccessible "$task_dir"; continue ;;
	esac
	path_state "$task_dir/received" && rc=0 || rc=$?
	case $rc in
	0) echo "已有 received 回執" ;;
	1) echo "尚無 received 回執" ;;
	*) inaccessible "$task_dir/received" ;;
	esac
done

section "scrollback（最後 $lines 行）"
tmux capture-pane -p -J -t "$target" -S "-$lines"
exit "$status"

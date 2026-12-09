#!/usr/bin/env bash
# inspect-pane.sh 的回歸測試：runner 與執行者的 state root 不同時，必須讀 runner 的紀錄；
# 全域旗標出現在子命令前時，仍要認出 pr-loop / issue-loop runner；看不到所有 process 時要以 4 結束；
# runner state 無法存取時要以 5 結束，不能報成沒有紀錄。
# 在獨立的 tmux server 中執行假的 tmux-ai runner，不會碰到使用者的 tmux 或 state 目錄。
# 需要 tmux 與 go。用法：inspect-pane-test.sh
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
inspect=$here/inspect-pane.sh
work=$(mktemp -d)
sock=$work/tmux.sock
cleanup() {
	tmux -S "$sock" kill-server 2>/dev/null || true
	chmod -R u+rwx "$work" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT

# 只讓被測 script 連到這個測試用的 tmux server。
mkdir -p "$work/path" "$work/fake"
cat >"$work/path/tmux" <<EOF
#!/bin/sh
exec $(command -v tmux) -S '$sock' "\$@"
EOF
chmod +x "$work/path/tmux"

# 假 runner 的 module path 與 tmux-ai 相同，script 才能從 Go build info 認出改名過的建置；
# other 是 module path 不同、參數卻含 pr-loop 的其他程式。
mkdir -p "$work/other"
for dir in fake other; do
	cat >"$work/$dir/main.go" <<'EOF'
package main

import "time"

func main() { time.Sleep(time.Hour) }
EOF
done
# fixture 與外層環境隔離：mktemp 的目錄可能位在讀不到的 git repo 中（VCS stamping 會失敗），
# 也可能沒有可寫的 Go build cache（例如沙箱）。
gocache=$(go env GOCACHE 2>/dev/null) || gocache=
if [[ -z $gocache ]] || ! mkdir -p "$gocache" 2>/dev/null || [[ ! -w $gocache ]]; then
	gocache=$work/gocache
fi
if ! (
	cd "$work/fake" &&
		export GOFLAGS=-buildvcs=false GOWORK=off GOTOOLCHAIN=local GO111MODULE=on GOCACHE="$gocache" &&
		go mod init github.com/llmore/tmux-ai >/dev/null 2>&1 &&
		go build -o "$work/tmux-ai" . &&
		cd "$work/other" &&
		go mod init example.com/other >/dev/null 2>&1 &&
		go build -o "$work/other-tool" .
); then
	echo "FAIL 無法建置假的 tmux-ai fixture（見上方 go 的錯誤）" >&2
	exit 1
fi

# 改名過的建置，以及經由名為 tmux-ai 的 symlink 執行的另一個名稱的建置。
mkdir -p "$work/real" "$work/link"
cp "$work/tmux-ai" "$work/tmux-ai-fix"
cp "$work/tmux-ai" "$work/real/tmux-ai-dev"
ln -s "$work/real/tmux-ai-dev" "$work/link/tmux-ai"

# PATH 中沒有 go 時，script 改以讀取執行檔內容判斷 build info。
nogo_path=
n=0
IFS=: read -ra path_dirs <<<"$PATH"
for dir in "${path_dirs[@]}"; do
	if [[ -x $dir/go ]]; then
		shadow=$work/nogo/$((n++))
		mkdir -p "$shadow"
		for f in "$dir"/*; do
			[[ ${f##*/} == go ]] || ln -s "$f" "$shadow/"
		done
		dir=$shadow
	fi
	nogo_path+=${nogo_path:+:}$dir
done

url=https://github.com/example/repo/pull/7
key=$(printf '%s' "$url" | sha256sum | cut -d' ' -f1)
make_record() { # $1 = state root
	mkdir -p "$1/tmux-ai/draft-ready/$key"
	printf '{"Dir":""}\n' >"$1/tmux-ai/draft-ready/$key/active-draft.json"
}

runner_root=$work/runner-state # runner 的 XDG_STATE_HOME
runner_home=$work/runner-home  # runner 的 HOME（XDG_STATE_HOME 未設定時使用）
caller_root=$work/caller-state # 執行 inspect-pane.sh 的 agent 的 XDG_STATE_HOME
make_record "$runner_root"
make_record "$runner_home/.local/state"
mkdir -p "$caller_root"

# window 0、1、4 是 runner，子命令前都有全域旗標；window 3 的 pr-loop 只是 --model 的值，不是 runner。
tmux -S "$sock" -f /dev/null new-session -d -s t -x 200 -y 50 \
	"env -i HOME=$work XDG_STATE_HOME=$runner_root $work/tmux-ai --verbose pr-loop 42"
tmux -S "$sock" new-window -t t: "env -i HOME=$runner_home XDG_STATE_HOME=relative $work/tmux-ai --model m --timeout 9 pr-loop 7"
tmux -S "$sock" new-window -t t: "env -i HOME=$work sleep 3600"
tmux -S "$sock" new-window -t t: "env -i HOME=$work XDG_STATE_HOME=$runner_root $work/tmux-ai --model pr-loop run hi"
tmux -S "$sock" new-window -t t: "env -i HOME=$work XDG_STATE_HOME=$runner_root $work/tmux-ai --config=/dev/null issue-loop --label x"
# window 5：經由 symlink 執行；window 6：改名過的建置；window 7：不是 tmux-ai 的程式。
tmux -S "$sock" new-window -t t: "env -i HOME=$work XDG_STATE_HOME=$runner_root $work/link/tmux-ai pr-loop 51"
tmux -S "$sock" new-window -t t: "env -i HOME=$work XDG_STATE_HOME=$runner_root $work/tmux-ai-fix --verbose pr-loop 61"
tmux -S "$sock" new-window -t t: "env -i HOME=$work XDG_STATE_HOME=$runner_root $work/other-tool pr-loop 71"
for _ in $(seq 50); do
	(($(pgrep -fc "^$work/" || true) == 7)) && break
	sleep 0.1
done

fail=0
passed=0
failed=0
# 執行 inspect-pane.sh，檢查結束碼與輸出。$1 = 名稱，$2 = 預期結束碼，$3 = 輸出須含的字串，其餘為參數。
check() {
	local name=$1 want=$2 needle=$3 out got=0
	shift 3
	local absent=${absent:-} path=${check_path:-$PATH}
	out=$(env -u TMUX_PANE ${check_proc:+"INSPECT_PANE_PROC=$check_proc"} PATH="$work/path:$path" HOME="$work/caller-home" XDG_STATE_HOME="$caller_root" \
		"$inspect" "$@" 2>&1) || got=$?
	if ((got != want)) || [[ $out != *"$needle"* ]] || { [[ -n $absent ]] && [[ $out == *"$absent"* ]]; }; then
		echo "FAIL $name：結束碼 $got（預期 $want），輸出應包含「$needle」${absent:+、不應包含「$absent」}" >&2
		printf '%s\n' "$out" | sed 's/^/    /' >&2
		fail=1
		((++failed))
	else
		echo "ok   $name"
		((++passed))
	fi
}

check "runner 的 XDG_STATE_HOME 與執行者不同" 0 "state root：$runner_root（來源：pane 中 runner 的環境）" t:0 --pr "$url"
check "不使用執行者的 state root" 0 "active-draft.json:" t:0 --pr "$url"
check "runner 的 XDG_STATE_HOME 非絕對路徑時用它的 HOME" 0 "state root：$runner_home/.local/state" t:1 --pr "$url"
check "pane 中沒有 runner 時要求 --state-root" 3 "請從原指令的環境變數前綴" t:2 --pr "$url"
check "沒有 runner 時使用 --state-root" 0 "active-draft.json:" t:2 --pr "$url" --state-root "$runner_root"
check "--state-root 與 runner 不同時警告" 0 "與 pane 中 runner 的 state root $runner_root 不同" t:0 --pr "$url" --state-root "$caller_root"
check "--state-root 必須是絕對路徑" 2 "必須是絕對路徑" t:0 --pr "$url" --state-root relative
check "不指定 --pr 時不需要 state root" 0 "scrollback" t:2
check "全域旗標在 pr-loop 前的 pane runner" 0 "子命令：pr-loop" t:0
check "全域旗標在 issue-loop 前的 pane runner" 0 "子命令：issue-loop" t:4 --pr "$url"
check "列出全域旗標在子命令前的 pr-loop runner" 0 "$work/tmux-ai --verbose pr-loop 42" t:2
check "列出帶值全域旗標的 pr-loop runner" 0 "$work/tmux-ai --model m --timeout 9 pr-loop 7" t:2
check "列出 --flag=value 後的 issue-loop runner" 0 "$work/tmux-ai --config=/dev/null issue-loop --label x" t:2
absent="$work/tmux-ai --model pr-loop run hi" check "旗標的值是 pr-loop 時不算 runner" 0 "這台機器上所有" t:2
check "非 loop 的 tmux-ai 不提供 state root" 3 "pane 中沒有執行中的 pr-loop / issue-loop runner" t:3 --pr "$url"
check "列出經由 tmux-ai symlink 執行的其他名稱建置" 0 "$work/link/tmux-ai pr-loop 51" t:2
check "pane 中經由 symlink 執行的 runner" 0 "子命令：pr-loop" t:5
check "列出改名過的 tmux-ai 建置" 0 "$work/tmux-ai-fix --verbose pr-loop 61" t:2
check "改名過的建置提供 state root" 0 "state root：$runner_root（來源：pane 中 runner 的環境）" t:6 --pr "$url"
absent="$work/other-tool pr-loop 71" check "其他程式的 pr-loop 參數不算 runner" 0 "這台機器上所有" t:2
check "其他程式不提供 state root" 3 "pane 中沒有執行中的 pr-loop / issue-loop runner" t:7 --pr "$url"
check_path=$nogo_path check "沒有 go 時列出改名過的建置" 0 "$work/tmux-ai-fix --verbose pr-loop 61" t:2
check_path=$nogo_path absent="$work/other-tool pr-loop 71" check "沒有 go 時其他程式不算 runner" 0 "這台機器上所有" t:2

# 以 INSPECT_PANE_PROC 換成指向真實 /proc 的目錄，再移除或遮住部分項目，模擬看不到部分 process 的環境。
make_proc() { # $1 = 目錄
	local p
	mkdir -p "$1"
	for p in /proc/[0-9]*; do
		ln -s "$p" "$1/"
	done
	ln -s /proc/self "$1/self"
	cat /proc/mounts >"$1/mounts"
}
mask() { # $1 = proc 目錄，$2 = pid，$3 = 讀不到的項目（cmdline 或 exe）；process 仍在
	local f
	rm "$1/$2"
	mkdir "$1/$2"
	for f in cmdline exe environ cwd comm ns; do
		[[ $f == "$3" ]] || ln -s "/proc/$2/$f" "$1/$2/$f"
	done
	: >"$1/$2/$3"
	chmod 000 "$1/$2/$3"
}
pid_of() { pgrep -fx "$1" | head -1; }
r0=$(pid_of "$work/tmux-ai --verbose pr-loop 42")
r6=$(pid_of "$work/tmux-ai-fix --verbose pr-loop 61")
server=$(tmux -S "$sock" display-message -p -t t:0 '#{pid}')
sleeper=$(tmux -S "$sock" display-message -p -t t:2 '#{pane_pid}')

make_proc "$work/proc-full"
check_proc=$work/proc-full check "proc 完整時可見性完整" 0 $'== process 可見性 ==\n完整' t:2

make_proc "$work/proc-hidepid"
sed -i -E 's#^(proc /proc proc [^ ]*)#\1,hidepid=invisible#' "$work/proc-hidepid/mounts"
check_proc=$work/proc-hidepid check "hidepid 掛載時以 4 結束" 4 "/proc 以 hidepid 掛載" t:2

make_proc "$work/proc-hidepid-gid"
sed -i -E "s#^(proc /proc proc [^ ]*)#\\1,hidepid=invisible,gid=$(id -g)#" "$work/proc-hidepid-gid/mounts"
check_proc=$work/proc-hidepid-gid check "hidepid 的 gid 例外群組包含執行者時可見性完整" 0 $'== process 可見性 ==\n完整' t:2

make_proc "$work/proc-no-server"
rm "$work/proc-no-server/$server"
check_proc=$work/proc-no-server check "看不到 tmux server 時以 4 結束" 4 "看不到 tmux server process（pid $server）" t:2

make_proc "$work/proc-no-pane"
rm "$work/proc-no-pane/$sleeper"
check_proc=$work/proc-no-pane check "看不到 pane 的 process 時以 4 結束" 4 "看不到 pane 的 process（pid $sleeper）" t:2

if ((EUID == 0)); then
	echo "skip 讀不到 cmdline / 執行檔的案例：root 不受檔案權限限制"
else
	make_proc "$work/proc-cmdline"
	mask "$work/proc-cmdline" "$r0" cmdline
	check_proc=$work/proc-cmdline check "讀不到 runner 的 cmdline 時以 4 結束" 4 "無法確認是不是 runner 的 process：pid $r0" t:2
	check_proc=$work/proc-cmdline check "pane 中讀不到 cmdline 時不推算 state root" 4 "pane 中有無法確認的 process（pid $r0）" t:0 --pr "$url"

	make_proc "$work/proc-exe"
	mask "$work/proc-exe" "$r6" exe
	check_proc=$work/proc-exe absent="$r6 $work/tmux-ai-fix" check "讀不到改名建置的執行檔時以 4 結束" 4 "無法確認是不是 runner 的 process：pid $r6" t:2
fi

# runner state：不存在與無法存取要分開。各案例用獨立的 state root，pane 中沒有 runner（t:2）。
state_case() { # $1 = 名稱；印出 state root，並建立含 active-draft.json 的紀錄，Dir 為 $2
	local root=$work/state-$1 rec
	rec=$root/tmux-ai/draft-ready/$key
	mkdir -p "$rec"
	printf '{"Dir":"%s"}\n' "$2" >"$rec/active-draft.json"
	echo "$root"
}
root=$(state_case ok "$work/task-ok")
mkdir -p "$work/task-ok"
: >"$work/task-ok/received"
check "紀錄與回執都可讀" 0 "已有 received 回執" t:2 --pr "$url" --state-root "$root"
check "真的沒有紀錄時以 0 結束" 0 "(沒有紀錄：$root/tmux-ai/draft-ready/" t:2 --pr "$url/other" --state-root "$root"
root=$(state_case missing-task "$work/task-missing")
check "任務目錄真的不存在" 0 "任務目錄不存在：$work/task-missing" t:2 --pr "$url" --state-root "$root"

if ((EUID == 0)); then
	echo "skip state 無法存取的案例：root 不受檔案權限限制"
else
	root=$(state_case locked-root "")
	chmod 000 "$root/tmux-ai/draft-ready"
	absent="沒有紀錄" check "draft-ready 目錄無法存取時以 5 結束" 5 "無法存取 $root/tmux-ai/draft-ready/$key" t:2 --pr "$url" --state-root "$root"

	root=$(state_case locked-record "")
	chmod 000 "$root/tmux-ai/draft-ready/$key"
	absent="沒有紀錄" check "紀錄目錄無法讀取時以 5 結束" 5 "無法存取 $root/tmux-ai/draft-ready/$key" t:2 --pr "$url" --state-root "$root"

	root=$(state_case locked-active "")
	chmod 000 "$root/tmux-ai/draft-ready/$key/active-draft.json"
	check "active-draft.json 無法讀取時以 5 結束" 5 "無法存取 $root/tmux-ai/draft-ready/$key/active-draft.json" t:2 --pr "$url" --state-root "$root"

	mkdir -p "$work/locked/task"
	chmod 000 "$work/locked"
	root=$(state_case locked-task "$work/locked/task")
	absent="任務目錄不存在" check "任務目錄無法存取時以 5 結束" 5 "無法存取 $work/locked/task" t:2 --pr "$url" --state-root "$root"

	check_proc=$work/proc-hidepid check "可見性與 state 都有問題時以 4 結束" 4 "無法存取 $work/locked/task" t:2 --pr "$url" --state-root "$root"
fi

echo "結果：$passed 項通過，$failed 項失敗"
exit "$fail"

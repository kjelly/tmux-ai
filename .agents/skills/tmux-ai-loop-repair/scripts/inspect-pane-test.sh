#!/usr/bin/env bash
# inspect-pane.sh 的回歸測試：runner 與執行者的 state root 不同時，必須讀 runner 的紀錄；
# 全域旗標出現在子命令前時，仍要認出 pr-loop / issue-loop runner。
# 在獨立的 tmux server 中執行假的 tmux-ai runner，不會碰到使用者的 tmux 或 state 目錄。
# 需要 tmux 與 go。用法：inspect-pane-test.sh
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
inspect=$here/inspect-pane.sh
work=$(mktemp -d)
sock=$work/tmux.sock
cleanup() {
	tmux -S "$sock" kill-server 2>/dev/null || true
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

# 執行檔名稱必須是 tmux-ai，script 才會認出 runner。
cat >"$work/fake/main.go" <<'EOF'
package main

import "time"

func main() { time.Sleep(time.Hour) }
EOF
# fixture 與外層環境隔離：mktemp 的目錄可能位在讀不到的 git repo 中（VCS stamping 會失敗），
# 也可能沒有可寫的 Go build cache（例如沙箱）。
gocache=$(go env GOCACHE 2>/dev/null) || gocache=
if [[ -z $gocache ]] || ! mkdir -p "$gocache" 2>/dev/null || [[ ! -w $gocache ]]; then
	gocache=$work/gocache
fi
if ! (
	cd "$work/fake" &&
		export GOFLAGS=-buildvcs=false GOWORK=off GOTOOLCHAIN=local GO111MODULE=on GOCACHE="$gocache" &&
		go mod init fake >/dev/null 2>&1 &&
		go build -o "$work/tmux-ai" .
); then
	echo "FAIL 無法建置假的 tmux-ai fixture（見上方 go 的錯誤）" >&2
	exit 1
fi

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
for _ in $(seq 50); do
	(($(pgrep -fc "^$work/tmux-ai " || true) == 4)) && break
	sleep 0.1
done

fail=0
passed=0
failed=0
# 執行 inspect-pane.sh，檢查結束碼與輸出。$1 = 名稱，$2 = 預期結束碼，$3 = 輸出須含的字串，其餘為參數。
check() {
	local name=$1 want=$2 needle=$3 out got=0
	shift 3
	local absent=${absent:-}
	out=$(env -u TMUX_PANE PATH="$work/path:$PATH" HOME="$work/caller-home" XDG_STATE_HOME="$caller_root" \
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

echo "結果：$passed 項通過，$failed 項失敗"
exit "$fail"

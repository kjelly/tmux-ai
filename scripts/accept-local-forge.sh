#!/usr/bin/env bash
# Run from a checkout with Go's toolchain and modules already cached.
set -euo pipefail
cd "$(dirname "$0")/.."
mode=${1:---all}
case "$mode" in
  --all|--smoke|--no-tmux) ;;
  *) echo "usage: bash $0 [--all|--smoke|--no-tmux]" >&2; exit 2 ;;
esac

git rev-parse HEAD
git --version
go version
if [[ "$mode" != --no-tmux ]]; then
  python3 --version
  version=$(tmux -V)
  echo "$version"
  if [[ ! "$version" =~ ^tmux\ ([0-9]+)\.([0-9]+)([a-z]?)$ ]] ||
     (( BASH_REMATCH[1] < 3 || (BASH_REMATCH[1] == 3 && BASH_REMATCH[2] < 6) )) ||
     [[ "$version" == "tmux 3.6" ]]; then
    echo 'Requires a released tmux >= 3.6a' >&2
    exit 1
  fi
fi

scratch=$(mktemp -d /tmp/lf.XXXXXXXX)
trap 'rm -rf -- "$scratch"' EXIT
unset TMUX TMUX_PANE GH_TOKEN GH_ENTERPRISE_TOKEN GITHUB_TOKEN GITHUB_ENTERPRISE_TOKEN
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_ALLOW_PROTOCOL=file
export GOPROXY=off GOTOOLCHAIN=local
GOPATH=$(go env GOPATH)
GOCACHE=$(go env GOCACHE)
GOMODCACHE=$(go env GOMODCACHE)
export GOPATH GOCACHE GOMODCACHE
unset XDG_STATE_HOME XDG_CONFIG_HOME XDG_CACHE_HOME
export HOME="$scratch/home" TMPDIR="$scratch" TMUX_TMPDIR="$scratch"
mkdir -p "$HOME"
unset TMUXAI_LIVE_TMUX TMUX_AI_LIVE_AGENTS
if [[ "$mode" != --smoke ]]; then
  echo 'A10: formatting, vet, build, full GitHub and local regressions'
  files=$(gofmt -l .)
  if [[ -n "$files" ]]; then echo "$files" >&2; exit 1; fi
  go vet ./...
  go build -o /dev/null .
  go test -count=1 ./...
  go test -race -count=1 ./...
fi

cat >"$scratch/gh" <<'SH'
#!/bin/sh
touch "$TMPDIR/gh-called"
exit 99
SH
chmod 700 "$scratch/gh"
export PATH="$scratch:$PATH"
echo 'A1–A9: storage, recovery, publication, checks, claims, both loop entries'
go test -count=1 -v ./internal/localforge
go test -count=1 -v ./cmd -run '^Test(Local|Forge)'
if [[ "$mode" == --no-tmux ]]; then
  echo 'INCOMPLETE: live tmux delivery omitted' >&2
else
  TMUXAI_LIVE_TMUX=1 go test -count=1 -v ./cmd -run '^TestLiveDelivery'
fi
if [[ -e "$scratch/gh-called" ]]; then echo 'Unexpected gh invocation' >&2; exit 1; fi

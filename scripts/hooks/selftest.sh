#!/usr/bin/env bash
# hook 自测：临时库 → 喂两条真实形状的 hook 负载 → 断言写进库且能被召回。
# 不跑真 harness，只验证"协议 → NDJSON → events"这条链没断。
set -euo pipefail
cd "$(dirname "$0")/../.."

BIN=./bin/mnemo
[ -x "$BIN" ] || { echo "缺少 $BIN（先 go build -o ./bin/mnemo ./cmd/mnemo）" >&2; exit 1; }
DB=$(mktemp -d)/hook.db
trap 'rm -rf "$(dirname "$DB")"' EXIT

echo "== generic.sh"
MNEMO_BIN=$PWD/$BIN MNEMO_DB="$DB" MNEMO_SESSION=sel-generic MNEMO_SOURCE=generic \
  ./scripts/hooks/generic.sh "沙箱里跑构建脚本总失败"
MNEMO_BIN=$PWD/$BIN MNEMO_DB="$DB" MNEMO_SESSION=sel-generic MNEMO_SOURCE=generic MNEMO_ROLE=assistant \
  ./scripts/hooks/generic.sh "改用 tools/sandbox.sh"

echo "== claude-code.sh"
printf '%s\n' '{"hook_event_name":"UserPromptSubmit","session_id":"sel-cc","cwd":"/tmp/selproj","prompt":"重排序服务多开互相抢端口"}' \
  | MNEMO_BIN=$PWD/$BIN MNEMO_DB="$DB" ./scripts/hooks/claude-code.sh
printf '%s\n' '{"hook_event_name":"PostToolUse","session_id":"sel-cc","cwd":"/tmp/selproj","tool_name":"Bash","tool_input":{"command":"lsof -i :18202"},"tool_response":"tei-shim 占用 18202"}' \
  | MNEMO_BIN=$PWD/$BIN MNEMO_DB="$DB" ./scripts/hooks/claude-code.sh
# 不认识的事件不该写任何东西
printf '%s\n' '{"hook_event_name":"Notification","session_id":"sel-cc"}' \
  | MNEMO_BIN=$PWD/$BIN MNEMO_DB="$DB" ./scripts/hooks/claude-code.sh

events=$($BIN status --db "$DB" | awk '/事件/ {for(i=1;i<=NF;i++) if($i=="事件") print $(i+1)}')
[ "$events" = "5" ] || { echo "事件数 $events，期望 5" >&2; $BIN status --db "$DB"; exit 1; }

# 注意：不要写成 `recall | grep -q` —— set -o pipefail 下 grep -q 提前退出会让 recall 吃 SIGPIPE(141)，
# 明明匹配成功也会被判成失败（这个坑踩过一次）。先取到变量再匹配。
out=$($BIN recall --db "$DB" "沙箱 构建")
case "$out" in
  *sel-gene*) ;;
  *) echo "generic 的会话召回不到" >&2; echo "$out" >&2; exit 1 ;;
esac
out=$($BIN recall --db "$DB" "tei-shim 端口")
case "$out" in
  *sel-cc*) ;;
  *) echo "claude hook 的事件召回不到" >&2; echo "$out" >&2; exit 1 ;;
esac
echo "OK：两个 hook 都写进了 events 并且能被召回"

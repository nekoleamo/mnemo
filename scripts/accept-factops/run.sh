#!/usr/bin/env bash
# 事实层「四种结局」验收（P1 的硬性口径）：造 30 组同主题前后变化 → 两轮真模型 → 打分。
#
# 为什么这样验：ADD/UPDATE/DELETE/NOOP 的对错没法靠单元测试证明（单测喂的是人造 ops）；
# 真问题是模型看见现有事实后会不会选对。所以这里造 30 组真实会话，走 mnemo 自己的
# 两段式（export → 端点通道 → import），最后按库里的结局打分。
#
# 用法：
#   MNEMO_LLM_ENDPOINT=https://api.example.com/v1 \
#   MNEMO_LLM_MODEL=<model-id> \
#   MNEMO_LLM_KEY=... \
#   bash scripts/accept-factops/run.sh [目录]
#
# 端点必须是 OpenAI 兼容 chat（mnemo 的 llm_endpoint 通道）；约 60 次调用。
set -euo pipefail
cd "$(dirname "$0")/../.."

DIR=${1:-${DIR:-/tmp/accept-factops}}
DB="$DIR/mnemo.db"
: "${MNEMO_LLM_ENDPOINT:?需要 MNEMO_LLM_ENDPOINT（OpenAI 兼容，例 https://api.x.com/v1）}"
: "${MNEMO_LLM_MODEL:?需要 MNEMO_LLM_MODEL（例 gpt-4o-mini / teleai/xing4.1-preview）}"
KEY_ENV=${MNEMO_LLM_KEY_ENV:-MNEMO_LLM_KEY}
if [ -z "${!KEY_ENV:-}" ] && [ "$(echo "$MNEMO_LLM_ENDPOINT" | cut -d/ -f3)" != "127.0.0.1:18201" ]; then
	echo "提示：$KEY_ENV 是空的（远程端点会 401）" >&2
fi

BIN="$DIR/mnemo"
rm -rf "$DIR"
mkdir -p "$DIR"
go build -o "$BIN" ./cmd/mnemo

export MNEMO_TIER=pro # 事实层要模型，base 档会被 tier 闸拦
export MNEMO_LLM_FACT_MAX=40

seed() { go run ./scripts/accept-factops -db "$DB" -phase "$1"; }
round() { # $1 = 轮次说明
	echo "—— $1 ——"
	"$BIN" llm run --only fact-extract --db "$DB" | tail -3
}

echo "== 1/4 造 before 会话（30 个）+ 建卡"
seed before
"$BIN" card build --db "$DB" | tail -1

echo "== 2/4 配通道（端点 + 能力开关）"
"$BIN" model on fact-extract --db "$DB" >/dev/null
"$BIN" model set llm_endpoint "$MNEMO_LLM_ENDPOINT" --db "$DB" >/dev/null
"$BIN" model set llm_model "$MNEMO_LLM_MODEL" --db "$DB" >/dev/null
"$BIN" model set llm_key_env "$KEY_ENV" --db "$DB" >/dev/null
"$BIN" model set llm_max_calls 40 --db "$DB" >/dev/null
round "第一轮：30 个会话抽事实（期望 add）"

echo "== 3/4 造 after 会话（30 个）+ 建卡，再跑一轮"
seed after
"$BIN" card build --db "$DB" | tail -1
round "第二轮：同主题的新会话（期望 update/delete/noop/add）"

echo "== 4/4 打分"
go run ./scripts/accept-factops -db "$DB" -score

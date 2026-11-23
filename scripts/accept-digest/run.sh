#!/usr/bin/env bash
# 周报归纳（mnemo digest）验收：造一周结论 + 人工周报基线 → 真模型 → 量要点覆盖率。
#
# 用法：
#   MNEMO_LLM_ENDPOINT=https://api.example.com/v1 \
#   MNEMO_LLM_MODEL=<model-id> \
#   MNEMO_LLM_KEY=... \
#   bash scripts/accept-digest/run.sh [目录]
set -euo pipefail
cd "$(dirname "$0")/../.."

DIR=${1:-${DIR:-/tmp/accept-digest}}
DB="$DIR/mnemo.db"
EXP="$DIR/expect.tsv"
: "${MNEMO_LLM_ENDPOINT:?需要 MNEMO_LLM_ENDPOINT（OpenAI 兼容，例 https://api.x.com/v1）}"
: "${MNEMO_LLM_MODEL:?需要 MNEMO_LLM_MODEL（例 gpt-4o-mini / teleai/xing4.1-preview）}"
KEY_ENV=${MNEMO_LLM_KEY_ENV:-MNEMO_LLM_KEY}

BIN="$DIR/mnemo"
rm -rf "$DIR"
mkdir -p "$DIR"
go build -o "$BIN" ./cmd/mnemo

export MNEMO_TIER=pro

echo "== 1/3 造一周的结论 + 人工周报基线"
go run ./scripts/accept-digest -db "$DB" -seed -expect "$EXP"

echo "== 2/3 配通道 + 跑一轮归纳"
"$BIN" model on digest --db "$DB" >/dev/null
"$BIN" model set llm_endpoint "$MNEMO_LLM_ENDPOINT" --db "$DB" >/dev/null
"$BIN" model set llm_model "$MNEMO_LLM_MODEL" --db "$DB" >/dev/null
"$BIN" model set llm_key_env "$KEY_ENV" --db "$DB" >/dev/null
"$BIN" model set llm_max_calls 4 --db "$DB" >/dev/null
"$BIN" llm run --only digest --db "$DB" | tail -3

echo "== 3/3 打分（要点覆盖率 ≥70%）"
go run ./scripts/accept-digest -db "$DB" -score -expect "$EXP"

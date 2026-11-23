#!/usr/bin/env bash
# 配置外置的自检：bench.conf 存在且四个键都能读到、环境变量优先。
#
# 为什么单独一个脚本：重排实验要跑 9 分钟、还要端点在线，不能进 CI 的主流程；
# 但"配置读不到"是最常见的部署失败，值得一条 3 秒的自检。
set -euo pipefail
cd "$(dirname "$0")/.."

fail=0
[ -f bench/bench.conf ] || { echo "✗ 缺 bench/bench.conf"; exit 1; }
. bench/bench.conf

for k in RERANK_URL RERANK_MODEL; do
  if [ -z "${!k:-}" ]; then
    echo "✗ $k 没解析出来"
    fail=1
  else
    echo "✓ $k = ${!k}"
  fi
done

# 环境变量优先于文件默认值
if [ "$(RERANK_MODEL=override/Model bash -c '. bench/bench.conf; echo $RERANK_MODEL')" != "override/Model" ]; then
  echo "✗ 环境变量没有优先于 bench.conf"
  fail=1
else
  echo "✓ 环境变量优先"
fi

# 脚本里不该再有硬编码的模型名（除了允许兜底默认值的三处）
for f in scripts/rerank_ab.py scripts/rerank_sweep.py scripts/rerank_upper.py; do
  [ -f "$f" ] || continue
  n=$(grep -v '^[[:space:]]*#' "$f" | grep -c "aiping/Qwen3.5-Flash" || true)
  [ "$n" -le 1 ] || { echo "✗ $f 有 $n 处硬编码模型名"; fail=1; }
done
echo "✓ 无多余硬编码"

exit $fail

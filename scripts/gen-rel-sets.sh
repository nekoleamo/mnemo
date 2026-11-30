#!/usr/bin/env bash
# 生成关系层（M4）的评测集。**都不入库**：`bench/golden/*.jsonl` 在 .gitignore 里
# （评测题面会带作者问过什么 + 本机会话 id），所以查询文本写在这个脚本里，产物现生成。
#
# 用法：
#   bash scripts/gen-rel-sets.sh                 # 默认写到 bench/golden
#   bash scripts/gen-rel-sets.sh /tmp/sets
#
# 为什么要脚本而不是直接留 jsonl：见上 —— 产物不入库，脚本入库，两边都不丢信息。
set -euo pipefail

cd "$(dirname "$0")/.."
out="${1:-bench/golden}"
mkdir -p "$out"

# ── 1. 反例集：与库里任何笔记都无关的通用技术问题 ────────────────────────────
#
# 用途：关系通道（M4 §8.2）是**发现通道**，它唯一真实的失败模式是"把无关笔记带进来"。
# 这 10 条就是那道拦网 —— 判据是笔记路误召数 ≤ 基线，而不是 0。
#
# 基线（2026-11-30 实测，未开关系通道）：**3/10**，p50 312 ms。两个坑记在这里：
#   - 要**跑三次取中位**再当基线。第一次跑过 1/10 / 56 ms —— 那是向量路没参与的那一轮，
#     pro 档下结果会随本机 embedding 服务在不在线而变（这条与关系无关，但会误导判据）；
#   - 3/10 的分数都很低（0.02~0.03，靠 RRF 擦边进前 8）。要求 0 等于把"本来就有"的噪声
#     算到关系通道头上，所以纪律是 **≤ 基线**，不是 "= 0"。
#
# 选题原则：通用技术问题、与个人项目结论零重叠；且是**人话**（纯随机串会被笔记层的人话门
# 直接拦掉，那样测不到笔记路）。
cat > "$out/rel-neg-10.jsonl" <<'JSONL'
{"q": "PHP 的 opcache 预热怎么配置", "kind": "note_nohit"}
{"q": "Kubernetes 里 Pod 一直是 Pending 怎么排查", "kind": "note_nohit"}
{"q": "Excel 数据透视表怎么按月汇总", "kind": "note_nohit"}
{"q": "CSS 里 flex 和 grid 应该什么时候用哪个", "kind": "note_nohit"}
{"q": "Rust borrow checker 报 lifetime 错误怎么改", "kind": "note_nohit"}
{"q": "React useEffect 依赖数组漏写会怎样", "kind": "note_nohit"}
{"q": "nginx 反向代理 websocket 怎么配置", "kind": "note_nohit"}
{"q": "iOS 推送证书过期了怎么重新生成", "kind": "note_nohit"}
{"q": "打印机双面打印怎么设置", "kind": "note_nohit"}
{"q": "Photoshop 图层蒙版怎么用", "kind": "note_nohit"}
JSONL

echo "已生成 $out/rel-neg-10.jsonl（10 条反例）"
echo "跑基线：mnemo bench eval --db ~/.mnemo/mnemo.db --set $out/rel-neg-10.jsonl"
echo "        期望 假阳性 ≤ 1/10（现状基线；关系通道开了以后不许变多）"
echo
echo "关系问题集（M4 §8.6）要用 mnemo bench relset 生成 —— 需要 ≥20 对声明边，"
echo "现在多少条用 \`mnemo note rels --stats\` 看，不足时别硬跑。"

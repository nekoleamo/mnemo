#!/usr/bin/env bash
# 外部基准（LongMemEval-S / LoCoMo）跑一轮：钉死口径 → 明细 CSV + trend.jsonl + 与上一轮比。
#
# 为什么要有这个脚本：这两套集以前是手敲命令跑的，n/seed/mode/tier 全靠记忆，于是报告里的
# 数复现不了。抽样抖动比代码改动还大 —— LME cat1 n=60 时 hit@1=17、n=282 时 77；同一份代码。
# 现在口径钉死在本文件，可调的只有 --tier / --mode（要对照 base 时才动）。
#
# 钉死口径（与报告 §四·补 对齐，改这里等于换基线，别顺手改）：
#   LME     --dataset lme     --n 60   --seed 7   六类各 10 题（分层抽样）
#   LoCoMo  --dataset locomo --n 1495 --seed 7   ⚠ 1495 不是"全集 1986"，是历次报告的口径：
#           适配器按 `n // 类数` 分层抽样 → 1495/5 = 每类 299（cat1 只有 282）→ 1271 道有答案。
#           2026-12-05 实测（pro/vec，本机）：hit@1/3/8 = 323/564/801、R@8 0.551。
#           ⚠ 差账已结（2026-12-06）：CHANGELOG v0.4.4 的"@1 323→482"是**覆盖率跨查询串味 bug** 的产物。
#           4 格实测（本脚本 + 两个二值代码/判据组合）：修好的实现下新判据与旧判据都是 **323**；
#           只有把 `r.evCovMax` 不逐查询清零（e7d8af7 之前）且开着新判据才得到 **482**。
#           所以 **别拿 482 当基线**，基线是 323（MRR 0.372 / R@8 0.551）。见 bench-tuning §147.4。
#           真·全集是 1982 道有答案（`--n 4205`，cat4 841 是最大类），那条基线还没人量过。
#
# 用法：
#   bash scripts/run-eval-ext.sh                    # 两套，pro/vec
#   bash scripts/run-eval-ext.sh --tier base --mode kw
#   bash scripts/run-eval-ext.sh lme                # 只跑一套（lme|locomo|all）
#   MNEMO_EVAL_DATA=/path/data bash scripts/run-eval-ext.sh
#
# 数据集不随仓库发布（合成的 haystack 会话很大且带原始语料），默认找
# ~/Documents/Working/mnemo-bench-data/。缺哪套就跳过哪套，不算失败。
#
# 产物：
#   ${MNEMO_EVAL_OUT}（默认 ~/.mnemo/eval-ext）/ <dataset>-<mode>-<tier>-<时间戳>.csv  逐题明细
#   $MNEMO_EVAL_OUT/trend.jsonl                                                     每轮一行摘要
set -uo pipefail
export LC_ALL=en_US.UTF-8
export LANG=en_US.UTF-8

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="${MNEMO_BIN:-$REPO/bin/mnemo}"
[ -x "$BIN" ] || BIN="$REPO/mnemo"
DATA="${MNEMO_EVAL_DATA:-$HOME/Documents/Working/mnemo-bench-data}"
OUT="${MNEMO_EVAL_OUT:-$HOME/.mnemo/eval-ext}"
TREND="$OUT/trend.jsonl"
ADAPTER="$REPO/scripts/eval-ext.py"

WHAT=all
TIER=pro
MODE=vec
while [ $# -gt 0 ]; do
	case "$1" in
	all | lme | locomo) WHAT="$1" ;;
	--tier) TIER="${2:?--tier 需要值}"; shift ;;
	--mode) MODE="${2:?--mode 需要值}"; shift ;;
	-h | --help) awk 'NR>1 && /^#/ {sub(/^# ?/, ""); print; next} NR>1 {exit}' "${BASH_SOURCE[0]}"; exit 0 ;;
	*) echo "未知参数：$1（-h 看用法）"; exit 64 ;;
	esac
	shift
done

[ -x "$BIN" ] || { echo "missing ${BIN}（先 go build -o bin/mnemo ./cmd/mnemo）"; exit 1; }
[ -f "$ADAPTER" ] || { echo "missing $ADAPTER"; exit 1; }
command -v python3 >/dev/null || { echo "需要 python3"; exit 1; }
mkdir -p "$OUT"

# 评测环境：与 mnemo-weekly.sh 同一套（关反馈/不采集/不后台维护）。
export MNEMO_FEEDBACK=0
export MNEMO_AUTODETECT=0
export MNEMO_MAINT=0
# 空值 = 显式不重排（`: -` 形式，所以 MNEMO_RERANK_URL= 能真的清空）
: "${MNEMO_RERANK_URL=http://127.0.0.1:18202/rerank}"
export MNEMO_RERANK_URL

# 重排端点是否在，直接决定这轮的数能不能跟报告里的比（paraphrase 类差 9 条）。先说清楚。
# 用 POST 探：GET /rerank 在 llama.cpp 侧是 404，只看返回码会把在线的端点判成死。
if [ -n "$MNEMO_RERANK_URL" ] &&
	! curl -sf -m 3 -o /dev/null -X POST -H 'Content-Type: application/json' \
		-d '{"query":"ping","documents":["ping"]}' "$MNEMO_RERANK_URL"; then
	echo "⚠ 重排端点不可达（${MNEMO_RERANK_URL}）：这轮是「不重排」口径，别拿去比 pro 基线"
fi

# pro + vec 还要 embedding 服务。**注意：并发跑会把数弄丢** —— 向量建不上的会话静默退回词法路，
# 表现为“同一条命令两次跑差 1~2 条”，或整个 pro 档牍一半（实测 2026-12-05：与别的评测并发时
# paraphrase 23→15、en-holdout 35→8）。所以一次只跑一轮，别开两个。
if [ "$TIER" = pro ] && [ "$MODE" = vec ] &&
	! curl -sf -m 3 -o /dev/null "${MNEMO_EMBED_HEALTH:-http://127.0.0.1:18201/health}"; then
	echo "⚠ embedding 服务不可达：pro/vec 会退回词法路，这轮数不可比"
fi
echo "口径：tier=$TIER mode=$MODE · bin=$BIN · data=$DATA · rerank=${MNEMO_RERANK_URL:-off}"

ran=0
skipped=0

# run_one <名字> <dataset> <数据文件> <n>
run_one() {
	local name="$1" dataset="$2" file="$3" n="$4"
	if [ "$WHAT" != all ] && [ "$WHAT" != "$dataset" ]; then return 0; fi
	if [ ! -f "$file" ]; then
		echo "skip ${name}（缺 ${file}，见脚本头「数据集不随仓库发布」）"
		skipped=$((skipped + 1))
		return 0
	fi
	local stamp detail sum tmp
	stamp="$(date +%Y%m%d-%H%M%S)"
	detail="$OUT/$name-$MODE-$TIER-$stamp.csv"
	sum="$(mktemp)"
	echo "== ${name}（n=$n seed=7 mode=$MODE tier=${TIER}）$(date '+%T')"
	# 明细 CSV 落 ${OUT}；摘要走 --summary-json，避免 curl 式解析人读的输出。
	if ! python3 "$ADAPTER" --dataset "$dataset" --set "$file" --n "$n" --seed 7 \
		--mode "$MODE" --tier "$TIER" --out "$detail" --summary-json "$sum"; then
		echo "FAILED ${name}（明细可能不完整）"
		rm -f "$sum"
		return 1
	fi

	python3 - "$TREND" "$sum" "$name" "$detail" <<'PY'
import json, sys, time
trend, sumf, name, detail = sys.argv[1:5]
s = json.load(open(sumf))
s.update({"at": int(time.time() * 1000), "name": name, "detail": detail})
# 上一轮：同 name + 同 mode/tier（口径变了就不能比，所以 key 里带 mode/tier）
prev = None
try:
    for line in open(trend):
        line = line.strip()
        if not line:
            continue
        o = json.loads(line)
        if o.get("name") == name and o.get("mode") == s["mode"] and o.get("tier") == s["tier"]:
            prev = o
except FileNotFoundError:
    pass
with open(trend, "a") as f:
    f.write(json.dumps(s, ensure_ascii=False) + "\n")

print(f"   n={s['n']} 有答案 / {s['abs_n']} 应空 · hit@1={s['hit1']} @3={s['hit3']} "
      f"@{s['k']}={s['hitk']} · MRR={s['mrr']:.3f} R@{s['k']}={s['r_k']:.3f} · "
      f"弃答假阳={s['fp']}/{s['abs_n']} · p50/p95={s['lat_p50']}/{s['lat_p95']} ms")
if s["abs_n"]:
    print(f"   应空题假阳性 {s['fp']}/{s['abs_n']}（这是外部集唯一硬缺口，别忽略）")
if prev:
    def d(a, b, unit=""):
        v = a - b
        return f"{v:+g}{unit}"
    print(f"   vs 上一轮 {time.strftime('%Y-%m-%d %H:%M', time.localtime(prev['at'] / 1000))}"
          f"（n={prev['n']}）：@1 {d(s['hit1'], prev['hit1'])} · @{s['k']} {d(s['hitk'], prev['hitk'])}"
          f" · MRR {d(round(s['mrr'], 3), round(prev['mrr'], 3))} · R@{s['k']} {d(round(s['r_k'], 3), round(prev['r_k'], 3))}")
    if prev["n"] != s["n"] or prev.get("seed") != s.get("seed"):
        print("   ⚠ 上一轮的 n/seed 与本轮不同，这行差值不算数（口径变了）")
PY
	rm -f "$sum"
	ran=$((ran + 1))
}

fail=0
run_one lme lme "$DATA/longmemeval_s_cleaned.json" 60 || fail=1
run_one locomo locomo "$DATA/locomo10.json" 1495 || fail=1

if [ "$ran" = 0 ] && [ "$skipped" -gt 0 ]; then
	exit 2 # 有集但没数据：让 weekly 能区分「跳过」与「跑过」
fi
[ "$fail" = 0 ] || exit 1
echo "done $(date '+%F %T') · trend=$TREND"

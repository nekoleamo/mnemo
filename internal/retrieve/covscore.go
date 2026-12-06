package retrieve

// 会话级覆盖率**打分**（T1）：把「查询里覆盖了几个实词」从候选层/名次层推进一步，
// 直接参与会话分的计算。
//
// 为什么还要再进一步（2026-12-01，bench-tuning §126.3 / §127）：
//   - `multi-pages` 剩下的漏召全是「只含查询里部分词」的会话。词法路是全词 AND（且是
//     **事件级** AND），它们进不了池；`MNEMO_PARTIAL_TERMS=1` 把它们塞进池后 R@8 只涨 0.01 ——
//     因为排序不认"覆盖 2/3 词"，它们的证据强度被当成了和全词命中一样；
//   - 覆盖率重排（`coverageRerank`）也救不了：那批会话根本不在头部（实测 rank 15/20）。
//
// 与 `coverageRerank` 的分工（别把两个闸门叠在一起）：
//   - `coverageRerank` 管"带问号的自然语言问句"，只动名次、只动头部 20 条；
//   - 这里管"2~4 个实词的关键词串"，改的是**分数**，作用范围是头部 N 条（默认 40）。
//
// 纪律：
//  1. **默认关**（`MNEMO_COV_SCORE_W=0`）：旋钮归零即完全回滚，不改 schema、不改候选集；
//  2. **只对头部 N 条**算覆盖率：`sessionCoverage` 的成本与命中条数成正比，全量扫会把 p95 拖进秒级；
//  3. **实词数上限 4**：长会话天然占便宜（一屋子泛词），5 词以上的查询交给已有的覆盖重排；
//  4. **带路径/标识符形状字符的查询一律不碰**：那类查询要的是逐字命中，覆盖率只会帮倒忙
//     （needles 集的老教训，见 trgm 路与 orFallbackOK 的同款闸门）。

import (
	"context"
	"strings"
)

// covScoreW 覆盖率因子权重（默认 0.5；设 0 = 完全关闭 → 恒等，一行行为都不变）。
//
// 因子 = (1-w) + w·覆盖：w=0 时恒等于 1（恒等），w=1 时完全按覆盖度打。
// 掺回原分是必须的 —— 纯覆盖会伤"答案不复述问句"的会话（`coverageRerank` 顶部同款结论）。
func covScoreW() float64 {
	w := envFloat("MNEMO_COV_SCORE_W", 0.5)
	if w < 0 {
		return 0
	}
	if w > 1 {
		return 1
	}
	return w
}

// covScoreOK 查询类闸门：2~4 个实词、不含标识符/路径形状字符、不含问号。
//
// 为什么排除问号：问号查询归 `coverageRerank` 管（那条路已经实测有效），
// 两道闸门叠一起等于给同一批会话扣两次分，读数会分不清是谁的功劳。
//
// 为什么按**实词数**而不是 `strings.Fields` 的词数：评测集里的多证据查询长这样
// `conflicts · skills · collision`（"·" 是分隔符），按 fields 数是 5 个词 → 被误判成
// "长查询"整条闸门失效。这正是 `MNEMO_PARTIAL_TERMS` 在 multi-pages 上零效果的同一个坑。
func covScoreOK(query, norm string) bool {
	if covScoreW() <= 0 {
		return false
	}
	if strings.Contains(query, "?") || strings.Contains(query, "？") {
		return false
	}
	if longCJKQuery(norm) || strings.ContainsAny(norm, "/\\_=()$[]{}<>|;") {
		return false
	}
	terms := contentTerms(norm)
	return len(terms) >= 2 && len(terms) <= envInt("MNEMO_COV_SCORE_MAX_TERMS", 4)
}

// covScoreFactors 头部会话的覆盖率因子（1 = 不动，<1 = 打折）。没命中闸门时返回 nil。
func (r *Recaller) covScoreFactors(ctx context.Context, query, norm string, head []string) (map[string]float64, error) {
	if len(head) == 0 || !covScoreOK(query, norm) {
		return nil, nil
	}
	terms := contentTerms(norm)
	if len(terms) < 2 {
		return nil, nil
	}
	cov, err := r.sessionCoverage(ctx, terms, head, nil)
	if err != nil || len(cov) == 0 {
		return nil, err
	}
	w := covScoreW()
	out := make(map[string]float64, len(cov))
	for sid, c := range cov {
		if f := (1 - w) + w*c; f < 1 {
			out[sid] = f // 覆盖满分的会话因子正好是 1，不占表
		}
	}
	return out, nil
}

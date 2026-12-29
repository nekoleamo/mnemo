package retrieve

import (
	"context"
	"strings"
)

// 多跳词频闸门（P3，2026-12-26）：覆盖重排前查每个查询实词在**全库**出现在多少个会话里，
// 泛词（df ≥ `MNEMO_MULTIHOP_TERM_MIN_DF`）不当作真信号。
//
// 为什么（multi-pages / wf-multihop 的漏召解剖）：多证据题的查询常带
// 一两个"库里到处都是"的泛词（project / config / docs），覆盖度因此被话多的通用会话占满；
// 真正区分证据会话的是那几个稀有词。词频闸门把泛词权重压到 `MNEMO_MULTIHOP_TERM_W`
// （默认 0 = 完全不算），只按稀有词算覆盖。
//
// 默认关（`MNEMO_MULTIHOP_TERM_MIN_DF=0`）：**不查全库、不改任何排序** ——
// 八套/在册集（notes/needles 等）与 bench verify 一位不动。打开时才付全库 LIKE 扫描的代价
// （每词一次 COUNT(DISTINCT session_id)，只适合离线实验/诊断，不进线上默认链路）。
func multihopMinDF() int { return envInt("MNEMO_MULTIHOP_TERM_MIN_DF", 0) }

func multihopTermW() float64 { return envFloat("MNEMO_MULTIHOP_TERM_W", 0) }

// corpusDF 每个实词在多少个会话里出现过（全库统计；只在实验路径调用）。
func (r *Recaller) corpusDF(ctx context.Context, terms []string) (map[string]int, error) {
	out := make(map[string]int, len(terms))
	for _, t := range terms {
		if !likeSafeTerm(t) {
			continue
		}
		var n int
		if err := r.db.R().QueryRowContext(ctx,
			`SELECT COUNT(DISTINCT session_id) FROM events WHERE text_norm LIKE ?`,
			"%"+t+"%").Scan(&n); err != nil {
			return out, err
		}
		out[t] = n
	}
	return out, nil
}

// termWeights 词频闸门的词权重：df < minDF 的算真信号（权重 1），否则是泛词（权重 commonW）。
// 返回 nil 表示"没有任何真信号"（全被闸掉）→ 调用方应跳过重排而不是拿全 0 权重除零。
func termWeights(terms []string, df map[string]int, minDF int, commonW float64) map[string]float64 {
	if commonW < 0 {
		commonW = 0
	}
	if commonW > 1 {
		commonW = 1
	}
	out := make(map[string]float64, len(terms))
	hasSignal := false
	for _, t := range terms {
		d, ok := df[t]
		if !ok {
			// 未统计（likeSafeTerm 跳过的词）→ 不计入分母，否则会被当成稀有词（权重 1）
			// 参与计分（2026-12-29 审计）。
			continue
		}
		w := 1.0
		if d >= minDF {
			w = commonW
		}
		out[t] = w
		if w > 0 {
			hasSignal = true
		}
	}
	if !hasSignal {
		return nil
	}
	return out
}

// weightsTotal 词权重总和（事件级加权覆盖的分母）。
func weightsTotal(w map[string]float64) float64 {
	var s float64
	for _, v := range w {
		s += v
	}
	return s
}

// weightedCoverage 按词权重算覆盖率（命中权重和 / 总权重）。
func weightedCoverage(seen map[string]bool, weights map[string]float64) float64 {
	var num, den float64
	for t, w := range weights {
		den += w
		if seen[t] {
			num += w
		}
	}
	if den == 0 {
		return 0
	}
	return num / den
}

// multihopGateActive 词频闸门这次查询是否启用（MIN_DF > 0）。
func multihopGateActive() bool { return multihopMinDF() > 0 }

// normalizeTerm 只为 LIKE 查询兜底：查询实词来自 contentTerms（纯 ASCII 小写词），
// 不会含通配符；这里仍做一次防御，遇到 % / _ 直接跳过该词。
func likeSafeTerm(t string) bool {
	return t != "" && !strings.ContainsAny(t, "%_")
}

package retrieve

import (
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 事实级核验（P0，2026-12-26）：给每条命中标上「它有没有一条 active 事实撑着」。
// 口径：asOf=0 查 facts.state='active'；asOf>0 走 valid_at/invalid_at 双时间轴取那一刻为真的（下方 fillFactVerify）。
//
// 三个模式（`MNEMO_FACT_VERIFY_MODE`，默认 off）：
//
//	off      什么都不做（默认保守值：零额外 SQL，八套/在册集 hit@k 与 MRR 一位不动）
//	annotate 只打标不丢命中（Hit.HasActiveFact，`recall --json` 可见）
//	filter   打标 + 丢掉没有 active 事实支撑的真实会话命中（弃答闸门实验路径，默认关）
//
// 为什么不当默认闸门：实测弃答题的「话题在、答案不在」在词法层分不开（docs/通用算法.md A15），
// 而且 most 命中会话本来就没跑过 fact build —— filter 打开会大面积误杀。所以默认 off，
// 只在快照 A/B 时显式打开；失败回滚 = 把环境变量设回 off。
func factVerifyMode() string {
	switch m := strings.ToLower(envStr("MNEMO_FACT_VERIFY_MODE", "off")); m {
	case "annotate", "filter":
		return m
	default:
		return "off"
	}
}

// fillFactVerify 打标（以及 filter 模式下的过滤）。失败静默退回原命中集合：
// 核验是增强位，不能拖垮召回。
//
// asOf > 0 时走 FactsOfSessionsAt（与 temporal.go / FactLinesAt 同一套双时间轴口径）：
// 否则 as-of 之后才 build 的事实会把旧会话误判成有支撑（2026-12-29 审计）。
func (r *Recaller) fillFactVerify(hits []Hit, asOf int64) []Hit {
	mode := factVerifyMode()
	if mode == "off" || len(hits) == 0 {
		return hits
	}
	var sids []string
	seen := map[string]bool{}
	for _, h := range hits {
		if h.SessionID == "" || isPseudoID(h.SessionID) || seen[h.SessionID] {
			continue
		}
		seen[h.SessionID] = true
		sids = append(sids, h.SessionID)
	}
	have := map[string]bool{}
	if len(sids) > 0 {
		load := func() (map[string][]store.Fact, error) {
			if asOf > 0 {
				return r.db.FactsOfSessionsAt(sids, asOf)
			}
			return r.db.ActiveFactsOfSessions(sids)
		}
		facts, err := load()
		if err != nil {
			// 核验是增强位：查询失败时原样退回命中集合（filter 模式也不能把真实会话全丢掉）。
			return hits
		}
		for sid, fs := range facts {
			if len(fs) > 0 {
				have[sid] = true
			}
		}
	}
	for i := range hits {
		h := &hits[i]
		if !isPseudoID(h.SessionID) && have[h.SessionID] {
			h.HasActiveFact = true
		}
	}
	if mode != "filter" {
		return hits
	}
	kept := hits[:0]
	for _, h := range hits {
		// 伪会话（笔记/页/文档）与尾挂文档不是「事实支撑」的口径，不参与核验过滤。
		if h.Tail || isPseudoID(h.SessionID) || h.HasActiveFact {
			kept = append(kept, h)
		}
	}
	return kept
}

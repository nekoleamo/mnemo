package retrieve

// 名次层重排：按「会话级实词覆盖」重排头部命中（不改分数、不改候选集）。
//
// 为什么需要它：兜底把候选补宽之后，仍有 13/60 题的正确会话落在 2~8 名 ——
// 而这 13 题里 **9 题 gold 的实词覆盖比当时的第一名高**（另有 2 题相等），
// 也就是说排序把"更贴近查询"的会话压在了后面。bm25 名次只反映单条事件的词频，
// 长会话里一堆泛词就能压过真正回答问题的那条。
//
// 纪律（照抄标题通道的教训）：
//  1. **只在名次层动**，不改分数、不加通道 —— 加法通道会淹没量纲（见 MNEMO_PRIOR_SYNTH 的实验）；
//  2. **只动头部**（默认前 20 名），尾部本来就没人看；
//  3. **必须有查询类闸门**：只在「英文、≥4 词、≥2 个实词、不含标识符/路径字符」的查询上启用。
//     精确标识符类查询要的是逐字命中，覆盖度只会帮倒忙（needles 集就是这么掉下去的）。

import (
	"context"
	"strings"
)

// covRerankOK 查询类闸门（与 orFallbackOK 的英文分支同形，但独立开关）。
func covRerankOK(query, norm string) bool {
	if envInt("MNEMO_COV_RERANK", 1) == 0 {
		return false
	}
	// 必须看起来是「一句人话的问题」：带问号。实测这一条是分水岭 ——
	// 外部集 LongMemEval 的问句 60/60 带问号，而本机英文评测集（en-80 / en-holdout，都是
	// 关键词串）只有 16/60 与 2/60；不加这条闸门，覆盖重排会把它们的 hit@1 从 37/29 打到 27/17。
	if !strings.Contains(query, "?") && envInt("MNEMO_COV_RERANK_QONLY", 1) == 1 {
		return false
	}
	if longCJKQuery(norm) || strings.ContainsAny(norm, "/\\_=()$[]{}<>|;") {
		return false
	}
	words := strings.Fields(norm)
	if len(words) < envInt("MNEMO_COV_RERANK_MIN_WORDS", 4) {
		return false
	}
	return len(contentTerms(norm)) >= 2
}

// sessionCoverage 一批会话各自的「实词覆盖比例」（会话里出现过的查询实词 / 实词总数）。
// 一次查询取回整段文本，成本与命中条数成正比（只在头部 20 条上跑）。
func (r *Recaller) sessionCoverage(ctx context.Context, terms []string, sids []string) (map[string]float64, error) {
	out := make(map[string]float64, len(sids))
	if len(terms) == 0 || len(sids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(sids))
	for _, sid := range sids {
		args = append(args, sid)
	}
	rows, err := r.db.R().QueryContext(ctx,
		`SELECT session_id, text_norm FROM events WHERE session_id IN (?`+
			strings.Repeat(",?", len(args)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]map[string]bool{}
	for rows.Next() {
		var sid, text string
		if err := rows.Scan(&sid, &text); err != nil {
			return nil, err
		}
		set := seen[sid]
		if set == nil {
			set = map[string]bool{}
			seen[sid] = set
		}
		// text_norm 已经是 store.Normalize（unicode 小写）的产物，再 ToLower 一次纯是浪费：
		// 实测头部 40 条时这一行占整个覆盖查询 11 ms 里的 9 ms（2.7 MB 文本各复制一份）。
		// 匹配行为一位不变：contentTerms 也把词转小写，两边同一套口径。
		for _, t := range terms {
			if !set[t] && strings.Contains(text, t) {
				set[t] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, sid := range sids {
		out[sid] = float64(len(seen[sid])) / float64(len(terms))
	}
	return out, nil
}

// coverageRerank 头部按覆盖度稳定重排：覆盖高的靠前，同覆盖保持原名次。
// 返回值是新的切片（原 Hits 顺序不被就地修改，便于对比/回滚）。
func (r *Recaller) coverageRerank(ctx context.Context, query, norm string, hits []Hit) ([]Hit, error) {
	top := envInt("MNEMO_COV_RERANK_TOP", 20)
	if top > len(hits) {
		top = len(hits)
	}
	if top < 2 || !covRerankOK(query, norm) {
		return hits, nil
	}
	// 只在"没把握的地带"重排：第一名是 weak（只有兜底轮支撑）时才动。
	// 有精确/语义通道支撑的第一名不动 —— 那些是"本来就有把握"的命中，覆盖度掺进来
	// 反而会把答案不复述问句的会话挤掉（本机 en-80 实测 3 题由对变错、hit@1 37→34）。
	if envInt("MNEMO_COV_RERANK_WEAK_ONLY", 1) == 1 && !hits[0].Weak {
		return hits, nil
	}
	terms := contentTerms(norm)
	sids := make([]string, 0, top)
	for _, h := range hits[:top] {
		if strings.Contains(h.SessionID, ":") {
			continue // note:/page:/doc: 伪会话没有 events 文本，不参与
		}
		sids = append(sids, h.SessionID)
	}
	cov, err := r.sessionCoverage(ctx, terms, sids)
	if err != nil {
		return nil, err
	}
	if len(cov) == 0 {
		return hits, nil
	}
	head := make([]Hit, top)
	copy(head, hits[:top])
	// 排序键 = 原分 × (1 - w + w·覆盖)：纯覆盖会伤"答案不复述问句"的会话
	// （本机英文集实测 3 题由对变错），掺回原分等于要求"覆盖高、且本来也不差"。
	w := envFloat("MNEMO_COV_RERANK_W", 1.0)
	if w < 0 {
		w = 0
	}
	if w > 1 {
		w = 1
	}
	key := func(h Hit) float64 { return h.Score * (1 - w + w*cov[h.SessionID]) }
	stableSort(head, func(a, b Hit) bool { return key(a) > key(b) })
	out := make([]Hit, 0, len(hits))
	out = append(out, head...)
	out = append(out, hits[top:]...)
	return out, nil
}

// stableSort 插入排序（头部最多 20 条，插入排序比 sort.SliceStable 的接口开销小且天然稳定）。
func stableSort(hits []Hit, less func(a, b Hit) bool) {
	for i := 1; i < len(hits); i++ {
		for j := i; j > 0 && less(hits[j], hits[j-1]); j-- {
			hits[j], hits[j-1] = hits[j-1], hits[j]
		}
	}
}

// ContentTerms 导出 contentTerms：给 `bench eval --diagnose` 这类离线工具复用
// 「查询里哪些词算实词」的同一套口径（别在 cmd 里再写一份，否则归因和闸门会对不上）。
func ContentTerms(norm string) []string { return contentTerms(norm) }

// Coverage 会话级实词覆盖率（0~1）。给离线归因用：覆盖 ≥0.5 却没进候选池，
// 说明不是"词面不匹配"，而是被某道闸门/候选深度丢了 —— 这两种漏召的修法完全不同。
func (r *Recaller) Coverage(ctx context.Context, norm string, sids []string) (map[string]float64, error) {
	return r.sessionCoverage(ctx, contentTerms(norm), sids)
}

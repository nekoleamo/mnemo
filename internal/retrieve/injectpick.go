package retrieve

import (
	"context"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 注入取段（P0-2，`MNEMO_INJECT_PICK=1` 才生效）：块里给的是会话卡的「结论段」，
// 而问题要的那个事实常常在**同一会话的另一条事件**里 —— 2026-12-05 的 78 段真实注入块里
// 25 条「块有内容但答不了」（清单见 mnemo-注入块自检-漏块清单-2026-12-05.md），
// 抽样核对发现 42/44 条的期望事实就在**期望会话自己的事件正文里**，只是没被取出来。
//
// 已经被证否的三条近路（别再试）：加预算（1200 B 是峰）、放宽 min-score（重拼 0/11 收益、
// 且把弃答题填成噪声）、换文本源（卡摘要强负）。
//
// ⚠ 第一版量下来是**负的**（bench-tuning §147.2）：依据句单独可回答 6/19、整块净 +1/−2、
// 代价 +0.23 s/查询。默认关，留着是为了让下一个想走这条路的人直接从"候选生成是瓶颈"
// 这一步接着做，而不是把排序再写一遍。
//
// 做法（纯本地、零模型调用，只有一次 embedding 批量请求）：
//  1. 从**已命中的头部会话**里取最近的一批散文事件（SQL 限定 session_id，走索引）；
//  2. 词面预筛到 ≤8 条（形状：像结论的句子；工具 JSON/超短行直接丢）；
//  3. 一次批量 embedding（与召回同一条本地服务）按查询余弦排 1 条；
//  4. 在这条事件里挑「与查询词面重叠最多」的那一句（跨语言的题靠 embedding 排事件，
//     句内挑句用词面 —— 中文库里挑句不需要懂英文，只要别把摘要切在句子中间）。
//
// 为什么斜率不用「跨查询串味」的写法：这个函数只被注入链路按次调用，返回值不落字段，
// 没有 vecSims/evCovMax 那种长命进程串味的形状。

// injectPickOn 注入取段开关（默认关：先离线在 78 段上量到收益再打开）。
func injectPickOn() bool { return envInt("MNEMO_INJECT_PICK", 0) == 1 }

// injectPickEmbedRunes 送进 embedding 的候选截断长度。
//
// 本地 0.6B 服务实测：400 字 × 8 条 ≈ 0.93 s、100 字 × 4 条 ≈ 0.2 s ——
// 注入是**每轮都付**的通道，所以只拿每条的**开头**去算余弦（结论句几乎都在开头）。
const injectPickEmbedRunes = 160

// clipRunes 按字符截断（不改内容，不补省略号：它只用于算余弦）。
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// InjectPick 给头部会话各挑一条「最可能答这个问题」的事件摘句（sessionID → 摘句）。
//
// 拿不到宁可不给：`MNEMO_INJECT_PICK_MIN`（默认 0.45）以下的余弦说明这条会话里
// 没有一条事件真的贴着问题，硬塞一句只是把预算占掉。
func (r *Recaller) InjectPick(ctx context.Context, query string, hits []Hit) map[string]string {
	if !injectPickOn() || strings.TrimSpace(query) == "" || len(hits) == 0 {
		return nil
	}
	emb := r.embedder()
	if emb == nil {
		return nil // 没配 embedding = 没有/不能用向量路，静默不补
	}
	top := envInt("MNEMO_INJECT_PICK_TOP", 1)
	maxCand := envInt("MNEMO_INJECT_PICK_CAND", 4)
	minCos := envFloat("MNEMO_INJECT_PICK_MIN", 0.45)

	sids := make([]string, 0, top)
	for _, h := range hits {
		if h.SessionID == "" || isPseudoID(h.SessionID) {
			continue
		}
		sids = append(sids, h.SessionID)
		if len(sids) >= top {
			break
		}
	}
	if len(sids) == 0 {
		return nil
	}

	out := map[string]string{}
	for _, sid := range sids {
		cands := r.injectCands(ctx, sid, maxCand)
		if len(cands) == 0 {
			continue
		}
		texts := make([]string, 0, len(cands)+1)
		texts = append(texts, query)
		for _, c := range cands {
			texts = append(texts, clipRunes(c, injectPickEmbedRunes))
		}
		vecs, err := emb.Embed(ctx, texts)
		if err != nil || len(vecs) != len(texts) {
			return nil // 服务抖动：整块不补，别拿半条结果去猜
		}
		best, bestCos := -1, minCos
		for i := 1; i < len(vecs); i++ {
			if c := cosine(vecs[0], vecs[i]); c > bestCos {
				best, bestCos = i-1, c
			}
		}
		if best < 0 {
			continue
		}
		if s := pickSentence(cands[best], query); s != "" {
			out[sid] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// injectCands 取一条会话里**可能是答案**的散文事件（按"越近越像结论"取尾部）。
//
// 只走 session_id 索引 + LIMIT：会话常有一两千条事件，全表搬进内存再排会把
// 注入的 p95 从 40~130 ms 拉到看不见的天花板。
func (r *Recaller) injectCands(ctx context.Context, sid string, maxCand int) []string {
	if maxCand <= 0 {
		return nil
	}
	limit := maxCand * 12
	if limit < 60 {
		limit = 60
	}
	q := `SELECT CAST(substr(CAST(text AS BLOB),1,1200) AS TEXT) FROM events
		WHERE session_id = ? AND kind = 'turn' AND role <> 'tool-output'
			AND length(text) >= 120
		ORDER BY id DESC LIMIT ?`
	rows, err := r.db.R().QueryContext(ctx, q, sid, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var prose []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return prose
		}
		if looksLikeBlob(t) || utf8.RuneCountInString(t) < 40 {
			continue // 工具 JSON / 一刀切的短行：给人看是乱码，给模型看也是噪声
		}
		prose = append(prose, t)
	}
	if err := rows.Err(); err != nil {
		return prose
	}
	// 形状预筛：优先"像结论"的句子（含结论词或数字），不够再按时间补满。
	// 不靠它决定胜负（排序交给 embedding），只用来把候选从上百条压到 embedding 付得起的条数。
	var strong, weak []string
	for _, t := range prose {
		if answerish(t) {
			strong = append(strong, t)
		} else {
			weak = append(weak, t)
		}
	}
	out := append([]string{}, strong...)
	if len(out) > maxCand {
		out = out[:maxCand]
	}
	for _, t := range weak {
		if len(out) >= maxCand {
			break
		}
		out = append(out, t)
	}
	return out
}

// answerMarkers 「这句像不像一个结论/结果」的词面标记。
//
// 刻意不收"已经/完成"这种几乎每条 agent 事件都有的词：那样等于不过滤。
var answerMarkers = []string{
	"结论", "结果", "决定", "改成", "定为", "最终", "根因", "原因", "因为", "所以",
	"通过", "失败", "不能", "可以", "建议", "修好", "搞定", "落地", "确认", "总结",
	"conclusion", "result", "decided", "because", "fixed", "instead",
}

// answerish 这句是否带「结论形状」：结论词 或 数字（数字常常就是问题要的那个槽位）。
func answerish(t string) bool {
	low := strings.ToLower(t)
	for _, m := range answerMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	for _, r := range t {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return false
}

// pickSentence 在一条事件里挑最贴问题的那一句：词面重叠最高者胜，全不重叠就取开头。
//
// 为什么要切句：一条事件常是"结论 + 一堆表格"，整条塞进 1200 B 的块里，前面两行就吃光了预算；
// 而模型要的是那句结论。切句用中文句读 + 表格行首，切不动就整条截断（不硬拆）。
func pickSentence(text, query string) string {
	qb := map[string]bool{}
	for _, b := range strings.Fields(store.Bigrams(store.Normalize(query))) {
		qb[b] = true
	}
	best, bestHit := "", 0
	for _, s := range splitSentences(text) {
		s = strings.TrimSpace(s)
		if utf8.RuneCountInString(s) < 12 {
			continue
		}
		hit := 0
		for _, b := range strings.Fields(store.Bigrams(store.Normalize(s))) {
			if qb[b] {
				hit++
			}
		}
		if hit > bestHit {
			best, bestHit = s, hit
		}
	}
	if bestHit == 0 {
		best = firstLine(text, 300)
	}
	return oneLineText(best, 220)
}

// splitSentences 按句读与表格行切句（只切，不改内容）。
func splitSentences(text string) []string {
	f := func(r rune) bool {
		switch r {
		case '。', '！', '？', '\n', '；', ';':
			return true
		}
		return false
	}
	return strings.FieldsFunc(text, f)
}

// cosine 两个等长向量的余弦。
func cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		na += x * x
		nb += y * y
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

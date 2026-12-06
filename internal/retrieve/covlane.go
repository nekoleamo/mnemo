package retrieve

// 会话级覆盖 lane（T6）：按「会话里出现过几个查询实词」直接建候选，
// 专治"真值里的词散在不同事件、事件级 AND 永远招不回来"这一类（bench-tuning §129.5 的 A 类缺口）。
//
// 为什么现有通道救不了（2026-12-01 逐条归因，§129）：
//   - 词法路是**事件级** AND：真值会话提到 A 和 B、但没有哪一条事件同时含两者 → 一条都不进池；
//   - OR 兜底只在"AND 全空"时触发，这类查询 AND 有一堆命中，轮不到它；
//   - 覆盖率打分（`MNEMO_COV_SCORE_W`）只对**已经进池**的会话打折，进不了池的它管不着；
//   - 扩头部名额（`COV_SCORE_TOP` 40→400）零收益 —— 那批会话根本不在会话分组里。
//
// 关键约束（成本与收益的分界线，§129.5/§129.6 实测）：
//   - **只做稀有词查询**。稀有词（`conflicts` 46 个会话、`esp32s3` 7 个）的 FTS 会话集合查询
//     只要 0.0~0.1 ms，覆盖满分的会话只有 12~15 个 → 真值在覆盖序 #2~#8，捞得回来；
//     泛词（`agent`/`users` ≈ 470 个会话、52~61 ms）覆盖满分的占全库 22%~63% —— 词面手段
//     在数学上就没有区分度，那批（B 类）**必须放弃**，所以有 `MNEMO_COV_LANE_MAX` 这道规模闸。
//   - **只按覆盖比例折价进池**，不碰名次、不进头部：它提供的是"候选"，排序仍由主链路决定。

import (
	"context"
	"strings"
)

// covLaneW 覆盖率 lane 的权重（默认 0 = 关闭；0.06 约等于一条 RRF 路的贡献量级）。
func covLaneW() float64 {
	w := envFloat("MNEMO_COV_LANE_W", 0)
	if w < 0 {
		return 0
	}
	return w
}

// covLane 返回「覆盖了 ≥2 个查询实词」的会话及其折价分数。没命中闸门 / 词太泛 / 出错时返回 nil
// （lane 是加分项，任何异常都不该让召回失败）。
func (r *Recaller) covLane(ctx context.Context, query, norm string) map[string]float64 {
	w := covLaneW()
	if w <= 0 || !covScoreOK(query, norm) {
		return nil
	}
	terms := contentTerms(norm)
	if len(terms) < 2 {
		return nil
	}
	maxSet := envInt("MNEMO_COV_LANE_MAX", 64)
	// 先用**最稀有**的词把候选压到最小集合：稀有词 0.0~0.1 ms，泛词 52~61 ms 且注定超阈值。
	// 判稀有度不能靠 `strings.Fields` 顺序（词序与稀有度无关），所以逐个查、边查边收最紧的集合。
	var smallest []string
	for _, t := range terms {
		sids, err := r.sessionsWithTerm(ctx, t)
		if err != nil {
			return nil // 失败一律放行
		}
		if len(sids) == 0 {
			return nil // 有一个词全库都没有 → 这条查询不可能有"覆盖 ≥2 词"的有意义候选
		}
		if smallest == nil || len(sids) < len(smallest) {
			smallest = sids
		}
		if len(smallest) > maxSet {
			return nil // 已经确定这条查询是泛词类（B 类），别再查后面的词
		}
	}
	if len(smallest) == 0 || len(smallest) > maxSet {
		return nil
	}
	cov, err := r.sessionCoverage(ctx, terms, smallest, nil)
	if err != nil {
		return nil
	}
	// 最低覆盖比例：0.5（≥2 词）是默认口径；调到 1.0 就只收"查询里的词每个都提到"的会话 ——
	// 实测这一档才是噪声与证据的分界（部分覆盖的那批进来只挤名额，见 §132）。
	minCov := envFloat("MNEMO_COV_LANE_MIN", 0.5)
	out := make(map[string]float64, len(cov))
	for sid, c := range cov {
		if c < minCov || c*float64(len(terms)) < 2 {
			continue
		}
		out[sid] = w * c
	}
	return out
}

// sessionsWithTerm 全库里"正文出现过这个词"的会话（走 FTS 索引，不是全表扫）。
//
// 为什么用 `events_fts` 而不是 `text_norm LIKE`：LIKE 要扫 227997 行的正文（实测 40~60 ms），
// 而 FTS 对稀有词是 0.0~0.1 ms（§129.6）。代价是匹配口径变成"整词"而不是"子串" ——
// 对英文实词正好（contentTerms 只产出整词）。
func (r *Recaller) sessionsWithTerm(ctx context.Context, term string) ([]string, error) {
	match := strings.TrimSpace(phraseQuery(term))
	if match == "" {
		return nil, nil
	}
	rows, err := r.db.R().QueryContext(ctx, `SELECT e.session_id FROM events_fts f
		JOIN events e ON e.id = f.rowid
		WHERE events_fts MATCH ?1 GROUP BY e.session_id`, match)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		out = append(out, sid)
	}
	return out, rows.Err()
}

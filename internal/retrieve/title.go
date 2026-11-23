package retrieve

import (
	"context"
)

// 会话标题伪文档通道（v9）：复述类召回的第三条路。
//
// 为什么需要它：事件级 FTS 要求查询词在正文里出现过；合成问靠"预先写好的问法"补这一层，
// 但那一族已经实测到头（见 docs/方法-评测与调参.md §三）。标题是另一回事 ——
// 它是"这件事是什么"的人话摘要，与用户事后复述的用词天然更接近。
//
// 实测（Plan/22-记忆系统开源/mnemo-伪文档FTS-可行性结论.md）：
//   - 孤立通道（只用标题）：复述 hit@1 15 → 23
//   - 朴素 RRF 融合：复述 27 但**精确集 −29**（稀释强词法路，老坑）
//   - **加查询类闸门后**：复述 15 → 26，其余各套一条不掉
//
// 所以这条通道必须带闸门：只有"人话式中文提问"才查它。

// chineseProseQuery 闸门：纯中文、够长、不带路径/命令/符号。
//
// 为什么按查询特征而不是"词法候选够不够"：实测 top1 分数的分布在复述题与精确题之间
// 完全重叠（p90 0.0639 vs p50 0.0639），用分数或候选数做闸门分不开；
// 而这两类查询的字面形态差别极大（复述是纯中文长句，精确题带路径/命令/英文标识符）。
func chineseProseQuery(norm string) bool {
	if norm == "" {
		return false
	}
	cjk, ascii := 0, 0
	for _, r := range norm {
		switch {
		case r >= 0x3400 && r <= 0x9fff, r >= 0xf900 && r <= 0xfaff:
			cjk++
		case r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'):
			ascii++
		case r == '/' || r == '\\' || r == '_' || r == '=' || r == '(' || r == ')' || r == '$' || r == '`':
			return false // 路径/命令/代码形状：不启用（精确集就是这一类）
		}
	}
	return cjk >= 8 && ascii <= 2
}

// titleHits 标题伪文档通道：查询命中标题的会话 ID 与加分（RRF 名次分，与其它通道同量纲）。
//
// 两条 SQL（unicode61 词路 + CJK bigram 路）与合成问通道同形：RRF 只认名次，
// bm25 分数在不同表之间不可比。
// 注意：这个名字与事件级的 `titleHits`（标题包含查询词的先验加分，`MNEMO_PRIOR_TITLE`）
// 是两件事 —— 那个是给**已有事件候选**加分，这个是独立的 FTS 通道、能自己捞回会话。
func (r *Recaller) titleLaneHits(ctx context.Context, norm string) map[string]int {
	out := map[string]int{}
	if envFloat("MNEMO_PRIOR_TITLE_LANE", 1.0) == 0 || norm == "" {
		return out // 0 = 整条通道关掉（重排处也按这个名字判断）
	}
	// 闸门（默认开）：关掉它可做消融，但精确集会掉（见文件头实测）
	if envInt("MNEMO_TITLE_LANE_GATE", 1) == 1 && !chineseProseQuery(norm) {
		return out
	}
	// 表不存在（老库未迁移）或没建过：当没这一路 —— 不报错、不加延迟
	r.titleOnce.Do(func() {
		r.titleHas = r.db.HasSessionTitles()
	})
	if !r.titleHas {
		return out
	}
	// 通道自己的候选上限：@1 精度约 1/3（22/60），所以只交出头几条让重排去用。
	topN := envInt("MNEMO_TITLE_LANE_TOP", 20)
	if topN <= 0 {
		topN = 20
	}
	type laneSQL struct{ sql, arg string }
	var lanes []laneSQL
	if a := wordQueryJoin(norm, false); a != "" {
		lanes = append(lanes, laneSQL{`SELECT t.session_id FROM session_titles_fts f
			JOIN session_titles t ON t.rowid = f.rowid
			WHERE session_titles_fts MATCH ?1 ORDER BY f.rank LIMIT 200`, a})
	}
	if a := bigramOR(norm); a != "" {
		lanes = append(lanes, laneSQL{`SELECT t.session_id FROM session_titles_fts f
			JOIN session_titles t ON t.rowid = f.rowid
			WHERE session_titles_fts MATCH ?1 ORDER BY f.rank LIMIT 200`, a})
	}
	for _, ln := range lanes {
		rows, err := r.db.R().QueryContext(ctx, ln.sql, ln.arg)
		if err != nil {
			continue
		}
		rank := 0
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				rows.Close()
				return out
			}
			rank++
			if rank > topN {
				break
			}
			if prev, ok := out[sid]; !ok || rank < prev {
				out[sid] = rank // 两条 SQL（词路 + bigram 路）取更好的名次
			}
		}
		rows.Close()
	}
	return out
}

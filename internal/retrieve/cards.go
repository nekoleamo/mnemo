package retrieve

import (
	"context"

	"github.com/nekoleamo/mnemo/internal/store"

	// 别名 proj：这些函数有个同名的 `project string` 参数（查询用的项目名）
	proj "github.com/nekoleamo/mnemo/internal/project"
)

// 卡路（cards）的默认权重与下限。
//
// 为什么权重比笔记低（0.4）：卡是**会话自己的**摘要，它命中的语义与事件路高度重叠
// （事件路已经在同一批会话上打分）。卡的价值是"整段话没词面重叠、但摘要里有"的那类
// 复述查询；权重大了就会变成"同一批会话被算了两次"，把精确命中挤掉。
//
// 扫参口径（docs/bench-tuning.md §45）：
//
// **默认 0 = 关**。实测（docs/bench-tuning.md §45，482 会话）：
//
//	w=0     needles 671/677/677 · 复述 14/26/40 · xling 67/69/69 · p50 16/21 ms
//	w=0.25  needles 663/677/677 · 复述 14/26/40 · xling 68/69/69 · p50 23/22 ms
//	w=0.15  needles 671/677/677 · 复述 12/21/35 · xling 68/69/69 · p50 23/15 ms
//
// 结论：卡路是个 **tradeoff 而不是升级**。无条件开能救回复述（@1 12→14、@8 34→40），
// 但代价是精确集掉 8 条（needles 671→663）与 +5 ms；两条和 683 → 677 净减。
// 统一门（只在词法路饿着时算）把两头都抹平（复述回到 12/21/35）—— 没收益。
// 所以默认关；要开就 `MNEMO_PRIOR_CARD=0.25` 且别开统一门，并接受 needles −8。
// 卡的真正价值在**展示层**：注入用卡的结论代替事件切片（cmd/mnemo/inject.go），
// 以及未来 listwise 重排的输入。别的语料要试，照 docs/bench-tuning.md §45 的口径量，
// 且**必须同时报两侧**。
const cardDefaultW = 0

// cardMinCosine 进结果的覆盖率下限（与笔记同一道闸：兜"像人话但不是这件事"）。
const cardMinCosine = 0.10

// cardHits 卡路：查询在会话卡（title + digest + keywords）上的覆盖率。
//
// 返回 **真实会话 id** 的加分表（不是伪会话）：卡描述的就是那个会话，
// 它应该加强已有候选，而不是造出一个新的冒名会话。
func (r *Recaller) cardHits(ctx context.Context, norm, project string, evN int) map[string]float64 {
	weak := envInt("MNEMO_CARD_WEAK", 20)
	out := map[string]float64{}
	w := envFloat("MNEMO_PRIOR_CARD", cardDefaultW)
	if w == 0 || norm == "" {
		return out
	}
	// 随机串切出来的高频 2 字块会撞上任何一张卡（与笔记/页/合成问同一道闸）。
	if envInt("MNEMO_CARD_GATE", 1) == 1 && !r.synthEligible(norm) {
		return out
	}
	// 只在**词法路饿着**时才算（weakEvents 由调用方给出）。
	// 实测：无条件开卡路会让 needles-950 的 hit@1 从 671 掉到 663、p50 16→23 ms ——
	// 卡是整段摘要，跟"报错原文/路径"这类精确查询结构性抢名次，而这类查询恰恰
	// 词法路候选很足，根本不需要卡。复述类查询则一条事件都命中不到，正是卡该出手的地方。
	if weak > 0 && evN >= weak {
		return out
	}
	qtokens := queryTokens(norm)
	if len(qtokens) == 0 {
		return out
	}
	ids := r.cardCandidates(ctx, norm)
	if len(ids) == 0 {
		return out
	}
	cards, err := r.db.CardsByIDs(ids)
	if err != nil {
		return out
	}
	off := envFloat("MNEMO_CARD_OFFPROJECT", 0.6)
	identPenalty := envFloat("MNEMO_CARD_IDENT", 0.6)
	if identPenalty != 1 && hasIdentToken(norm) {
		// 卡是摘要，不带完整路径；带路径/标识符的查询本来就该由事件路的
		// trgm/fts 精确命中赢（与笔记降权同一条规则，但卡降得轻一点）。
		w *= identPenalty
	}
	minCos := envFloat("MNEMO_CARD_MIN", cardMinCosine)
	for _, c := range cards {
		_, cos := noteScore(qtokens, ftsTokens(store.Bigrams(store.Normalize(c.Text))))
		if cos < minCos {
			continue
		}
		score := w * cos
		if project != "" && c.Project != "" && !proj.Same(c.Project, project) && off != 1 {
			score *= off
		}
		out[c.SessionID] = score
	}
	return out
}

// cardCandidates 两路 FTS（整词 / CJK bigram）取卡 id，各 LIMIT 200。
func (r *Recaller) cardCandidates(ctx context.Context, norm string) []int64 {
	lanes := []struct{ sql, arg string }{}
	if a := wordQueryJoin(norm, true); a != "" {
		lanes = append(lanes, struct{ sql, arg string }{`SELECT rowid FROM cards_fts
			WHERE cards_fts MATCH ?1 ORDER BY rank LIMIT 200`, a})
	}
	if a := bigramOR(norm); a != "" {
		lanes = append(lanes, struct{ sql, arg string }{`SELECT rowid FROM cards_fts
			WHERE cards_fts MATCH ?1 ORDER BY rank LIMIT 200`, a})
	}
	seen := map[int64]struct{}{}
	var ids []int64
	for _, ln := range lanes {
		rows, err := r.db.R().QueryContext(ctx, ln.sql, ln.arg)
		if err != nil {
			continue // v15 之前的老库：当没这一路
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return ids
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		rows.Close()
	}
	if len(ids) > 400 {
		ids = ids[:400]
	}
	return ids
}

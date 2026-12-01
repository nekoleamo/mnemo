package retrieve

import (
	"context"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 结论行（R1b，2026-12-01）：只给**已经被命中的会话**补一条它自己的结论。
//
// 为什么是"补充"而不是"候选"（R1 的教训，bench-tuning §139）：
// R1 用语义把"全库最像的结论"顶进注入 —— 结论能捞到真值会话 12/58，但 39/58 是**错会话的
// 错结论**；对注入来说这比片段更糟（片段让模型自己判断，结论行会被当成定论），而且一句结论
// 挤掉两条片段的空间，注入会话命中 45/58 → 43/58。
//
// 所以这里换约束：**结论只能来自"这条会话自己"**，绝不把新会话拉进候选。
// 错误面因此缩小到"这条会话的事实抽取说错了"（抽取质量问题，不是召回问题）。
// 实测（§140）：注入会话命中 45/58 不动、结论来自真值会话 13/58（精度 50%，R1 是 24%）、
// 字节 +25 B；命中会话有事实时才多付一次 embedding（≈25 ms）。
//
// 旋钮 `MNEMO_PRIOR_FACT` 默认 0.3（开），设 0 = 完全回滚（连 embedding 都不发）。
func (r *Recaller) FactLines(ctx context.Context, query string, hits []Hit) map[string]string {
	if envFloat("MNEMO_PRIOR_FACT", 0.3) == 0 || len(hits) == 0 {
		return nil
	}
	// 只给头部几条真实会话补：注入本来只展示 2~3 条，后面的连摘要都没有。
	limit := envInt("MNEMO_FACT_TOP", 3)
	sids := make([]string, 0, len(hits))
	for _, h := range hits {
		if h.SessionID == "" || isPseudoID(h.SessionID) {
			continue
		}
		sids = append(sids, h.SessionID)
		if len(sids) >= limit {
			break
		}
	}
	if len(sids) == 0 {
		return nil
	}
	facts, err := r.db.ActiveFactsOfSessions(sids)
	if err != nil || len(facts) == 0 {
		return nil // 这几条会话没有结论：不付 embedding 的钱
	}
	set, err := r.factVectorModel()
	if err != nil || set.N() == 0 {
		return nil // 没建索引（`mnemo fact index`）就静默不补
	}
	emb := r.embedder()
	if emb == nil {
		return nil
	}
	vecs, err := emb.Embed(ctx, []string{query})
	if err != nil || len(vecs) != 1 || len(vecs[0]) != set.Dim {
		return nil
	}
	scored := set.Top(vecs[0], envFloat("MNEMO_FACT_MIN", 0.6), 32)
	if len(scored) == 0 {
		return nil
	}
	// 只认"属于这些会话"的事实，每条会话留最像的那一条。
	byID := make(map[int64]store.Fact, len(facts))
	for _, fs := range facts {
		for _, f := range fs {
			byID[f.ID] = f
		}
	}
	out := map[string]string{}
	bestCos := map[string]float64{}
	for _, sc := range scored {
		id, err := strconv.ParseInt(sc.ID, 10, 64)
		if err != nil {
			continue
		}
		f, ok := byID[id]
		if !ok {
			continue
		}
		claim := strings.TrimSpace(f.Claim)
		if claim == "" {
			continue
		}
		if cur, seen := bestCos[f.SessionID]; seen && cur >= sc.Score {
			continue
		}
		bestCos[f.SessionID] = sc.Score
		out[f.SessionID] = claim
	}
	return out
}

// factVectorModel 懒加载事实向量（进程内只读一次；重建后重启生效）。
//
// 与会话向量同一道"模型必须一致"的检查：拿新模型算的查询向量去比老向量，
// 是"看起来能跑但结果没意义"，这种必须整条路关掉而不是静默降分。
func (r *Recaller) factVectorModel() (*store.FactVectorSet, error) {
	r.factVecOnce.Do(func() {
		want := ResolveEmbed(r.db).Model
		set, err := r.db.LoadFactVectors(want)
		if err != nil {
			r.factVec, r.factVecErr = nil, err
			return
		}
		r.factVec = set
	})
	return r.factVec, r.factVecErr
}

package retrieve

import (
	"context"
	"fmt"
	"os"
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
	return r.FactLinesAt(ctx, query, hits, 0)
}

// FactLinesAt 同 FactLines，但 asOf > 0 时只取那一刻为真的事实（P5，与 `fact ls --at` 同口径）。
func (r *Recaller) FactLinesAt(ctx context.Context, query string, hits []Hit, asOf int64) map[string]string {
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
	// asOf > 0 只查 as-of 口径（以前先查一遍 Active 再覆盖，注入热路径白打一条 SQL，2026-12-29 审计）。
	var facts map[string][]store.Fact
	var err error
	if asOf > 0 {
		facts, err = r.db.FactsOfSessionsAt(sids, asOf)
	} else {
		facts, err = r.db.ActiveFactsOfSessions(sids)
	}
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
		out[f.SessionID] = r.factQuote(f, claim)
	}
	return out
}

// factQuote 结论行的正文：**优先用出处事件的原文句子**，拿不到再退回模型改写句。
//
// 为什么这么改（bench-tuning §142）：期望事实在真值会话的事件里 57/58 都能逐字找到，
// 但注入里只出现 1/58 —— 因为 fact.claim 是模型改写的，与原文不重合，模型看到的永远是
// 一份"二手结论"。而 fact 本来记着 `event_ids`（出处）：实测 30/58 的出处事件正文里
// 就逐字写着那句期望事实。所以结论行改成"引用原文里最贴 claim 的那一句"，既保真又可核对。
//
// 挑句用 bigram 重合（与召回侧同一套归一化），阈值 0.35：低了会挑到无关句，
// 高了会在 claim 被改写太多时白退。挑不到就退回 claim —— 宁可给二手结论，也别给错句。
func (r *Recaller) factQuote(f store.Fact, claim string) string {
	ids := parseIDList(f.EventIDs)
	if len(ids) == 0 {
		return claim
	}
	claimBig := store.Bigrams(store.Normalize(claim))
	if claimBig == "" {
		return claim
	}
	claimSet := map[string]bool{}
	for _, b := range strings.Fields(claimBig) {
		claimSet[b] = true
	}
	// 扫描**全部出处事件**（facts.event_ids 最多取 3 条）：一条事实常常从多条事件归纳而来，
	// 而"逐字写着这句结论"的那条不一定是第一条（实测只看 ids[0] 时 30/58 里只捞到一部分）。
	best, bestScore := "", 0.0
	for _, id := range ids {
		text, err := r.db.EventText(id)
		if err != nil || strings.TrimSpace(text) == "" {
			continue
		}
		for _, sent := range splitSentencesForQuote(text) {
			bigs := strings.Fields(store.Bigrams(store.Normalize(sent)))
			if len(bigs) == 0 {
				continue
			}
			// 方向很重要：要的是"**这一句**的内容有多少被 claim 覆盖"（句子 ⊆ claim），
			// 而不是"claim 有多少被句子覆盖" —— 后者对长 claim + 短原句永远算不过阈值
			// （实踩：`workbuddy-manager 是账号池运维面板…` 对原句 `这是个「账号池运维面板」…`
			// 只有 0.24，于是永远退回二手改写句）。
			hit := 0
			for _, b := range bigs {
				if claimSet[b] {
					hit++
				}
			}
			if s := float64(hit) / float64(len(bigs)); s > bestScore {
				best, bestScore = sent, s
			}
		}
	}
	if envInt("MNEMO_FACT_DEBUG", 0) == 1 {
		fmt.Fprintln(os.Stderr, "factquote: bestScore=", bestScore)
	}
	if bestScore < 0.6 || best == "" {
		return claim
	}
	return best
}

// splitSentencesForQuote 按句末标点切句，**保留句末标点**并去掉 Markdown 装饰。
//
// 保留标点不是洁癖：注入里的结论行要能跟原文/评测集逐字对上（期望事实本身就带"。"），
// 切句时丢掉分隔符，`这是…源。` 就变成 `这是…源`，子串匹配立刻失败（实踩）。
func splitSentencesForQuote(text string) []string {
	var out []string
	var cur strings.Builder
	flush := func(term string) {
		s := cleanQuoteLine(cur.String())
		cur.Reset()
		if s != "" {
			out = append(out, s+term)
		}
	}
	for _, r := range text {
		switch r {
		case '\n':
			flush("")
		case '。', '！', '？', '；', '!', '?', ';':
			flush(string(r))
		default:
			cur.WriteRune(r)
		}
	}
	flush("")
	return out
}

// cleanQuoteLine 去掉 Markdown 装饰与行首的标题/列表符号。
//
// 出处事件常常是这种形状：`## 一句话  **这是个「账号池运维面板」，并非免费模型源。**`
// —— 不清理的话，注入里就会出现 `结论：**这是个…`（模型看到的是排版，不是结论）。
func cleanQuoteLine(s string) string {
	s = strings.TrimSpace(s)
	for _, m := range []string{"**", "__", "~~", "`", "*"} {
		s = strings.ReplaceAll(s, m, "")
	}
	s = strings.TrimLeft(s, "#>-·• 　")
	return strings.TrimSpace(s)
}

// parseIDList 解析 "12,34,56" 这种出处 id 列表。
func parseIDList(s string) []int64 {
	var out []int64
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		out = append(out, id)
		if len(out) >= 3 {
			break // 只用前三条出处：再多也只是同一条结论的不同落点
		}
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

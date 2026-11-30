package retrieve

// 「页通道」（P3-2，默认关）：查询命中一个页时，把该页的成员会话按页内 weight 补进头部。
//
// 为什么需要它（2026-11-30 实测，见 bench-tuning.md §118）：多证据问题的答案本来就散在
// 同一页的成员会话里，而现有召回把它当"一堆互不相关的会话"来排 ——
// 21 题 / 111 个真值会话里，**26% 压根没进候选池**、12% 卡在 9~40 名，
// 排序层能动的空间只有 +0.06（R@8 0.629 → 0.693，还得把 limit 抬到 12）。
//
// 默认开（2026-12-01 用户拍板）：闸门 3 词下八套召回集 + 两套注入**一位不动**，
// 而 multi-pages 的 R@8 0.63 → 0.78 —— 这不再是"只能给评测集加分"的通道，是真的多读到证据。
// 留一条开关（`MNEMO_PAGE_EXPAND=0`）是因为页匹配对"从页关键词造出来的"题天然容易
// （选对页 20/21），0.78 是这条路的上界，不是线上必然。任何一次语料/页算法改动后
// 都要先用八套集回归再谈保持默认开。

import (
	"context"
	"strings"
	"unicode/utf8"
)

func pageExpandOn() bool {
	return envInt("MNEMO_PAGE_EXPAND", 1) != 0
}

// pageExpand 在已排好的头部插入命中页的成员会话。
//
// 位置：hits 已定型（含重排）、文档尾还没挂的时候。插入点由 `MNEMO_PAGE_EXPAND_KEEP` 决定
// （默认保留前 2 名不动）：头部名次是"这条会话本身真的回答了什么"的证据，比页的聚合更可靠。
//
// 闸门 `MNEMO_PAGE_EXPAND_MIN_TERMS=3` 是量出来的，不是拍的：
//   2 → R@8 0.85，但 en-80 hit@8 54→50、en-holdout 50→45、needles 642→640（抢了真答案的名额）；
//   3 → R@8 **0.78**，八套召回集与两套注入**一位不动**；
//   4 → R@8 0.70（闸门太严，多证据题问不到页）。
// 三个词才落页的闸门把"泛词查询（en-80/en-holdout 那种）"挡在外面 —— 那批题丢分正是从这儿来的。
func (r *Recaller) pageExpand(ctx context.Context, query string, hits []Hit, opt Options, st *Stats) []Hit {
	if !pageExpandOn() || len(hits) == 0 || opt.Mode == string(ModeInject) {
		return hits
	}
	minTerms := envInt("MNEMO_PAGE_EXPAND_MIN_TERMS", 3)
	keep := envInt("MNEMO_PAGE_EXPAND_KEEP", 2)
	if keep > len(hits) {
		keep = len(hits)
	}
	terms := pageMatchTerms(query)
	if len(terms) < minTerms {
		return hits // 只有一个实词的查询匹配页太随意
	}
	pages, err := r.db.PageMatchCandidates()
	if err != nil || len(pages) == 0 {
		return hits
	}
	bestID, bestScore := int64(0), 0
	for _, p := range pages {
		hay := strings.ToLower(p.Question + " " + p.Keywords)
		sc := 0
		for _, t := range terms {
			if strings.Contains(hay, t) {
				sc++
			}
		}
		if sc > bestScore {
			bestID, bestScore = p.ID, sc
		}
	}
	if bestScore < minTerms {
		return hits
	}
	var want []string
	for _, p := range pages {
		if p.ID == bestID {
			want = p.Members
			break
		}
	}
	have := make(map[string]struct{}, len(hits))
	for _, h := range hits {
		have[h.SessionID] = struct{}{}
	}
	var add []string
	for _, sid := range want {
		if _, ok := have[sid]; ok {
			continue
		}
		add = append(add, sid)
	}
	if len(add) == 0 {
		return hits
	}
	extra, err := r.hydrate(ctx, add, make(map[string]int64, len(add)), opt.Snippet, query)
	if err != nil || len(extra) == 0 {
		return hits
	}
	// 补充条目的分数：借"插入点之前那条"的分数（它们是同一条证据链上的会话，
	// 但本身没有自己的打分 —— 给 0 会让上层排序/展示把它们当噪声）。
	base := 0.0
	if keep > 0 {
		base = hits[keep-1].Score * 0.9
	}
	for i := range extra {
		extra[i].Score = base
		extra[i].Lanes = append(extra[i].Lanes, "page_expand")
	}
	out := make([]Hit, 0, len(hits)+len(extra))
	out = append(out, hits[:keep]...)
	out = append(out, extra...)
	out = append(out, hits[keep:]...)
	st.Cands["page_expand"] = len(extra)
	return out
}

// pageMatchTerms 页匹配用的词：按非字母数字/非汉字切，丢掉 2 rune 以下的与重复项。
func pageMatchTerms(q string) []string {
	var out []string
	seen := map[string]struct{}{}
	var cur strings.Builder
	flush := func() {
		s := strings.ToLower(cur.String())
		cur.Reset()
		if utf8.RuneCountInString(s) < 2 {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, r := range q {
		isAlnum := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		isHan := r >= 0x4e00 && r <= 0x9fff
		if isAlnum || isHan {
			cur.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return out
}

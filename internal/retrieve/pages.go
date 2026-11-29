package retrieve

import (
	"context"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"

	// 别名 proj：这些函数有个同名的 `project string` 参数（查询用的项目名）
	proj "github.com/nekoleamo/mnemo/internal/project"
)

// pagePrefix 页在召回结果里的伪会话 ID 前缀（与 note: 同构，`page:3` 不会撞真实会话）。
//
// 为什么页也走会话级排序：页的成员就是会话，命中一页时用户要的正是"那几条会话"；
// 复用同一套聚合/预算裁剪，页就能和会话一起参与裁剪，而不是又造一套输出格式。
const pagePrefix = "page:"

// PageSessionID 页 id → 伪会话 ID。
func PageSessionID(id int64) string { return pagePrefix + strconv.FormatInt(id, 10) }

// pageID 伪会话 ID → 页 id（不是页返回 0）。
func pageID(sid string) int64 {
	if !strings.HasPrefix(sid, pagePrefix) {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(sid, pagePrefix), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// pageDefaultW 页路的默认权重。
//
// 默认 0 = **关闭**，这是故意的：先把页层建起来、能手工写、能量分，
// 再决定它值多少权重。这个项目已经有过两次"想当然加一路通道、实测零收益"的记录
// （伪文档 §24、抽取式伪页 §26），页层不该重犯。
// 实测（v2 无泄漏 8 题 + 全量评测集）：
//   - 聚类页（source=cluster）参与打分 = 纯负收益（精确集 hit@1 859→849→812），已硬性跳过；
//   - 手写页参与打分 = hit@k **中性**（859/887/895 一动不动），因为"页回答了问题"
//     和"期望会话排到前 k"是两件事 —— 页的价值要用模型打分（评委口径）量，不能只看 hit@k。
//
// 默认 0.25：中性但保留，让"有人真的写了页"这件事立刻生效。
const pageDefaultW = 0.25

// pageMinCosine 进结果的余弦下限（与笔记同一道闸）。
const pageMinCosine = 0.05

// pageHits 页路：命中 pages_fts 的页 → 伪会话 ID 与得分。
//
// 与笔记路的区别只有一个：**页的成员会话也一起加分**（低权重），
// 因为"命中一页"意味着"这一串会话都与问题相关"。但成员加分必须很轻：
// 页的摘要本身是二手的，成员会话是原始材料，不能让它盖过真正被词法命中的会话。
func (r *Recaller) pageHits(ctx context.Context, norm, project string) map[string]float64 {
	out := map[string]float64{}
	w := envFloat("MNEMO_PRIOR_PAGE", pageDefaultW)
	if w == 0 || norm == "" {
		return out
	}
	if envInt("MNEMO_PAGE_GATE", 1) == 1 && !r.synthEligible(norm) {
		return out
	}
	qtokens := queryTokens(norm)
	if len(qtokens) == 0 {
		return out
	}
	ids := r.pageCandidates(ctx, norm)
	if len(ids) == 0 {
		return out
	}
	pages, err := r.db.PagesByIDs(ids)
	if err != nil {
		return out
	}
	identPenalty := envFloat("MNEMO_PAGE_IDENT", 0.35)
	if identPenalty != 1 && hasIdentToken(norm) {
		w *= identPenalty
	}
	minCos := envFloat("MNEMO_PAGE_MIN", pageMinCosine)
	memberW := envFloat("MNEMO_PAGE_MEMBER", 0.3)
	// 聚类/抽取式派生的页（source=cluster）**永不参与召回打分**。
	//
	// 这是实测结论，不是洁癖：20 个聚类页进库后，页路权重 0.2/0.35 让精确集 hit@1
	// 859 → 849 → 812，而复述/无泄漏/notes 三套一动不动（零收益）。
	// 原因也清楚：聚类页的"标题"是 bigram 拼出来的（`windows · agent`），正文是会话标题的拼接，
	// 它对任何查询都只是"话题接近"，天生抢不到精确命中、也答不了具体问题。
	// 所以它们只做两件事：`mnemo page ls` 里可浏览（整理素材），以及 `page show` 里可读内容。
	// 2026-11-24 删掉 MNEMO_PAGE_CLUSTER 开关：留一个"能打开坏东西"的旋钮没有价值，
	// 只会让后来的人以为它可能是对的。
	for id, p := range pages {
		if p.Source == "cluster" {
			continue
		}
		_, cos := noteScore(qtokens, ftsTokens(store.PageBigram(p)))
		if cos < minCos {
			continue
		}
		score := w * cos
		if project != "" && !proj.Same(p.Project, project) && p.Project != "*" {
			score *= envFloat("MNEMO_PAGE_OFFPROJECT", 0.6)
		}
		out[PageSessionID(id)] = score
		// 成员会话：轻加分，且不与页自身同分（页本身才是"答案"，会话是下钻目标）
		if memberW > 0 {
			for _, sid := range p.Sessions {
				if cur, ok := out[sid]; !ok || cur < score*memberW {
					out[sid] = score * memberW
				}
			}
		}
	}
	return out
}

// pageCandidates 取候选页（有界 200）。页数量本来就少（几十到几百），
// 所以直接用 FTS 的 rank 取前 200 就够，不再做第二段过滤。
func (r *Recaller) pageCandidates(ctx context.Context, norm string) []int64 {
	args := []struct{ sql, arg string }{}
	if a := wordQueryJoin(norm, true); a != "" {
		args = append(args, struct{ sql, arg string }{`SELECT rowid FROM pages_fts
			WHERE pages_fts MATCH ?1 ORDER BY rank LIMIT 200`, a})
	}
	if a := bigramOR(norm); a != "" {
		args = append(args, struct{ sql, arg string }{`SELECT rowid FROM pages_fts
			WHERE pages_fts MATCH ?1 ORDER BY rank LIMIT 200`, a})
	}
	seen := map[int64]struct{}{}
	var ids []int64
	for _, ln := range args {
		rows, err := r.db.R().QueryContext(ctx, ln.sql, ln.arg)
		if err != nil {
			continue // v10 之前的老库：当没这一路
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
	if len(ids) > 200 {
		ids = ids[:200]
	}
	return ids
}

// hydratePages 把页伪会话补成 Hit。文本是摘要首段 + 成员数，
// 让用户在召回结果里就能判断"这页是不是我要的"，再去 `mnemo page show` 下钻。
func (r *Recaller) hydratePages(ctx context.Context, ids []int64, snippet int) (map[string]Hit, error) {
	out := map[string]Hit{}
	if len(ids) == 0 {
		return out, nil
	}
	pages, err := r.db.PagesByIDs(ids)
	if err != nil {
		return nil, err
	}
	for id, p := range pages {
		text := strings.TrimSpace(p.ContentMD)
		if text == "" {
			text = p.Keywords
		}
		if snippet > 0 && len(text) > snippet {
			text = trimBrokenTail(text[:snippet])
		}
		if n := len(p.Sessions); n > 0 {
			text = strings.TrimSpace(text + "（覆盖 " + strconv.Itoa(n) + " 个会话）")
		}
		out[PageSessionID(id)] = Hit{
			SessionID: PageSessionID(id),
			Project:   p.Project,
			Title:     p.Question,
			StartedAt: p.UpdatedAt,
			Event:     EventHit{Kind: "page", Text: text},
		}
	}
	return out, nil
}

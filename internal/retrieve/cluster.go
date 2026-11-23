package retrieve

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/project"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 零模型页派生：会话 → 簇 → 页。
//
// 算法选 greedy leader clustering（不选 k-means / 层次聚类）：
//   - 会话数量千级、k=64 维，k-means 要迭代十几轮且要给 k；而"一个簇一个主题"这件事
//     本身就要求**簇的数量由数据决定**，不是人拍。
//   - leader clustering 单遍、确定性（顺序由会话 id 定）、O(n·簇数)，几百毫秒跑完。
//   - 缺点是贪心顺序敏感。缓解：先按"信息量"（事件数）降序，长会话先成为领袖 ——
//     长会话更可能是主线，短会话是它的分支。这与人对"这几段是一件事"的直觉一致。
//
// 为什么不给簇起"主题词"以外的摘要：摘要生成要读文本，读文本就要模型（pro 档的事）。
// 零模型这版的摘要 = 簇内代表会话的提纲（outlineDigest 已有的那套），
// `source=cluster` 明确标出来，用户在 `page ls` 里一眼能看出"这是机器聚的，不是人写的"。

// ClusterOpt 聚类参数。
type ClusterOpt struct {
	MinSize     int     // 一簇至少几个会话（默认 3）
	MaxPages    int     // 最多几页（默认 24）
	MaxSessions int     // 最多看多少个会话（默认 1200，按事件数降序取前 N）
	Threshold   float32 // 标题词 Jaccard 阈值（默认 0.25）
	WindowDays  int     // 时间窗天数（默认 14）：窗口外的会话不并簇
}

// ClusterPage 一簇 → 一页。
type ClusterPage struct {
	Question string
	Title    string
	Summary  string
	Keywords string
	Project  string
	Sessions []string
	Cos      float32 // 兼容字段（旧版是簇内平均余弦；新版分组没有这个概念）
}

// ClusterSessions 零模型把会话聚成"页"（不写库）。
//
// **不再用 LSA 向量**（2026-11-25 删）：截断 SVD 要 8 s 重建、42 MB 表，唯一消费者
// 就是这个函数，而页聚类根本不参与召回（pages.go 里 cluster 页被硬性跳过）。
// 换成"项目 + 时间窗 + 标题词重叠"三分量，规则可读、无需预计算、会话变了立刻反映。
//
// 分组规则（顺序即优先级）：
//  1. **项目**必须相同（跨项目的"同一件事"对人来说是两个主题）；
//  2. **时间窗**同桶（默认 14 天）：隔三个月的两个会话哪怕用词一样也是两段经历；
//  3. 桶内按标题词的 Jaccard 贪心并簇（阈值 0.25）：标题高度重叠才并，
//     否则宁可各自成簇（宁缺毋滥 —— 页的价值是"点进去是一件事"）。
//
// 与旧实现的差别：旧的是"语义近邻"，新的是"同一段时间、同一个项目、说的是同一批词"。
// clusterQuestion 派生页的身份问句：跟着这一簇的标题语言走（§64）。
// 中文簇问"这一簇（X）是什么？"，英文簇问 "What is this cluster (X)?" —— 页是会被人读的，
// 标签语言和内容语言错位时，英文簇的页看起来像模板没填。
func clusterQuestion(title string) string {
	if store.IsEnglishQuery(title) {
		return "What is this cluster (" + title + ")?"
	}
	return "这一簇（" + title + "）是什么？"
}

// 对"这个项目的构建惯例是什么"这类问题后者更贴题（页本来就不是语义检索单元）。
func ClusterSessions(db *store.DB, opt ClusterOpt) ([]ClusterPage, error) {
	if opt.MinSize <= 0 {
		opt.MinSize = 3
	}
	if opt.MaxPages <= 0 {
		opt.MaxPages = 24
	}
	if opt.MaxSessions <= 0 {
		opt.MaxSessions = 1200
	}
	if opt.Threshold <= 0 {
		opt.Threshold = 0.25
	}
	if opt.WindowDays <= 0 {
		opt.WindowDays = 14
	}
	meta, err := sessionClusterMeta(db)
	if err != nil {
		return nil, err
	}
	if len(meta) < opt.MinSize {
		return nil, nil
	}
	// 全局 df：用来算"这个词是不是到处都有"（没有它标题会是"是否·分析·当前"这种垃圾）
	gdf := globalTokenDF(meta)

	type sess struct {
		id      string
		project string
		title   string
		events  int
		ts      int64
		tokens  map[string]struct{}
	}
	rows, err := db.R().Query(`SELECT s.id, COALESCE(s.project,''), COALESCE(s.title,''), s.started_at,
		(SELECT COUNT(*) FROM events e WHERE e.session_id = s.id) FROM sessions s
		WHERE s.deleted_at IS NULL ORDER BY s.started_at DESC LIMIT ?1`, opt.MaxSessions)
	if err != nil {
		return nil, err
	}
	var all []sess
	for rows.Next() {
		var x sess
		if err := rows.Scan(&x.id, &x.project, &x.title, &x.ts, &x.events); err != nil {
			rows.Close()
			return nil, err
		}
		x.tokens = tokenSet(x.title)
		all = append(all, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 分桶：项目 + 时间窗。桶键要包含项目，否则跨项目会并在一起。
	type bucket struct {
		project  string
		sessions []*sess
	}
	buckets := map[string]*bucket{}
	var order []string
	for i := range all {
		x := &all[i]
		win := x.ts / (int64(opt.WindowDays) * 24 * 3600 * 1000)
		key := fmt.Sprintf("%s|%d", x.project, win)
		b, ok := buckets[key]
		if !ok {
			b = &bucket{project: x.project}
			buckets[key] = b
			order = append(order, key)
		}
		b.sessions = append(b.sessions, x)
	}

	type cluster struct {
		members  []*sess
		centroid map[string]int // 词 → 出现次数（并簇时的判据）
	}
	var clusters []*cluster
	for _, key := range order {
		b := buckets[key]
		for _, x := range b.sessions {
			best, bestJ := -1, 0.0
			for ci, c := range clusters {
				if len(c.members) > 0 && c.members[0].project != x.project {
					continue
				}
				j := jaccard(x.tokens, c.centroid)
				if j > bestJ {
					best, bestJ = ci, j
				}
			}
			if best >= 0 && bestJ >= float64(opt.Threshold) {
				clusters[best].members = append(clusters[best].members, x)
				for t := range x.tokens {
					clusters[best].centroid[t]++
				}
				continue
			}
			c := &cluster{members: []*sess{x}, centroid: map[string]int{}}
			for t := range x.tokens {
				c.centroid[t] = 1
			}
			clusters = append(clusters, c)
		}
	}

	// 大簇优先（大簇更像主线），取够 MaxPages
	sort.SliceStable(clusters, func(a, b int) bool {
		if len(clusters[a].members) != len(clusters[b].members) {
			return len(clusters[a].members) > len(clusters[b].members)
		}
		return clusters[a].members[0].id < clusters[b].members[0].id
	})
	var out []ClusterPage
	for _, c := range clusters {
		if len(c.members) < opt.MinSize {
			continue
		}
		if len(out) >= opt.MaxPages {
			break
		}
		// 簇内按事件数降序（长会话先摆）
		sort.SliceStable(c.members, func(a, b int) bool {
			if c.members[a].events != c.members[b].events {
				return c.members[a].events > c.members[b].events
			}
			return c.members[a].id < c.members[b].id
		})
		var sids, titles []string
		proj := map[string]int{}
		for _, m := range c.members {
			sids = append(sids, m.id)
			if m.title != "" {
				titles = append(titles, m.title)
			}
			if m.project != "" {
				proj[m.project]++
			}
		}
		title, keywords := clusterTitle(titles, gdf)
		cp := ClusterPage{
			Question: clusterQuestion(title),
			Title:    title,
			Keywords: keywords,
			Project:  projectName(dominantKey(proj)),
			Sessions: sids,
			Cos:      float32(opt.Threshold), // 兼容字段：新的分组没有"平均余弦"
		}
		cp.Summary = clusterSummary(cp.Title, titles, len(sids))
		out = append(out, cp)
	}
	return out, nil
}

// tokenSet 标题 → 词集合（与 clusterTitle 同一套切词，保证两边口径一致）。
func tokenSet(title string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, tok := range queryTokens(store.Normalize(title)) {
		if noisyToken(tok) {
			continue
		}
		out[tok] = struct{}{}
	}
	return out
}

// jaccard 词集合与簇质心（词 → 出现次数）的相似度。
//
// 质心按"出现过就算在集合里"，不按次数加权：一个词出现 10 次并不比 1 次更能代表
// "这是同一件事"（长会话天然重复多，加权会让长会话吞掉所有短会话）。
func jaccard(a map[string]struct{}, centroid map[string]int) float64 {
	if len(a) == 0 || len(centroid) == 0 {
		return 0
	}
	inter := 0
	for t := range a {
		if _, ok := centroid[t]; ok {
			inter++
		}
	}
	union := len(a) + len(centroid) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// clusterTitle 从簇内会话标题里找"最像主题"的词。
//
// 打分 = 簇内 df × log(1 + 总标题数/全局 df)：既要在这一簇里反复出现，
// 又要**不是到处都有的泛词**。只按簇内频次排会得到"是否·分析·当前"（§31 实测），
// 加上全局 df 之后真正的主题词（各项目名）才会浮上来。
func clusterTitle(titles []string, gdf map[string]int) (title, keywords string) {
	df := map[string]int{}
	for _, t := range titles {
		for _, tok := range queryTokens(store.Normalize(t)) {
			df[tok]++
		}
	}
	n := len(titles)
	total := len(gdf)
	if total < 1 {
		total = 1
	}
	type kv struct {
		k string
		v float64
	}
	var cand []kv
	for k, v := range df {
		if v < 2 && n > 4 {
			continue // 只出现一次的词不是"这一簇"的共同点（簇很小的时候放宽）
		}
		if noisyToken(k) {
			continue
		}
		g := gdf[k]
		if g <= 0 {
			g = 1
		}
		score := float64(v) * math.Log(1+float64(total)/float64(g))
		cand = append(cand, kv{k, score})
	}
	sort.Slice(cand, func(a, b int) bool {
		if cand[a].v != cand[b].v {
			return cand[a].v > cand[b].v
		}
		return cand[a].k < cand[b].k
	})
	var top []string
	for i := 0; i < len(cand) && i < 6; i++ {
		top = append(top, cand[i].k)
	}
	if len(top) == 0 {
		if len(titles) > 0 {
			return oneLineText(titles[0], 40), ""
		}
		return "未命名簇", ""
	}
	return strings.Join(top[:minInt(2, len(top))], " · "), strings.Join(top, " ")
}

// globalTokenDF 所有会话标题的 token → 出现在多少个标题里。
func globalTokenDF(meta map[string]sessionMeta) map[string]int {
	out := map[string]int{}
	for _, m := range meta {
		if m.title == "" {
			continue
		}
		seen := map[string]struct{}{}
		for _, tok := range queryTokens(store.Normalize(m.title)) {
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}
			out[tok]++
		}
	}
	return out
}

// projectName 项目路径 → 名字（'/Users/x/Documents/Working/mnemo' → 'mnemo'）。
// 召回里显示全路径没有信息量，人认的是目录名。
// `$HOME` 本身就是项目名的地方（会话在家目录里跑）一律当全局 '*' ——
// 否则半库的页都会标成用户名，等于没有项目维度。
// projectName 页的项目键。空值/家目录归一为 "*"（= 没有项目维度），其余交给 internal/project。
func projectName(p string) string {
	if n := project.Normalize(p); n != "" {
		return n
	}
	return project.All
}

// noisyToken 标题词的噪声闸：短西文（ok/pong/xing/27）、纯数字、常见虚词。
//
// 为什么用白名单式的"短就丢"而不是停用词表：停用词表永远不全（中文尤其），
// 而"主题词不会很短"是个稳定先验 —— `web`/`27b`/`tui` 这类 3 字符的确实会丢，
// 但它们通常也会以更长的形式出现在别的标题里（`web` 在摘要里仍会保留）。
func noisyToken(k string) bool {
	runes := []rune(k)
	if len(runes) < 2 {
		return true
	}
	ascii, digits, letters := true, 0, 0
	for _, r := range runes {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r > 127:
			ascii = false
		default:
			letters++
		}
	}
	if ascii {
		if digits == len(runes) {
			return true // 纯数字
		}
		if len(runes) < 4 {
			return true // ok/pong/xing/27b
		}
	}
	if !ascii && len(runes) < 3 {
		return true // 单个汉字或双字 bigram 太泛
	}
	return false
}

func clusterSummary(title string, titles []string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "由会话向量自动聚成的 %d 个会话（零模型，未人工确认）。主题词：%s。\n", n, title)
	if len(titles) > 0 {
		b.WriteString("代表会话：")
		for i, t := range titles {
			if i >= 3 {
				break
			}
			if i > 0 {
				b.WriteString(" / ")
			}
			b.WriteString(oneLineText(t, 48))
		}
	}
	return b.String()
}

type sessionMeta struct {
	project string
	title   string
	events  int
}

func sessionClusterMeta(db *store.DB) (map[string]sessionMeta, error) {
	out := map[string]sessionMeta{}
	rows, err := db.R().Query(`SELECT s.id, COALESCE(s.project,''), COALESCE(s.title,''),
		(SELECT COUNT(*) FROM events e WHERE e.session_id = s.id) FROM sessions s
		WHERE s.deleted_at IS NULL`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var m sessionMeta
		if err := rows.Scan(&id, &m.project, &m.title, &m.events); err != nil {
			return out, err
		}
		out[id] = m
	}
	return out, rows.Err()
}

func dominantKey(m map[string]int) string {
	best, n := "*", 0
	for k, v := range m {
		if v > n || (v == n && k < best) {
			best, n = k, v
		}
	}
	return best
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func oneLineText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

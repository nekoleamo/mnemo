package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/digest"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 零模型写页：把"一簇会话"变成一页，**不调任何模型**。
//
// 为什么这是默认（而 LLM 只是可选升级）：实测 20 簇用 Qwen3.5-Flash 写页是
// 73.5k 字符输入、193 s（并发 4）、0.0939 元、单页 p50 32 s。这笔钱不多，
// 但它把"能不能用"绑死在"有没有 API key"上 —— 与这个项目 base 档零模型的定位冲突。
//
// 抽取式写页的三块材料全是库里已有的派生数据：
//   1. 问题 ← session_queries 里的合成问（doc2query 生成的自然语言，5045 条）
//   2. 结论 ← notes（source_session 落在簇内的那些，人写/导入的真事实）
//   3. 过程 ← outlineDigest（提纲，零模型；向量层本来就在用它）
//   4. 涉及 ← 事件里的路径计数（谁改了什么文件，这是"页"最实用的一栏）
//
// 质量上限明确：它不会总结出"为什么"，只会把"什么/哪里/谁"摆整齐。
// 想得到"为什么"，用 `--writer llm`（读同一批材料，成本见上）。

// extractivePage 用纯 SQL + 提纲拼一页。返回 question/content/keywords。
func extractivePage(db *store.DB, c clusterForPage) (string, string, string) {
	var b strings.Builder

	// ---- 1. 标题：抽取式短语（见 pagetitle.go），抽不到才退回 bigram 拼串 ----
	asked := pickClusterQuestion(db, c) // 簇内最像的那条合成问：作为“这一页回答”写进正文
	question := extractivePageTitle(db, c)
	if question == "" {
		if t := strings.TrimSpace(c.Title); t != "" {
			question = t // bigram 拼串：名词串，比问句更像页题
		} else {
			question = asked
		}
	}
	if question == "" {
		question = c.Title + "（自动聚合）"
	}
	if asked != "" && asked != question {
		fmt.Fprintf(&b, "> 这一页回答：%s\n\n", oneLine(asked, 120))
	}

	// ---- 2. 过程：成员数 / 时间跨度 / 项目 ----
	fmt.Fprintf(&b, "## 这簇涉及\n%d 个会话", len(c.Sessions))
	if c.Span != "" {
		fmt.Fprintf(&b, "，时间跨度 %s", c.Span)
	}
	if projs := topProjects(db, c.Sessions, 3); len(projs) > 0 {
		fmt.Fprintf(&b, "，项目：%s", strings.Join(projs, " / "))
	}
	b.WriteString("。\n")

	// ---- 3. 结论：簇内会话上的笔记（真事实，非生成） ----
	if notes := notesOfSessions(db, c.Sessions, 6); len(notes) > 0 {
		b.WriteString("\n## 结论 / 决定\n")
		for _, n := range notes {
			fmt.Fprintf(&b, "- %s\n", oneLine(n, 200))
		}
	}

	// ---- 4. 涉及：路径计数（谁改了什么） ----
	if paths := topPaths(db, c.Sessions, 8); len(paths) > 0 {
		b.WriteString("\n## 涉及的文件 / 服务\n")
		for _, p := range paths {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}

	// ---- 5. 过程提纲：前 3 个会话的提纲（零模型，向量层本来就在用） ----
	b.WriteString("\n## 代表会话\n")
	n := 0
	for _, sid := range c.Sessions {
		if n >= 3 {
			break
		}
		title, _ := sessionBrief(db, sid)
		head := "· " + oneLine(title, 60) + "\n  "
		if d := digest.Outline(db, sid, head, 700); d != "" {
			b.WriteString(strings.TrimSpace(d) + "\n")
			n++
		}
	}

	b.WriteString("\n> 本页由 `mnemo page build` 零模型抽取生成（source=cluster），未经人工确认。\n")

	keywords := c.Keywords
	if keywords == "" {
		keywords = c.Title
	}
	return question, b.String(), keywords
}

// clusterForPage 抽取式写页需要的最小簇信息（避免把 retrieve.ClusterPage 的类型耦合进来）。
type clusterForPage struct {
	Title    string
	Keywords string
	Project  string
	Sessions []string
	Span     string
}

// pickClusterQuestion 从成员会话的合成问里挑一条最像这一簇的。
//
// 评分 = 与簇标题/bigram 的重合度 + 疑问句式加分 - 长度惩罚：
// doc2query 生成的问题本身就是"人会怎么问"，拿它当页的身份，
// 比 bigram 拼出来的 `windows · agent` 强得多（这是零模型能拿到的最好标题）。
func pickClusterQuestion(db *store.DB, c clusterForPage) string {
	want := map[string]struct{}{}
	for _, tok := range strings.Fields(store.Bigrams(store.Normalize(c.Title + " " + c.Keywords))) {
		want[tok] = struct{}{}
	}
	type cand struct {
		q     string
		score float64
	}
	var cands []cand
	seen := map[string]int{} // q → 出现在多少个成员会话里（代表性）
	for _, sid := range c.Sessions {
		rows, err := db.R().Query(`SELECT q FROM session_queries WHERE session_id = ? AND source = 'doc2query' LIMIT 8`, sid)
		if err != nil {
			continue
		}
		for rows.Next() {
			var q string
			if rows.Scan(&q) != nil {
				continue
			}
			q = strings.TrimSpace(q)
			if q == "" || len([]rune(q)) < 6 || len([]rune(q)) > 40 {
				continue // 太短没有信息量，太长不像"页的身份"
			}
			seen[q]++
			hit := 0
			for _, tok := range strings.Fields(store.Bigrams(store.Normalize(q))) {
				if _, ok := want[tok]; ok {
					hit++
				}
			}
			s := float64(hit)
			for _, marker := range []string{"为什么", "怎么", "哪个", "要不要", "如何", "是不是"} {
				if strings.Contains(q, marker) {
					s += 1.5
					break
				}
			}
			s -= float64(len([]rune(q))) / 60.0 // 同等命中下偏好短问题
			cands = append(cands, cand{q, s})
		}
		rows.Close()
	}
	// 代表性（几个会话都问过类似的问题）比"词面重合"更能说明这一簇的主题
	for i := range cands {
		cands[i].score += float64(seen[cands[i].q]-1) * 2
	}
	if len(cands) == 0 {
		return ""
	}
	sort.SliceStable(cands, func(a, b int) bool {
		if cands[a].score != cands[b].score {
			return cands[a].score > cands[b].score
		}
		return cands[a].q < cands[b].q
	})
	return cands[0].q
}

// notesOfSessions 簇内会话上的笔记（按创建时间倒序，最多 limit 条）。
//
// 这是页里**唯一有真值**的部分：笔记是人写/导入的结论，页只是把它们归档到一起。
func notesOfSessions(db *store.DB, sids []string, limit int) []string {
	if len(sids) == 0 {
		return nil
	}
	q := `SELECT text FROM notes WHERE source_session IN (?` + strings.Repeat(",?", len(sids)-1) + `)
		AND state = 'accepted' ORDER BY created_at DESC LIMIT ?`
	args := make([]any, 0, len(sids)+1)
	for _, s := range sids {
		args = append(args, s)
	}
	args = append(args, limit)
	rows, err := db.R().Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil && strings.TrimSpace(t) != "" {
			out = append(out, t)
		}
	}
	return out
}

// topPaths 簇内被碰过的路径（按出现次数），只要"像路径"的（含 / 或 .）。
func topPaths(db *store.DB, sids []string, limit int) []string {
	if len(sids) == 0 {
		return nil
	}
	q := `SELECT path, COUNT(*) c FROM events WHERE session_id IN (?` + strings.Repeat(",?", len(sids)-1) + `)
		AND path != '' AND (instr(path,'/') > 0 OR instr(path,'.') > 0)
		GROUP BY path ORDER BY c DESC LIMIT ?`
	args := make([]any, 0, len(sids)+1)
	for _, s := range sids {
		args = append(args, s)
	}
	args = append(args, limit)
	rows, err := db.R().Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		var n int
		if rows.Scan(&p, &n) == nil {
			out = append(out, fmt.Sprintf("%s（%d 次）", p, n))
		}
	}
	return out
}

// topProjects 簇内会话的项目名（去重，按会话数倒序）。
func topProjects(db *store.DB, sids []string, limit int) []string {
	if len(sids) == 0 {
		return nil
	}
	q := `SELECT project, COUNT(*) c FROM sessions WHERE id IN (?` + strings.Repeat(",?", len(sids)-1) + `)
		AND project != '' GROUP BY project ORDER BY c DESC LIMIT ?`
	args := make([]any, 0, len(sids)+1)
	for _, s := range sids {
		args = append(args, s)
	}
	args = append(args, limit)
	rows, err := db.R().Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		var n int
		if rows.Scan(&p, &n) == nil {
			out = append(out, projectName(p))
		}
	}
	return out
}

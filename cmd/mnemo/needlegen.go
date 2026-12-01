package main

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// needleTemplate 一类"可核对片段"的抽取策略。
//
// 为什么要有这层（docs/通用算法.md 审计表第 5 条）：五类模板（path/error/cmd/title/nohit）
// 是 **coding 域** 的类型学 —— 医疗域该是"检验值/药名/诊断"，法务域该是"条款号/案由"。
// 生成算法本身（"找一个只在单个会话里出现过的可核对片段"）与域无关，所以模板外置、算法留代码。
//
// 通用约束（任何域都必须满足，否则评测集无效）：
//   - 真值唯一：该片段在整个库里只出现在**一个**会话里（否则合法命中会被算成漏召回）
//   - 可核对：人能看出"这条会话确实在讲这个"（不是随机 token）
type needleTemplate struct {
	// Desc 一句话说明（`bench needles --help` 与域包作者的文档）。
	Desc string
	// Gen 从库里抽至多 n 条。
	Gen func(db *store.DB, rnd *rand.Rand, n int) ([]needle, error)
}

// needleTemplates 本二进制实现的模板。域包的 `needles.templates` 只能从这个集合里选。
//
// 新增一个域的类型学 = 在这里加一个模板（并给它写单测），**不是**在生成流程里加 if。
var needleTemplates = map[string]needleTemplate{
	"path":  {Desc: "文件路径（只被一个会话碰过）", Gen: genPathNeedles},
	"title": {Desc: "会话标题（意图级查询）", Gen: genTitleNeedles},
	"error": {Desc: "报错原文（工具输出里的错误行）", Gen: genErrorNeedles},
	"cmd":   {Desc: "命令行（工具调用参数）", Gen: genCmdNeedles},
	"nohit": {Desc: "未命中负例（随机串，用来量假阳性）", Gen: genNoHitNeedles},
}

// templateNames 已实现的模板名（排序，报错信息与帮助用）。
func templateNames() []string {
	out := make([]string, 0, len(needleTemplates))
	for k := range needleTemplates {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func genPathNeedles(db *store.DB, _ *rand.Rand, n int) ([]needle, error) {
	rows, err := db.R().Query(`SELECT path, MIN(session_id) FROM events
		WHERE path IS NOT NULL AND length(path) > 20
		GROUP BY path HAVING COUNT(DISTINCT session_id) = 1
		ORDER BY random() LIMIT ?1`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []needle
	for rows.Next() {
		var p, sid string
		if err := rows.Scan(&p, &sid); err != nil {
			return nil, err
		}
		out = append(out, needle{Q: p, Kind: "path", Expect: sid, Source: p})
	}
	return out, rows.Err()
}

func genTitleNeedles(db *store.DB, _ *rand.Rand, n int) ([]needle, error) {
	// 只收「标题不被任何其它会话标题包含」的会话：通用标题天然多义，
	// 且标题是前缀关系时（A 的标题是 B 标题的前缀）两者都是合法答案，
	// 否则会把合法命中算成漏召回（真机踩过："拉取Windows端推送并整合"）。
	rows, err := db.R().Query(`SELECT s.id, s.title FROM sessions s
		WHERE length(COALESCE(s.title,'')) >= 12
		  AND (SELECT COUNT(*) FROM sessions x
		       WHERE instr(lower(COALESCE(x.title,'')), lower(s.title)) > 0) = 1
		ORDER BY random() LIMIT ?1`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []needle
	for rows.Next() {
		var id, title string
		if err := rows.Scan(&id, &title); err != nil {
			return nil, err
		}
		out = append(out, needle{Q: title, Kind: "title", Expect: id})
	}
	return out, rows.Err()
}

func genErrorNeedles(db *store.DB, _ *rand.Rand, n int) ([]needle, error) {
	return genSnippetNeedles(db, n, "error",
		`kind = 'tool_result' AND (text_norm LIKE '%error%' OR text_norm LIKE '%failed%'
		   OR text_norm LIKE '%cannot %' OR text_norm LIKE '%no such%')`)
}

func genCmdNeedles(db *store.DB, _ *rand.Rand, n int) ([]needle, error) {
	return genSnippetNeedles(db, n, "cmd", `kind = 'tool_call' AND length(text) BETWEEN 40 AND 400`)
}

// genSnippetNeedles 从事件正文里挑片段，并要求"该片段只出现在一个会话里"。
func genSnippetNeedles(db *store.DB, n int, kind, pred string) ([]needle, error) {
	rows, err := db.R().Query(`SELECT id, session_id, text FROM events
		WHERE `+pred+` ORDER BY random() LIMIT ?1`, n*8)
	if err != nil {
		return nil, err
	}
	type cand struct {
		id      int64
		sid     string
		snippet string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		var text string
		if err := rows.Scan(&c.id, &c.sid, &text); err != nil {
			rows.Close()
			return nil, err
		}
		c.snippet = pickSnippet(text, kind)
		if c.snippet != "" {
			cands = append(cands, c)
		}
	}
	rows.Close()

	var out []needle
	for _, c := range cands {
		if len(out) >= n {
			break
		}
		var cnt int
		if err := db.R().QueryRow(`SELECT COUNT(DISTINCT session_id) FROM events WHERE instr(text_norm, ?1) > 0`,
			strings.ToLower(c.snippet)).Scan(&cnt); err != nil {
			return nil, err
		}
		if cnt != 1 {
			continue
		}
		out = append(out, needle{Q: c.snippet, Kind: kind, Expect: c.sid,
			Source: fmt.Sprintf("event:%d", c.id)})
	}
	return out, nil
}

// genMultiNeedles 多真值评测集：一个"主题"的证据分布在好几个会话里（LoCoMo cat1 那类）。
//
// 素材是页（pages）：一页本来就是"一簇会话"的归纳，page_sessions 记着成员会话。
// 为什么真值只收 2~6 个成员：一个 19 个成员的页，前 8 名最多覆盖 8/19 —— R@8 结构上封顶，
// 这种题永远拿不到高分，拿来比趋势只会白烧时间。
//
// 为什么还要 evidence_terms：页的成员里混着"同项目但没提这个主题"的会话，
// 直接拿全部成员当真值会把无关会话算成漏召。所以真值 = **成员会话里出现过该页关键词的那些**，
// 关键词一并写进 JSONL —— `bench verify` 靠它在语料变化后复查（会话被删/被改写时要能发现）。
func genMultiNeedles(db *store.DB) ([]needle, error) {
	rows, err := db.R().Query(`SELECT id, question, keywords FROM pages ORDER BY id`)
	if err != nil {
		return nil, err
	}
	type pageRow struct {
		id             int64
		question, kwds string
	}
	var pages []pageRow
	for rows.Next() {
		var p pageRow
		if err := rows.Scan(&p.id, &p.question, &p.kwds); err != nil {
			rows.Close()
			return nil, err
		}
		pages = append(pages, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []needle
	seen := map[string]bool{}
	for _, p := range pages {
		terms := multiTerms(p.kwds)
		if len(terms) == 0 {
			continue
		}
		src := fmt.Sprintf("page:%d", p.id)
		// ① 整页一条：真值 = 成员会话里**真的提这个主题**的那些（成员未必都提）。
		ev, err := pageEvidence(db, p.id, terms)
		if err != nil {
			return nil, err
		}
		if len(ev) >= 2 && len(ev) <= 8 {
			q := strings.TrimSpace(strings.ReplaceAll(p.question, " · ", " "))
			if len([]rune(q)) < 6 {
				q = strings.Join(terms, " ")
			}
			addMulti(&out, seen, q, ev, terms, src)
		}
		// ② 主题词组合：两三个词一起出现时，命中的会话才是"这一块"的证据（整页的成员
		// 常有一半只是"同项目"）。这也是本机语料凑出多证据题的主要来源 —— 单个词要么
		// 太泛（>6 个会话）要么太专（=1 个会话），组合起来才落在 2~6 这个区间。
		for k := 2; k <= 3; k++ {
			for _, combo := range combos(terms, k) {
				ss, err := sessionsWithAll(db, combo)
				if err != nil {
					return nil, err
				}
				if len(ss) < 2 || len(ss) > 8 {
					continue
				}
				// 查询用"词 · 词"（与 cluster 页的题面同一种形状）：检索侧看到的就是
				// 这串词，不掺模板话术，免得模板本身影响命中。
				addMulti(&out, seen, strings.Join(combo, " · "), ss, combo, src)
			}
		}
	}
	return out, nil
}

// pageEvidence 一页的证据会话：成员里出现过该页关键词的（按命中词数排序）。
func pageEvidence(db *store.DB, pageID int64, terms []string) ([]string, error) {
	rows, err := db.R().Query(`SELECT session_id FROM page_sessions WHERE page_id = ?1`, pageID)
	if err != nil {
		return nil, err
	}
	var members []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return nil, err
		}
		members = append(members, sid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type scored struct {
		sid string
		hit int
	}
	var ev []scored
	for _, sid := range members {
		hit := 0
		for _, t := range terms {
			var c int
			if err := db.R().QueryRow(`SELECT COUNT(*) FROM events
				WHERE session_id = ?1 AND instr(text_norm, ?2) > 0`, sid, strings.ToLower(t)).Scan(&c); err != nil {
				return nil, err
			}
			if c > 0 {
				hit++
			}
		}
		if hit > 0 {
			ev = append(ev, scored{sid, hit})
		}
	}
	sort.SliceStable(ev, func(i, j int) bool { return ev[i].hit > ev[j].hit })
	out := make([]string, 0, len(ev))
	for _, e := range ev {
		out = append(out, e.sid)
	}
	return out, nil
}

// addMulti 去重后追加一条多证据题。
//
// 去重按**真值集合**而不是按题面：同一份证据换几个词重问一遍不是新题，
// 只会把 R@8 的分母灌水（一个主题被问 8 遍，覆盖率就被它带偏）。
func addMulti(out *[]needle, seen map[string]bool, q string, sids, terms []string, src string) {
	sorted := append([]string(nil), sids...)
	sort.Strings(sorted)
	key := strings.Join(sorted, ",")
	if seen[key] {
		return
	}
	seen[key] = true
	*out = append(*out, needle{Q: q, Kind: "multi", ExpectSessions: sids,
		EvidenceTerms: terms, Source: src})
}

// combos 从 xs 里取 k 个的组合（k 很小，直接递归）。
func combos(xs []string, k int) [][]string {
	var out [][]string
	var walk func(start int, cur []string)
	walk = func(start int, cur []string) {
		if len(cur) == k {
			out = append(out, append([]string(nil), cur...))
			return
		}
		for i := start; i < len(xs); i++ {
			walk(i+1, append(cur, xs[i]))
		}
	}
	walk(0, nil)
	return out
}

// sessionsWithAll 同时含**全部**这些词的会话（按 text_norm 逐字匹配）。
func sessionsWithAll(db *store.DB, terms []string) ([]string, error) {
	conds := make([]string, len(terms))
	args := make([]any, 0, len(terms))
	for i, t := range terms {
		conds[i] = "instr(text_norm, ?) > 0"
		args = append(args, strings.ToLower(t))
	}
	rows, err := db.R().Query(`SELECT DISTINCT session_id FROM events WHERE `+strings.Join(conds, " AND ")+
		` ORDER BY session_id`, args...)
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

func genNoHitNeedles(_ *store.DB, rnd *rand.Rand, n int) ([]needle, error) {
	out := make([]needle, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, needle{Q: fmt.Sprintf("zzq%08x不存在的词", rnd.Int63()), Kind: "nohit"})
	}
	return out, nil
}

// VerifyCase 一条 needle 的污染检查结果。
type VerifyCase struct {
	Query    string `json:"q"`
	Kind     string `json:"kind"`
	Sessions int    `json:"sessions_with_query"` // 该片段出现在几个会话里
	Expect   string `json:"expect_session,omitempty"`
	OK       bool   `json:"ok"`
	Reason   string `json:"reason,omitempty"`
	// Matched 正文里真出现了这句查询的会话（已扣掉排除表）。
	//
	// 为什么要把 id 带出来：脏了以后光知道"出现在 3 个会话里"没用，人还得自己去
	// 找是哪 3 个。2026-12-01 本轮两次漏掉污染会话（xling 3/39、multi-pages 命中掉）
	// 都是因为这个数不可直接下嘴。现在 verify 能用它直接给出"加谁进排除表"。
	Matched []string `json:"matched_sessions,omitempty"`
}

// VerifySet 污染检查：每条查询"应该出现在几个会话里"由 kind 决定。
//
// 为什么必须自动跑（§23/§40 的教训）：查询一旦出现在多个会话里（比如出题脚本自己
// 落在语料里），"哪个会话提到这个词"的第一名就不再是答案 —— 那次 0.86 的假反转
// 就是这么来的。人工核对 950 条不现实，所以做成命令。
//
// 判据：
//   - nohit / paraphrase*：应出现 **0** 次（换了措辞、不复述原句）
//   - 其它（path/title/error/cmd 等从语料里抽的 needle）：应出现 **1** 个会话
func VerifySet(db *store.DB, cases []needle, excludes []string) ([]VerifyCase, error) {
	out := make([]VerifyCase, 0, len(cases))
	for _, g := range cases {
		if g.LabelIssue {
			continue // 已人工标"真值有问题"，不参与
		}
		// note_nohit 是"不该命中任何**笔记**"的负例：查询本身出现在会话里是正常的，
		// 判据在笔记层而不是会话层（按会话数判会 100% 误报）。
		if strings.Contains(g.Kind, "note_nohit") {
			var nn int
			if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE instr(text, ?1) > 0`,
				strings.TrimSpace(g.Q)).Scan(&nn); err != nil {
				return nil, err
			}
			c := VerifyCase{Query: g.Q, Kind: g.Kind, Sessions: nn, Expect: g.Expect, OK: nn == 0}
			if nn > 0 {
				c.Reason = fmt.Sprintf("%d 条笔记被这条负例命中（负例已失效）", nn)
			} else {
				c.Reason = "按笔记层判定：无笔记命中"
			}
			out = append(out, c)
			continue
		}

		// 多证据条目（expect_sessions）：真值本来就多于一个，"唯一性"不是它的判据。
		// 它要防的是另一种脏：语料变了（会话被删、被改写），列出的真值已经不再提这个主题 ——
		// 那 R@8 的分母就是假的。所以逐条查「会话还在 + 至少命中一个证据词」。
		if len(g.ExpectSessions) > 0 {
			c := VerifyCase{Query: g.Q, Kind: g.Kind, Sessions: len(g.ExpectSessions),
				Expect: strings.Join(g.ExpectSessions, ","), OK: true}
			var bad []string
			for _, sid := range g.ExpectSessions {
				var n int
				if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?1`, sid).Scan(&n); err != nil {
					return nil, err
				}
				if n == 0 {
					bad = append(bad, sid[:min(8, len(sid))]+" 已不在库里")
					continue
				}
				if len(g.EvidenceTerms) == 0 {
					continue
				}
				likes := make([]string, len(g.EvidenceTerms))
				for i := range g.EvidenceTerms {
					likes[i] = "instr(text_norm, ?) > 0"
				}
				args := []any{sid}
				for _, t := range g.EvidenceTerms {
					args = append(args, strings.ToLower(t))
				}
				q := `SELECT COUNT(*) FROM events WHERE session_id = ?1 AND (` + strings.Join(likes, " OR ") + `)`
				if err := db.R().QueryRow(q, args...).Scan(&n); err != nil {
					return nil, err
				}
				if n == 0 {
					bad = append(bad, sid[:min(8, len(sid))]+" 已不再提这些证据词")
				}
			}
			if len(bad) > 0 {
				c.OK = false
				c.Reason = "真值脏了：" + strings.Join(bad, "；")
			} else {
				c.Reason = fmt.Sprintf("多证据：%d 个真值会话都还在、都还提证据词", len(g.ExpectSessions))
			}
			out = append(out, c)
			continue
		}

		// 数会话时**排除出题会话**（bench/golden/exclude-sessions.txt）：
		// 那些会话逐字引用评测问题，不排除的话每条查询都"被污染"，
		// 检查就失去意义（§40 的教训：排除表是评测口径的一部分）。
		rows, err := db.R().Query(`SELECT DISTINCT session_id FROM events WHERE instr(text_norm, ?1) > 0`,
			strings.ToLower(strings.TrimSpace(g.Q)))
		if err != nil {
			return nil, err
		}
		n := 0
		var matched []string
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				rows.Close()
				return nil, err
			}
			if !excludedSession(sid, excludes) {
				n++
				matched = append(matched, sid)
			}
		}
		rows.Close()
		c := VerifyCase{Query: g.Q, Kind: g.Kind, Sessions: n, Expect: g.Expect, OK: true, Matched: matched}
		// 以"笔记/页/文档"为真值的题：查询本来就从会话里来，出现在多个会话是正常的
		// （真值是那条笔记，不是某个会话）。这类不按会话唯一性判定。
		if isPseudoSession(g.Expect) {
			c.Reason = "真值不是会话（笔记/页/文档），不按会话唯一性判定"
			out = append(out, c)
			continue
		}
		// 复述集的 kind 有 "para" / "paraphrase2" 等多种写法（历史遗留），统一按前缀认；
		// "en" 是英文复述集（scripts/gen-en-set.py 生成）—— 同样是"换了说法的提问"，
		// 判定口径必须与中文复述集完全相同：**正文里原样出现 = 污染**。
		// 负例集的 kind 有 "nohit" / "note_nohit" 两种（后者是"不该命中任何笔记"），
		// 用 Contains 而不是前缀，避免每加一种负例都要改这里。
		wantZero := strings.Contains(g.Kind, "nohit") ||
			strings.HasPrefix(g.Kind, "para") || strings.HasPrefix(g.Kind, "en")
		switch {
		case wantZero && n > 0:
			c.OK = false
			c.Reason = fmt.Sprintf("%s 类查询应 0 命中，实际出现在 %d 个会话里（永久污染）", g.Kind, n)
		case !wantZero && n != 1:
			c.OK = false
			c.Reason = fmt.Sprintf("真值不唯一：出现在 %d 个会话里（合法命中会被算成漏召回）", n)
		}
		out = append(out, c)
	}
	return out, nil
}

// excludedSession 会话 id 是否在前缀排除表里（与 cmd/mnemo/exclude.go 的语义一致）。
func excludedSession(sid string, excludes []string) bool {
	s := strings.ToLower(sid)
	for _, e := range excludes {
		if e != "" && strings.HasPrefix(s, strings.ToLower(e)) {
			return true
		}
	}
	return false
}

// isPseudoSession 真值是笔记/页/文档（不是会话 id）时返回 true。
func isPseudoSession(expect string) bool {
	for _, p := range []string{"note:", "page:", "doc:"} {
		if strings.HasPrefix(expect, p) {
			return true
		}
	}
	return false
}

// multiTerms 页的关键词里挑出可以当"证据词"的（去太短的、去重，最多 6 个）。
//
// 为什么留 6 个：关键词列是"最能代表这一页的若干个词"，组合要靠它们凑出 2~6 个会话的
// 真值区间 —— 只留 4 个会把组合数砍掉一半（实测本机 18 条 → 13 条）。再往后
// （第 7 个起）基本是 https/agent/user 这种到处都有的词，组合出来的真值会漂。
func multiTerms(keywords string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range strings.Fields(keywords) {
		if len([]rune(t)) < 3 || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
		if len(out) >= 6 {
			break
		}
	}
	return out
}

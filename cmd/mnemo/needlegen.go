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

		// 数会话时**排除出题会话**（bench/golden/exclude-sessions.txt）：
		// 那些会话逐字引用评测问题，不排除的话每条查询都"被污染"，
		// 检查就失去意义（§40 的教训：排除表是评测口径的一部分）。
		rows, err := db.R().Query(`SELECT DISTINCT session_id FROM events WHERE instr(text_norm, ?1) > 0`,
			strings.ToLower(strings.TrimSpace(g.Q)))
		if err != nil {
			return nil, err
		}
		n := 0
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				rows.Close()
				return nil, err
			}
			if !excludedSession(sid, excludes) {
				n++
			}
		}
		rows.Close()
		c := VerifyCase{Query: g.Q, Kind: g.Kind, Sessions: n, Expect: g.Expect, OK: true}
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

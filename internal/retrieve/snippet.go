package retrieve

import (
	"strings"
	"unicode/utf8"
)

// 正文补充（`MNEMO_SNIPPET_EVENTS` / `MNEMO_SNIPPET_BYTES`，默认 3 × 600 B = 开；0 = 关）。
//
// 要解决的问题（2026-12-06 实测，`bench-tuning §151`）：`memory_search` 交给模型的
// "记忆"其实主要是**标题** —— `render()` 只给 top-1 一条正文，而那条正文取的是
// **命中事件**的文本。60 条英话题（中文料）里，期望事实出现在返回文本中的是 **0/60**，
// 而其中 90% 的会话正文里确实写着那句。
//
// 为什么是"最近 N 条事件"而不是"语义挑 1 句"：同一批数据上量过三种挑法（
// 查询×句子余弦 1/52、问型匹配 1/52、最长句 2/52），而"该会话最近 2 条事件 × 每条 600 B"
// 直接到 34/52 —— 跨语言时**位置信号比语义信号可靠**（语义信号在句子粒度上被切断了：
// 期望事实本身就是 92~270 B 的一整段，切句会把它切开）。
//
// 代价是字节：973 B → ~4 KB（recall 的 MaxBytes 是 4096，超了会被字节兜底裁掉尾部）。
// 默认开：MNEMO_SNIPPET_EVENTS=3 × MNEMO_SNIPPET_BYTES=600（2026-12-19 扫参，见 docs/环境变量.md）：
// en-facts-v2 probe ② 33/60 → 40/60，单次 recall p95 196 ms、res.Bytes 实测 max 4092
// （最坏 3 命中×3 事件×600 B ≈ 5.4 KB，超 4096 由渲染侧 MaxBytes 裁尾）。
// 想回到“只给命中事件”的旧形状：`MNEMO_SNIPPET_EVENTS=0`。

const (
	snippetEventLimit = 600 // 一次最多看这个会话的多少条 candidate（走 session_id 索引）
	snippetMaxRunes   = 600 // 单条事件最多取多少字符（再按字节上限裁）
	// snippetMaxBytes SQL 侧一次最多取多少字节（= snippetMaxRunes 个 3 字节字符）。
	// MNEMO_SNIPPET_BYTES 超过它不会生效，所以要显式钳制（见 snippetBytes）。
	snippetMaxBytes = snippetMaxRunes * 3
)

// snippetEvents 每条命中给几条散文事件正文（0 = 关）。
//
// 默认 **3（开）**：2026-12-19 扫参（docs/环境变量.md）下 3×600 把"返回文本含期望事实"
// 从 33/60 抬到 40/60，单次 recall p95 196 ms、实测 max 4092 B（最坏 ~5.4 KB，超 4096 由渲染侧 MaxBytes 裁尾）。
// 想回到"只给命中事件"的旧形状：`MNEMO_SNIPPET_EVENTS=0`。
func snippetEvents() int { return envInt("MNEMO_SNIPPET_EVENTS", 3) }

// snippetBytes 单条事件正文的字节上限（钳在 [80, snippetMaxBytes]）。
//
// 上限钳制的理由（2026-12-06 审查）：SQL 里一次只取 snippetMaxBytes 字节，比它大的值**静默失效**；
// 更糟的是被 substr 从中间切开的尾部会原样漏出去（那时的 clipBytesLine 只在"超长"分支里修剪
// UTF-8，per 调大到 ≥ 实际长度后就不再修剪了）。现在两边都钳住。
func snippetBytes() int {
	n := envInt("MNEMO_SNIPPET_BYTES", 600)
	if n < 80 {
		n = 80
	}
	if n > snippetMaxBytes {
		n = snippetMaxBytes
	}
	return n
}

// fillSnippets 给前几条命中补正文（伪会话：笔记/页/文档不动，它们自己就有正文）。
func (r *Recaller) fillSnippets(hits []Hit) {
	n := snippetEvents()
	if n <= 0 {
		return
	}
	per := snippetBytes()
	for i := range hits {
		if i >= snippetEventsMax {
			break
		}
		if hits[i].SessionID == "" || isPseudoID(hits[i].SessionID) {
			continue
		}
		parts := r.recentProse(hits[i].SessionID, n, per)
		if len(parts) == 0 {
			continue
		}
		hits[i].Body = strings.Join(parts, "\n")
	}
}

// snippetEventsMax 最多给前几条命中补正文（再多也塞不进预算）。
const snippetEventsMax = 3

// recentProse 取一条会话最近 n 条"散文事件"的前 per 字节。
//
// 与注入侧当年那条 SQL 同口径（`kind='turn'` 且 `length>=120`）：工具 JSON 与
// 一刀切的短行对模型是噪声，而且会把预算吃光。
func (r *Recaller) recentProse(sid string, n, per int) []string {
	if n <= 0 {
		return nil
	}
	rows, err := r.db.R().Query(`SELECT CAST(substr(CAST(text AS BLOB),1,?) AS TEXT) FROM events
		WHERE session_id = ? AND kind = 'turn' AND role <> 'tool-output' AND length(text) >= 120
		ORDER BY id DESC LIMIT ?`, snippetMaxBytes, sid, snippetEventLimit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return out
		}
		if looksLikeBlob(t) || runeLen(t) < 40 {
			continue
		}
		if s := clipBytesLine(t, per); s != "" {
			out = append(out, s)
		}
		if len(out) >= n {
			break
		}
	}
	return out
}

// clipBytesLine 压成一行并裁到字节上限（不劈多字节字符）。
func clipBytesLine(s string, per int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > per {
		s = s[:per]
	}
	// 尾部 UTF-8 修剪**无条件执行**：短于 per 的串也可能以半个字符结尾
	// （上游 SQL 用 substr 按字节切）。原来只在"超长"分支里修，per 调大后就会漏出非法字节。
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

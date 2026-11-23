// Package payload 判断一段文本是不是"给人看没意义的结构化数据"。
//
// 为什么单独一层（docs/通用算法.md 审计表第 6 条）：同一个问题在三处各写了一遍 ——
// `retrieve.looksLikeBlob`（召回片段可读性）、`extract.looksLikeToolPayload`（抽结论时排除）、
// `extract.isMostlyCode`（排除代码行）。三处判据不一致的后果是"召回里能看懂的片段，
// 抽取时被当成噪声"（或反过来），而且每加一种 payload 类型要改三处。
//
// 通用性：判据只看**字节特征**（首字符 / 试解析 / 可打印比例 / 行结构），
// 与语言、域、harness 都无关 —— 换域不需要改这里，只可能新增检测器。
package payload

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Kind 结构化数据的类型（给日志/调试用，判断逻辑只关心 ok）。
type Kind string

const (
	None   Kind = ""
	JSON   Kind = "json"   // 单个 JSON 对象/数组
	JSONL  Kind = "jsonl"  // 每行一个 JSON（工具调用流的典型形态）
	XML    Kind = "xml"    // XML/HTML（含 diff 里的 < 标记）
	YAML   Kind = "yaml"   // key: value 多行
	CSV    Kind = "csv"    // 分隔符列数一致的多行
	Diff   Kind = "diff"   // unified diff
	Base64 Kind = "base64" // 长 base64/base64url 串
	Binary Kind = "binary" // 含 NUL 或不可打印比例过高
	Code   Kind = "code"   // 代码行（符号密度高 / 命令行特征）
)

// Looks 判断文本是否"不是给人读的散文"，返回类型。
//
// 有序判据（从最确定到最靠猜）：二进制 → JSON → JSONL → diff → XML → base64 → CSV → YAML → 代码。
// 顺序重要：一条 `{"cmd":"ls"}` 同时也是"符号密度高"，必须优先判成 JSON。
func Looks(text string) Kind {
	s := strings.TrimSpace(text)
	if s == "" {
		return None
	}
	if isBinary(s) {
		return Binary
	}
	if k := looksJSON(s); k != None {
		return k
	}
	if looksJSONL(s) {
		return JSONL
	}
	if strings.HasPrefix(s, "diff --git") || strings.HasPrefix(s, "--- ") && strings.Contains(s, "\n@@ ") {
		return Diff
	}
	if looksXML(s) {
		return XML
	}
	if looksBase64(s) {
		return Base64
	}
	if looksCSV(s) {
		return CSV
	}
	if looksYAML(s) {
		return YAML
	}
	if looksCode(s) {
		return Code
	}
	return None
}

// IsStructured 是否属于"给人看没意义"的那一类（调用点最常用）。
func IsStructured(text string) bool { return Looks(text) != None }

func isBinary(s string) bool {
	if strings.ContainsRune(s, 0) {
		return true
	}
	if !utf8.ValidString(s) {
		return true
	}
	var bad, total int
	for _, r := range s {
		total++
		if r == utf8.RuneError || (unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r') {
			bad++
		}
	}
	return total > 0 && float64(bad)/float64(total) > 0.05
}

// looksJSON 单行 JSON（对象/数组）。用真实解析而不是看首字符 ——
// `{a: 1}`（JS 对象字面量）和 `{"a":1}` 要分开。
func looksJSON(s string) Kind {
	t := s
	if !strings.HasPrefix(t, "{") && !strings.HasPrefix(t, "[") {
		return None
	}
	if json.Valid([]byte(t)) {
		return JSON
	}
	return None
}

// looksXML 只认"<标签"开头（`<` 在散文里也常见，所以要求后面紧跟标签字符）。
// looksJSONL 每行都是合法 JSON（工具调用流的典型形态，也是 harness 的 NDJSON 落盘格式）。
func looksJSONL(s string) bool {
	lines := strings.Split(s, "\n")
	n := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		if !json.Valid([]byte(ln)) {
			return false
		}
		n++
	}
	return n >= 2
}

func looksXML(s string) bool {
	if !strings.HasPrefix(s, "<") {
		return false
	}
	// 至少有一个标签名：<name ...> 或 </name>
	rest := s[1:]
	if rest == "" {
		return false
	}
	if rest[0] == '/' || rest[0] == '!' || rest[0] == '?' {
		return true
	}
	// 标签名后允许属性（= " 等）；只要在遇到 '>' 之前没出现明显的散文符号就算标签。
	// 为什么放宽：`<div class="x">` 是合法 HTML，收得太紧会被误判成代码
	// （代码判据的符号密度很高，HTML 属性恰好都是符号）。
	for _, r := range rest {
		if r == '>' {
			return true
		}
		if r == '\n' || r == '，' || r == '。' || r == '？' {
			return false // 换行/中文标点 = 散文里的 "<"
		}
	}
	return false
}

// looksBase64 长 base64 串（图片/附件/content 字段的典型形态）。
func looksBase64(s string) bool {
	s = strings.TrimSpace(s)
	// 去掉可能的前缀（data:image/png;base64,）
	if i := strings.Index(s, "base64,"); i >= 0 && i < 40 {
		s = s[i+len("base64,"):]
	}
	if len(s) < 120 || len(s)%4 != 0 {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' ||
			r == '+' || r == '/' || r == '=' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// looksCSV 多行且每行分隔符个数一致（≥2 列）。
func looksCSV(s string) bool {
	lines := strings.Split(s, "\n")
	if len(lines) < 3 {
		return false
	}
	for _, sep := range []string{"\t", ",", "|"} {
		n := strings.Count(lines[0], sep)
		if n == 0 {
			continue
		}
		ok := true
		checked := 0
		for _, ln := range lines[:min(len(lines), 6)] {
			if strings.TrimSpace(ln) == "" {
				continue
			}
			checked++
			if strings.Count(ln, sep) != n {
				ok = false
				break
			}
		}
		if ok && checked >= 3 {
			return true
		}
	}
	return false
}

// looksYAML 多行 key: value（且不是散文里的冒号）。
func looksYAML(s string) bool {
	lines := strings.Split(s, "\n")
	n := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		i := strings.Index(ln, ": ")
		if i <= 0 || i > 40 {
			if !strings.HasSuffix(ln, ":") {
				return false
			}
			n++
			continue
		}
		// key 里不该有空格（散文里的冒号通常两边都是词）
		if strings.ContainsAny(ln[:i], " 　") {
			return false
		}
		n++
	}
	return n >= 3
}

// looksCode 代码行：语法符号密度高、或命中命令行特征。
//
// 这两条判据与语言无关（任何语言的代码都符号密、都有重定向/管道），
// 所以放在通用层，而不是语言包里。
func looksCode(s string) bool {
	var syntax, total int
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		total++
		switch r {
		case '"', '\'', '`', '$', '%', '{', '}', '(', ')', '=', '|', '&', ';', '<', '>', '\\',
			'[', ']', '#', '*':
			syntax++
		}
	}
	if total > 0 && float64(syntax)/float64(total) > 0.10 {
		return true
	}
	for _, hint := range []string{" 2>/dev/null", " 2>&1", "| ", "--json", "--db", "`", "$(", "$s", "&&", "||"} {
		if strings.Contains(s, hint) {
			return true
		}
	}
	return false
}

// Short 给日志用的一行摘要（"json: 1.2 KB"）。
func Short(kind Kind, text string) string {
	if kind == None {
		return "text: " + strconv.Itoa(len(text)) + " B"
	}
	return string(kind) + ": " + strconv.Itoa(len(text)) + " B"
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

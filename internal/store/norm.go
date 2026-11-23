package store

import (
	"hash/fnv"
	"strconv"
	"strings"
	"unicode"
)

// Normalize 归一化文本供 FTS 用：小写、折叠空白、去零宽字符，保留符号（符号对代码/路径有价值）。
func Normalize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		if r == '\u200b' || r == '\ufeff' || r == '\u00a0' {
			continue
		}
		if unicode.IsSpace(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// Bigrams 生成 CJK bigram 预切串（唯一的切词实现）。
//
// 为什么只有这一套、没有"切词策略"开关：写路径（text_bigram / text_norm 落盘）与
// 查询路径必须用同一套切词，而切换策略意味着**存量预切列全部失效**（要重建整库）。
// 曾经有过 internal/tokenize + 域包 tokenizer.mode，但没有任何调用方 —— 那是
// "显示有、行为无"的假开关，2026-11-25 删除。真要做，得带一次重建（见 docs/通用算法.md）。
// "记忆系统 v2" -> "记忆 忆系 系统 v2"
//
// 为什么不是单字：单字切分后 FTS 里 "记忆" 是两个 token，短语查询 '"记忆"' 永远 0 命中；
// 两字滑窗让查询侧 "记忆" 直接命中一个 token，也是 M0 验收里 events_cjk MATCH '"记忆"' 的前提。
func Bigrams(s string) string {
	var out []string
	var word []rune // ASCII/数字整词
	var cjk []rune  // CJK 连续段
	flushWord := func() {
		if len(word) > 0 {
			out = append(out, string(word))
			word = word[:0]
		}
	}
	flushCJK := func() {
		for i := 0; i+1 < len(cjk); i++ {
			out = append(out, string(cjk[i:i+2]))
		}
		if len(cjk) == 1 { // 单个汉字退回单字，至少能被查到
			out = append(out, string(cjk))
		}
		cjk = cjk[:0]
	}
	for _, r := range s {
		switch {
		case IsCJK(r):
			flushWord()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '/' || r == '-' || r == ':':
			flushCJK()
			word = append(word, unicode.ToLower(r))
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return strings.Join(out, " ")
}

// IsCJK 判断是否 CJK 字符（bigram 与 PRF 共用）。
func IsCJK(r rune) bool {
	return (r >= 0x4e00 && r <= 0x9fff) || // 基本汉字
		(r >= 0x3400 && r <= 0x4dbf) || // 扩展 A
		(r >= 0xf900 && r <= 0xfaff) || // 兼容汉字
		(r >= 0x3040 && r <= 0x30ff) // 日文假名
}

// IsEnglishQuery 查询是不是"英文为主"：**汉字少于 3 个**。
//
// 为什么要它（§63）：中文记忆 + 英文提问的跨语言召回，base 档唯一可行的办法是
// **给会话预先索引英文关键词**（doc2query 的英文版，source='doc2query-en'）。
// 但那批英文词对中文查询是纯噪声（实测 needles 669→664、xling 67→65）——
// 所以按查询语言分流：英文关键词只服务英文查询。
//
// 判据为什么是"**不含汉字** + 至少 6 个字母"而不是"字母占比"（§64 踩过）：
// 中文开发会话里塞满了英文标识符（`cmd/pk-desktop/**/*.go`、`go test`、报错原文），
// 按占比判会把**中文句子**判成英文（实测 486 张卡里 114 张中文摘要被标成英文标签），
// 也会让 needles 的"中文提问 + 英文路径"混进英文通道（needles @1 掉 4 条）。
// 中文夹英文标识符的查询（`webpack 配置`、`go test 怎么跑`）必须留在中文侧，
// 所以要求"一个汉字都没有"；文库里的纯英文查询（含短句）字母数远多于 6。
func IsEnglishQuery(s string) bool {
	cjk, letters := 0, 0
	for _, r := range s {
		switch {
		case IsCJK(r):
			cjk++
		case r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'):
			letters++
		}
	}
	// 一个字都没有 → 不算英文（空串/纯符号，交给上层的空判断）
	return cjk == 0 && letters >= 6
}

// Hash 内容哈希，用于 events.hash 去重（当前实现 fnv-1a 64bit，够快且零依赖）。
func Hash(normalized string) string {
	h := fnv.New64a()
	h.Write([]byte(normalized))
	return strconv.FormatUint(h.Sum64(), 16)
}

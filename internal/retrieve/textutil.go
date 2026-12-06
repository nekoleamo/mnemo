package retrieve

import (
	"strings"
	"unicode/utf8"
)

// 这两个是从 `injectpick.go`（注入取段实验，2026-12-06 已整体删除）里挪出来的通用小工具：
// 它们被其他调用点用着（clipRunes 11 处、splitSentences 8 处），不值得跟着那次删除一起没掉。

// clipRunes 按**字符**截断（不改内容，不补省略号）。
//
// ⚠ 需要"字节上限"的地方不能用它：中文一个字 3 B，按字截会在字节预算上翻三倍
// （注入取段第一版就是这么静默失效的，见 bench-tuning §150）。
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// splitSentences 按句读与换行切句（只切，不改内容）。
func splitSentences(text string) []string {
	f := func(r rune) bool {
		switch r {
		case '。', '！', '？', '\n', '；', ';':
			return true
		}
		return false
	}
	return strings.FieldsFunc(text, f)
}

// runeLen 字符数（ascii 快路径之外的地方只用于判断"够不够长"）。
func runeLen(s string) int { return utf8.RuneCountInString(s) }

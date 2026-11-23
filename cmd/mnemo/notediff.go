package main

import (
	"fmt"
	"strings"
	"unicode"
)

// 极简行内 diff：按**词/字**切分后裁掉公共前缀与后缀，只显示中间的差异段。
//
// 为什么不引 diff 库：
//  1. 笔记是"一句话"，改写通常只动中段（补主语、去指代、把代词换成名词）；
//  2. LCS/Myers 为 80 个字符引一个依赖不值得，还要走依赖评审。
//
// 为什么按词切而不是按字符切：按字符切会出现 `ygo 不在 workspace,必须` / `emo 项目里 webapp …`
// 这种从单词中间劈开的碎片（实测第一版就是这样，读起来比不看 diff 还费劲）。
// 按词切的最坏情况是"整句都显示"，至少可读。
func diffText(before, after string) (b, a string) {
	b, a = strings.TrimSpace(before), strings.TrimSpace(after)
	if b == a {
		return "", ""
	}
	bt, at := diffTokens(b), diffTokens(a)
	p := 0
	for p < len(bt) && p < len(at) && bt[p] == at[p] {
		p++
	}
	s := 0
	for s < len(bt)-p && s < len(at)-p && bt[len(bt)-1-s] == at[len(at)-1-s] {
		s++
	}
	bMid := strings.TrimSpace(strings.Join(bt[p:len(bt)-s], ""))
	aMid := strings.TrimSpace(strings.Join(at[p:len(at)-s], ""))
	if bMid == "" {
		bMid = "（无）"
	}
	if aMid == "" {
		aMid = "（无）"
	}
	// 有公共前后缀时加省略号，让人知道这只是差异段而不是全文
	if p > 0 {
		bMid, aMid = "…"+bMid, "…"+aMid
	}
	if s > 0 {
		bMid, aMid = bMid+"…", aMid+"…"
	}
	return bMid, aMid
}

// diffTokens 切词：连续字母数字算一个词，每个汉字一个词，其余标点/空白各自一个词。
func diffTokens(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) && r < 0x2E80, unicode.IsDigit(r), r == '_':
			cur = append(cur, r)
		default:
			flush()
			out = append(out, string(r))
		}
	}
	flush()
	return out
}

// printDiff 打印"改写前/改写后"两行，缩进与 ▸ 让它在 review 的逐条流程里一眼可辨
// （不靠颜色：终端不保证有 ANSI）。
func printDiff(w interface{ Write([]byte) (int, error) }, before, after string) {
	b, a := diffText(before, after)
	if b == "" && a == "" {
		return
	}
	fmt.Fprintf(w, "      改写前 ▸ %s\n", oneLine(b, 240))
	fmt.Fprintf(w, "      改写后 ▸ %s\n", oneLine(a, 240))
}

package main

import (
	"strings"
)

// 行级 diff（页的历史版本 / 保存冲突时用）。
//
// 为什么自己写：
//   - 笔记是"一句话"，用 notediff.go 的词级差异（`diffText`）就够了；
//   - 页是 Markdown 多行正文，需要**按行**对齐（改一段只该显示那几行），
//     行级 LCS 只有几十行代码，比引一个 diff 库便宜；
//   - 页正文上限 16 KB（store.PageMaxBytes），两边各 ≤600 行的 DP 完全够快；
//     超过就退化成"整段替换"——那也比卡住好。
//
// 输出只有三种行：`" "` 不变 / `"-"` 只在旧版 / `"+""` 只在新版。
// 不做的：hunk 头（@@）、行号、颜色（颜色在模板的 CSS 里）。

// uiDiffLine 一行差异。
type uiDiffLine struct {
	Op   string `json:"op"`   // " " | "-" | "+"
	Text string `json:"text"` // 行内容（不含换行）
}

// diffLineLimit 参与 LCS 的行数上限；超了就走整段替换（保住"能看出来变了"，不保住精度）。
const diffLineLimit = 600

// lineDiff 逐行对比两段正文。
func lineDiff(before, after string) []uiDiffLine {
	a := splitLines(before)
	b := splitLines(after)
	if len(a) > diffLineLimit || len(b) > diffLineLimit {
		return replaceAll(a, b)
	}
	// 公共前缀/后缀先剥掉：改一段的场景下把 DP 缩到"真的不一样的那截"，
	// 顺带让输出天然带上下文（前缀行原样出现在结果里）。
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	out := make([]uiDiffLine, 0, len(a)+len(b))
	for _, ln := range a[:p] {
		out = append(out, uiDiffLine{Op: " ", Text: ln})
	}
	out = append(out, lcsDiff(a[p:len(a)-s], b[p:len(b)-s])...)
	for _, ln := range a[len(a)-s:] {
		out = append(out, uiDiffLine{Op: " ", Text: ln})
	}
	return out
}

// lcsDiff 经典 LCS 回溯（行数已在 diffLineLimit 内，O(n·m) 最坏 36 万格）。
func lcsDiff(a, b []string) []uiDiffLine {
	n, m := len(a), len(b)
	if n == 0 {
		return linesWithOp("+", b)
	}
	if m == 0 {
		return linesWithOp("-", a)
	}
	// dp[i][j] = a[i:] 与 b[j:] 的 LCS 长度
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	out := make([]uiDiffLine, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			out = append(out, uiDiffLine{Op: " ", Text: a[i]})
			i, j = i+1, j+1
		case dp[i+1][j] >= dp[i][j+1]:
			out = append(out, uiDiffLine{Op: "-", Text: a[i]})
			i++
		default:
			out = append(out, uiDiffLine{Op: "+", Text: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, uiDiffLine{Op: "-", Text: a[i]})
	}
	for ; j < m; j++ {
		out = append(out, uiDiffLine{Op: "+", Text: b[j]})
	}
	return out
}

// replaceAll 退化路径：不做对齐，整段旧 → 整段新。
func replaceAll(a, b []string) []uiDiffLine {
	out := make([]uiDiffLine, 0, len(a)+len(b))
	out = append(out, linesWithOp("-", a)...)
	out = append(out, linesWithOp("+", b)...)
	return out
}

func linesWithOp(op string, lines []string) []uiDiffLine {
	out := make([]uiDiffLine, 0, len(lines))
	for _, ln := range lines {
		out = append(out, uiDiffLine{Op: op, Text: ln})
	}
	return out
}

// splitLines 按行切（保留空行；末尾换行不产生多余空行）。
func splitLines(s string) []string {
	s = strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// diffStat 差异行数（"改了几行"用）。
func diffStat(lines []uiDiffLine) (add, del int) {
	for _, l := range lines {
		switch l.Op {
		case "+":
			add++
		case "-":
			del++
		}
	}
	return add, del
}

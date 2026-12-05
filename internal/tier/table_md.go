package tier

import "strings"

// MarkdownTable 把能力表渲染成 markdown（`mnemo model ls --md` 与文档里的生成块共用）。
//
// 为什么要有生成入口：`docs/架构-档位边界.md` 里那张表曾经是手抄的，2026-12-04 一核对
// 少了 9 条、多了 3 条（多出来的是早已删掉的通道）—— 读者按"唯一事实源"去查，查到的是旧账。
// 现在文档里放的是本函数的输出，`TestDocCapabilityTableUpToDate` 一比就红。
func MarkdownTable() string { return MarkdownTableWith(nil) }

// MarkdownTableWith 与 MarkdownTable 相同，但可以按 key 覆盖实测依据（`--from-bench` 用）。
//
// fill 返回 nil = 用登记在 Evidence 里的值。为什么要这个入口：Evidence 是"当时那次实验"的
// 手抄快照，而本机真实跑过的成绩在 bench_results 里 —— 两边对不上时，看本机数的人会被误导。
// 覆盖只影响**这一次输出**，档案里的 Evidence 不动（文档里那张表仍由它生成，可复现）。
func MarkdownTableWith(fill func(key string) *Evidence) string {
	var b strings.Builder
	b.WriteString("| key | 能力 | 实现方式 | 档位 | 默认 | 实测 / 说明 |\n")
	b.WriteString("|---|---|---|---|---|---|\n")
	for _, c := range all {
		gate := "base"
		if c.NeedsPro() {
			gate = "**pro**"
		}
		def := "开"
		if !c.Default {
			def = "关"
		}
		ev := c.Evidence
		if fill != nil {
			if over := fill(c.Key); over != nil {
				ev = *over
			}
		}
		b.WriteString("| `" + c.Key + "` | " + cell(c.Name) + " | " + string(c.Kind) + " | " + gate +
			" | " + def + " | " + cell(evidenceText(ev)+c.Note) + " |\n")
	}
	return b.String()
}

// evidenceText 把实测依据压成一句"哪套集、什么口径、两档各多少"，没有就返回空串。
//
// 放在表格的最后一列而不是 Note 里：读者要能一眼分清"这是当时那次实验"与"这是我的结论"。
func evidenceText(e Evidence) string {
	if e.Set == "" {
		return ""
	}
	parts := []string{"`" + e.Set + "`"}
	if e.Date != "" {
		parts = append(parts, "口径 "+e.Date)
	}
	if e.N > 0 {
		parts = append(parts, "n="+itoaEasy(e.N))
	}
	s := strings.Join(parts, " · ")
	switch {
	case e.Base != "" && e.Pro != "":
		s += "：" + e.Base + " → **" + e.Pro + "**"
	case e.Base != "":
		s += "：" + e.Base
	case e.Pro != "":
		s += "：**" + e.Pro + "**"
	}
	return s + " ｜ "
}

// itoaEasy 小整数转字符串（避免为了一个数字 import strconv）。
func itoaEasy(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// cell 表格单元格：竖线要转义（否则一列变两列），换行压成空格（markdown 表格里换行会断表）。
func cell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.Join(strings.Fields(s), " ")
}

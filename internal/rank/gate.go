package rank

import (
	"regexp"
	"strings"
)

// 形状挡板：**精确标识符型**查询不要走 listwise 深挖。
//
// 依据（docs/bench-tuning.md §55.5）：同一个 title-only prompt，在
// needles-200（路径/报错/命令类）上是 200/200/200 → 186/193/195（**掉 14 条 @1**），
// 而在 paraphrase-40（人话复述）上是 10/23/33 → 27/36/38（+17 @1）。
// 原因很直接：listwise 只看标题，而"这个路径/这个报错码"的答案信息**不在标题里**，
// 模型只能靠猜，猜就会把已经排对的挤下去。
//
// 所以挡板只认"查询本身长得像精确标识符"这一件事，不去猜语义：
// 宁可少深挖一道题（等于回到现状），也不要花钱把对的答案排错。

var (
	rePath  = regexp.MustCompile(`[\w.@+-]+/[\w.@+-]+`)
	reExt   = regexp.MustCompile(`\b[\w.@+-]+\.(?:go|rs|py|ts|tsx|js|jsx|json|ya?ml|md|toml|sh|sql|db|mod|lock|txt|html|css|vue|cfg|ini|conf|env)\b`)
	reLine  = regexp.MustCompile(`:\d{1,5}\b`)
	reConst = regexp.MustCompile(`\b[a-z][a-z0-9]*_[a-z0-9_]{2,}\b|\b0x[0-9a-f]{4,}\b|\b(?:enoent|eacces|eperm|eaddrinuse|econnrefused|econnreset|etimedout|eexist|eisdir|enotdir|enosys)\b`)
	// 命令有两种判法（分开是因为 `go` / `make` 这些词在英文人话里太常见）：
	//   - 以命令开头（`pnpm run build 总是失败`）→ 什么时候都算；
	//   - 命令出现在句中 → 只在查询含中文时算（中文人话里夹命令，答案通常就是那条命令）。
	reCmdAt = regexp.MustCompile(`^\s*\$?\s*(?:pnpm|npm|npx|yarn|go|cargo|git|docker|python3?|pip3?|brew|curl|wget|ssh|scp|make|kubectl|systemctl|launchctl|chmod|tar|zip|unzip|node|uv|ruff|pytest|vitest|jest)\b`)
	reCmdIn = regexp.MustCompile(`\b(?:pnpm|npm|npx|yarn|go|cargo|git|docker|python3?|pip3?|brew|curl|wget|ssh|scp|make|kubectl|systemctl|launchctl|chmod|tar|zip|unzip|node|uv|ruff|pytest|vitest|jest)\b`)
	reTick  = regexp.MustCompile("`[^`]+`|\\$\\s+\\S+")
	reExit  = regexp.MustCompile(`exit\s*code\s*\d+|errno\s*\d+|状态码\s*\d{3}|错误码\s*\d+`)
	// 代码行形状：真机上 needles 的 error 类有 77% 是「从日志里抄下来的源码/测试输出」，
	// 它们没有路径也没有下划线常量，但有成对的括号、分号、冒号、比较运算符。
	// 这些符号在中文人话里几乎不出现（中文用全角），所以这条规则误伤很低（paraphrase 60 题命中 0）。
	reCode = regexp.MustCompile("[{}()\\[\\];=<>`]|//|==|->|=>|\\||:|~|\\*")
	reCJK  = regexp.MustCompile(`[\x{4e00}-\x{9fff}]`)
)

// ShapeSkip 查询是不是"精确标识符型"（路径 / 文件名 / 行号 / 常量 / 命令 / 错误码）。
// 返回 true 时 reason 说明命中了哪一类（进 stderr 与 query_log，便于一周后回看）。
func ShapeSkip(q string) (bool, string) {
	s := strings.ToLower(strings.TrimSpace(q))
	if s == "" {
		return false, ""
	}
	switch {
	case rePath.MatchString(s):
		return true, "路径"
	case reExt.MatchString(s):
		return true, "文件名"
	case reLine.MatchString(s):
		return true, "行号"
	case reConst.MatchString(s):
		return true, "常量/错误码"
	case reTick.MatchString(s) || reCmdAt.MatchString(s):
		return true, "命令"
	case reCJK.MatchString(s) && reCmdIn.MatchString(s):
		return true, "命令"
	case reExit.MatchString(s):
		return true, "退出码"
	}
	return false, ""
}

// CodeSkip 查询是不是「代码行形状」（从终端/日志里抄下来的一行）。
func CodeSkip(q string) (bool, string) {
	if reCode.MatchString(q) {
		return true, "代码行形状"
	}
	return false, ""
}

// ProseLike 查询像不像「人话问题」。这是 SkipDeep 的正面条件：
//   - 含中文 → 当人话（中文人话里出现路径/代码符号的情况已经由上面两条拦掉了）；
//   - 不含中文 → 要求至少 4 个词（`retrieve`、`waitgroup` 这种单词查询是"精确标识符"，
//     不是提问；英文自然语言问题仍然走深挖）。
func ProseLike(q string) bool {
	if reCJK.MatchString(q) {
		return true
	}
	return len(strings.Fields(q)) >= 4
}

// SkipDeep 总闸门：这条查询要不要跳过 listwise 深挖？
//
// 三层，先精确标识符、再代码行、最后"不像人话"：
//  1. 形状挡板（路径/文件名/行号/常量/命令/退出码）—— 实测这类查询上 title-only
//     listwise 掉 14 条 @1（needles-200：200/200/200 → 186/193/195，§55.5）；
//  2. 代码行挡板 —— needles 的 error 类里 77% 是抄来的源码行，标题里根本不会有答案，
//     实测这些题 deep 把 44 条 @1 打到 2 条；
//  3. 不像人话（无中文且不足 4 个词）—— 单词查询同上。
//
// 预期效果（离线按 677 题 needles + 实跑数据算）：needles 掉 3 条 @1（671→668，
// 全部来自短中文名词短语类），paraphrase 60/60 仍然走深挖（+28 @1 一点没丢），
// 模型调用量 677 → 107（省 84%）。
func SkipDeep(q string) (bool, string) {
	if skip, why := ShapeSkip(q); skip {
		return true, why + "型查询"
	}
	if skip, why := CodeSkip(q); skip {
		return true, why
	}
	if !ProseLike(q) {
		return true, "不像人话（无中文且不足 4 个词）"
	}
	return false, ""
}

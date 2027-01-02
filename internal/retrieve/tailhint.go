package retrieve

import (
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TailHintCommand 尾提示里展开 Top-1 的命令（**必须是现存命令**）。
//
// `mnemo sessions ctx <id|前缀|查询>` 是现有的"深读"入口（cmd/mnemo/sessions_extra.go）：
// 输出可直接粘进另一个 agent 的上下文（提问 + 结论 + 改动过的代码）。
// 以前这里写的是 `mnemo context` —— 那条命令从没注册过，模型照做必报 unknown command。
const TailHintCommand = "mnemo sessions ctx"

// validTailHintSID 尾提示允许拼进注入文本的 sid：只收字母数字与 `. _ -`（会话 id 的实际形态），
// 长度 1~64。
//
// 为什么必须校验：会话 id 是**库里的数据**（采集源/导入的），里面有换行、空格、控制符或
// `\n深读: …` 这种伪造整行时，直接拼进注入文本就是一条“数据 → 提示注入”的口子；
// 伪会话（`note:`/`page:`，带冒号）也一并被挡。
func validTailHintSID(sid string) bool {
	if sid == "" || len(sid) > 64 {
		return false
	}
	for _, r := range sid {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// TailHintSID 尾提示要展开的会话 id：取 kept 里第一条**真会话**命中。
//
// 伪会话（`note:<id>` / `page:<id>` 等，id 里带冒号）不能挂尾提示：`mnemo sessions ctx`
// 认的是会话 id 或前缀，`note:3` 解析不出来；notesFirst 之后 kept[0] 往往正是笔记命中。
// 字符不合法（换行/控制符/空格…）的 id 直接跳过：不把库里的原始数据拼进注入文本。
// 一条合格的真会话都没有时返回空串（AppendTailHint 对空 sid 不追加，保持零污染）。
func TailHintSID(kept []Hit) string {
	for _, h := range kept {
		if h.SessionID == "" || strings.Contains(h.SessionID, ":") {
			continue
		}
		if !validTailHintSID(h.SessionID) {
			continue
		}
		return h.SessionID
	}
	return ""
}

// AppendTailHint 在注入块末尾追加一行展开指引（P3 pointer 路标）：
//
//	深读: mnemo sessions ctx <sid>
//
// 无命中（rendered 空）或 sid 空时不追加（保持零污染）。
// 预算守卫：追加后总字节仍 <= budget；超预算时**整行尾提示不写**（正文一个字不动，
// 也不截半条命令——截出来的 `mnemo sess` 一样是坏命令）。
func AppendTailHint(rendered, sid string, budget int) string {
	sid = strings.TrimSpace(sid)
	if rendered == "" || !validTailHintSID(sid) {
		return rendered
	}
	sep := ""
	if !strings.HasSuffix(rendered, "\n") {
		sep = "\n"
	}
	line := store.TailHintPrefix + " " + TailHintCommand + " " + sid
	if budget <= 0 || len(rendered)+len(sep)+len(line)+1 <= budget {
		return rendered + sep + line + "\n"
	}
	return rendered
}

package retrieve

import (
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// AppendTailHint 在注入块末尾追加一行展开指引（P3 pointer 路标）：
//
//	深读: mnemo context <sid>
//
// 无命中（rendered 空）或 sid 空时不追加（保持零污染）。
// 预算守卫：追加后总字节仍 <= budget；超预算时**截断尾提示而不是截记忆正文**
// （正文一个字不动，放不下的尾提示按 UTF-8 边界截断，连前缀都放不下就整行不写）。
func AppendTailHint(rendered, sid string, budget int) string {
	if rendered == "" || strings.TrimSpace(sid) == "" {
		return rendered
	}
	sep := ""
	if !strings.HasSuffix(rendered, "\n") {
		sep = "\n"
	}
	line := store.TailHintPrefix + " mnemo context " + sid
	if budget <= 0 || len(rendered)+len(sep)+len(line)+1 <= budget {
		return rendered + sep + line + "\n"
	}
	return rendered // 超预算：整行尾提示不写（截断尾提示而不是截记忆正文）
}

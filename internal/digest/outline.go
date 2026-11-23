// Package digest 会话提纲（"what this session concluded / files it touched / it ran"）。
//
// 零模型、纯 SQL：这几个字段 events 表里本来就有（role/kind/tool_name/path），
// 不需要模型也不需要额外索引。三处共用：pro 档向量画像、页的抽取式正文、reflect。
//
// 为什么换掉"取前 1500 B 原文"：一个 913 事件的会话，前 1500 B 只盖住开头两三条——
// 人工集里降不动的那 8 条（"清理越用越大的下载缓存"这类）相关的话都在中段。
// 提纲带的是"整段的骨架"，同样字节数覆盖率完全不同。
package digest

import (
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

func Outline(db *store.DB, sid, head string, maxBytes int) string {
	var b strings.Builder
	b.WriteString(head)
	firstLine := func(s string) string {
		s = strings.Join(strings.Fields(s), " ")
		if i := strings.IndexAny(s, "。！？\n"); i > 20 && i < len(s) {
			return s[:i]
		}
		return s
	}
	add := func(label string, vals []string, cap int, per int) {
		var kept []string
		seen := map[string]struct{}{}
		for _, v := range vals {
			v = firstLine(v)
			if v == "" {
				continue
			}
			if len(v) > per {
				v = store.TruncateUTF8(v, per)
			}
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
			kept = append(kept, v)
			if len(kept) >= cap {
				break
			}
		}
		if len(kept) == 0 {
			return
		}
		piece := " / " + label + strings.Join(kept, " ; ")
		if b.Len()+len(piece) > maxBytes {
			return
		}
		b.WriteString(piece)
	}

	// 用户问过什么：一次提问往往换一个话题，是单位字节里信息最密的东西
	add("问过:", textCol(db, `SELECT CAST(substr(CAST(text AS BLOB),1,300) AS TEXT) FROM events
		WHERE session_id = ?1 AND role = 'user' AND kind = 'turn' AND length(text) > 12
		ORDER BY turn_idx LIMIT 40`, sid), 4, 120)
	// 最后结论（"这次定下了什么"）：直接用尾条 assistant 消息
	add("结论:", textCol(db, `SELECT CAST(substr(CAST(text AS BLOB),1,400) AS TEXT) FROM events
		WHERE session_id = ?1 AND role = 'assistant' AND kind = 'turn'
		ORDER BY turn_idx DESC LIMIT 3`, sid), 1, 240)
	// 碰过的文件 / 跑过的命令：从工具调用事件里抽
	add("文件:", textCol(db, `SELECT DISTINCT substr(path, max(1, length(path) - 47)) FROM events
		WHERE session_id = ?1 AND path IS NOT NULL AND path <> '' LIMIT 24`, sid), 6, 48)
	add("命令:", textCol(db, `SELECT CAST(substr(CAST(text AS BLOB),1,200) AS TEXT) FROM events
		WHERE session_id = ?1 AND tool_name IN ('bash','powershell') AND kind = 'tool_call'
		ORDER BY turn_idx LIMIT 20`, sid), 4, 100)
	return strings.TrimSpace(b.String())
}

func textCol(db *store.DB, q string, args ...any) []string {
	rows, err := db.R().Query(q, args...)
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
		out = append(out, t)
	}
	return out
}

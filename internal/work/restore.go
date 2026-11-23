package work

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// ReplacedSpan 一次编辑"替换掉的原文片段"。
//
// 为什么不需要文件快照（2026-11-26 实测）：编辑工具的**调用参数**里就带着 oldText，
// 而它和其它事件一样被索引进库（超 2 KB 的正文由 event_blobs 完整保留）。
// 所以"agent 改坏了我的文件"这件事，靠 transcript 就能还原出被替换的那段——
// 语义是"列出被替换的 span"，不是整文件快照。
type ReplacedSpan struct {
	EventID   int64  `json:"event_id"`
	SessionID string `json:"session_id"`
	TS        int64  `json:"ts"`
	Path      string `json:"path"`
	ToolName  string `json:"tool_name"`
	// OldText 被替换掉的原文（可能为空：纯新增/删除的编辑）
	OldText string `json:"old_text"`
	// NewText 这次替换写进去的文本（用来判断"哪一次改坏的"）
	NewText string `json:"new_text"`
	// Truncated 原文超过内联阈值、需要从 event_blobs 读回（本结构里已经读回全文）
	Truncated bool `json:"truncated"`
}

// editArgs 编辑工具的参数（两种 harness 的风格合到一个结构里）。
//
// pi：`{"path":"...","edits":[{"oldText":"...","newText":"..."}]}`
// claude：`{"file_path":"...","old_string":"...","new_string":"..."}`
// 别的 harness 只要带 `oldText`/`old_string` 任一字段就能解析出来 —— 这里刻意用宽松匹配，
// 不去枚举工具名（工具名会变，参数语义不会）。
type editArgs struct {
	Path     string `json:"path"`
	FilePath string `json:"file_path"`
	Edits    []struct {
		OldText string `json:"oldText"`
		NewText string `json:"newText"`
	} `json:"edits"`
	OldString string `json:"old_string"`
	NewString string `json:"new_string"`
}

// RestoreSpans 找出某文件被替换过的原文片段，**最新在前**。
//
// 匹配规则：`path` 精确相等，或以 `/`+path 结尾（允许传相对路径）。
// 不用 SQL LIKE：路径里 `_` 是通配符（本仓库文件名里全是下划线），
// 而 kind='tool_call' 且带 path 的事件只有一万多行，扫一遍毫秒级。
func RestoreSpans(db *store.DB, path string, limit int) ([]ReplacedSpan, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("path 不能为空")
	}
	rows, err := db.R().Query(`SELECT id, session_id, ts, COALESCE(path,''), COALESCE(tool_name,'')
		FROM events WHERE kind = 'tool_call' AND path IS NOT NULL AND path <> ''
		ORDER BY ts DESC`)
	if err != nil {
		return nil, err
	}
	type cand struct {
		id, ts          int64
		sid, path, tool string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.sid, &c.ts, &c.path, &c.tool); err != nil {
			rows.Close()
			return nil, err
		}
		if matchPath(c.path, path) {
			cands = append(cands, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]ReplacedSpan, 0, len(cands))
	for _, c := range cands {
		text, truncated, err := eventFullText(db, c.id)
		if err != nil {
			continue // 单条读不出不该让整条命令失败
		}
		var a editArgs
		if err := json.Unmarshal([]byte(text), &a); err != nil {
			continue // 不是编辑参数（例如 shell 命令里正好带了这个路径）
		}
		type span struct{ old, new string }
		var spans []span
		for _, e := range a.Edits {
			spans = append(spans, span{e.OldText, e.NewText})
		}
		if a.OldString != "" || a.NewString != "" {
			spans = append(spans, span{a.OldString, a.NewString})
		}
		if len(spans) == 0 {
			continue
		}
		for _, s := range spans {
			out = append(out, ReplacedSpan{
				EventID: c.id, SessionID: c.sid, TS: c.ts,
				Path: c.path, ToolName: c.tool,
				OldText: s.old, NewText: s.new,
				Truncated: truncated,
			})
		}
	}
	// 同一次编辑的多段按原顺序（edits 数组顺序 = 应用顺序），跨事件按时间倒序。
	sort.SliceStable(out, func(a, b int) bool { return out[a].TS > out[b].TS })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// eventFullText 取事件全文：内联列（≤2 KB）或 event_blobs（超长正文，已打码）。
func eventFullText(db *store.DB, id int64) (string, bool, error) {
	text, err := db.BlobText(id)
	switch {
	case err == nil:
		return text, true, nil
	case errors.Is(err, sql.ErrNoRows):
		var inline string
		if err := db.R().QueryRow(`SELECT text FROM events WHERE id = ?1`, id).Scan(&inline); err != nil {
			return "", false, err
		}
		return inline, false, nil
	default:
		return "", false, err
	}
}

// matchPath 绝对路径或以 `/`+want 结尾（允许传相对路径）。
func matchPath(full, want string) bool {
	if full == want {
		return true
	}
	return strings.HasSuffix(full, "/"+want)
}

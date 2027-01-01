package sources

import (
	"encoding/json"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// decodeLine 一行 JSON → 若干事件。
//
// 返回的 eligible 表示这行属不属于本源的「记录行」（决定它是否参与 ended_at 统计）；
// bad 表示整行不是合法 JSON（计入坏行数，不中断索引）。
func (s Spec) decodeLine(line []byte, sessionID string, turn *int) (rows []store.EventRow, ts int64, eligible, bad bool) {
	var root map[string]any
	if err := json.Unmarshal(line, &root); err != nil {
		return nil, 0, false, true
	}
	raw := json.RawMessage(line)
	ts = firstTS(root, s.TS)
	eligible = s.lineEligible(root)
	if !eligible {
		return nil, ts, false, false
	}
	// case 级 require 先于 key 分派（与 spec.go 的 decodeLineRule 同口径）：命中即整行走
	// 该规则，不再落回 key 分派。以前这一步只在 decodeLineRule 里做，decodeLine 直接调
	// 会漏掉 require_cases（两条入口行为分叉）；两边都接上后 decodeLine 单独跑也等价。
	for i := range s.RequireCases {
		if requireMatch(root, s.RequireCases[i].Require) {
			return s.decodeCase(root, raw, &s.RequireCases[i].Case, sessionID, turn, ts), ts, true, false
		}
	}
	key := firstStr(root, s.Key)
	if key == "" {
		return nil, ts, true, false
	}
	c := s.Cases[key]
	if c == nil {
		return nil, ts, true, false
	}
	rows = s.decodeCase(root, raw, c, sessionID, turn, ts)
	return rows, ts, true, false
}

// lineEligible 外层 type 是否在 only_types 里（空 = 全部行）。
func (s Spec) lineEligible(root map[string]any) bool {
	if len(s.OnlyTypes) == 0 {
		return true
	}
	v, ok := valueOf(root, "type")
	if !ok {
		return false
	}
	t, _ := v.(string)
	for _, want := range s.OnlyTypes {
		if t == want {
			return true
		}
	}
	return false
}

func (s Spec) decodeCase(root map[string]any, raw json.RawMessage, c *Case, sessionID string, turn *int, ts int64) []store.EventRow {
	// 整行模式
	if c.From == "" {
		if c.Emit == nil {
			return nil
		}
		if c.Turn {
			*turn++
		}
		if row, ok := s.makeRow(root, raw, c.Emit, sessionID, *turn, ts); ok {
			return []store.EventRow{row}
		}
		return nil
	}

	// 分片模式
	from, _ := valueOf(root, c.From)
	parts, isArr := from.([]any)
	if !isArr {
		// content 落成纯字符串（老会话）：整段当一条正文
		if c.StringEmit == nil {
			return nil
		}
		if c.StringEmit.Turn {
			*turn++
		}
		if row, ok := s.makeRow(root, raw, c.StringEmit, sessionID, *turn, ts); ok {
			return []store.EventRow{row}
		}
		return nil
	}

	// 原始字节按同样的顺序取一份：工具入参要原样落库（键序/引号变了 content hash 就变了）
	var rawParts []json.RawMessage
	if rv, ok := rawValue(raw, c.From); ok {
		_ = json.Unmarshal(rv, &rawParts)
	}

	var out []store.EventRow
	var grouped *Emit
	var groupTexts []string
	for i, p := range parts {
		pt := ""
		if m, ok := p.(map[string]any); ok {
			pt, _ = m["type"].(string)
		}
		e := c.Parts[pt]
		if e == nil {
			continue // 未登记的 part（thinking / 图片 / reasoning）丢弃
		}
		if e.Group {
			// 同类分片先攒着，最后合成一条（claude 的 user 行：正文永远在工具结果之后）
			if grouped == nil {
				grouped = e
			}
			if txt := firstText(p, e.Text); strings.TrimSpace(txt) != "" {
				groupTexts = append(groupTexts, txt)
			}
			continue
		}
		var rawPart json.RawMessage
		if i < len(rawParts) {
			rawPart = rawParts[i]
		}
		if e.Turn {
			*turn++
		}
		if row, ok := s.makeRow(p, rawPart, e, sessionID, *turn, ts); ok {
			out = append(out, row)
		}
	}
	if grouped != nil && len(groupTexts) > 0 {
		if grouped.Turn {
			*turn++
		}
		out = append(out, store.EventRow{
			SessionID: sessionID, TurnIdx: *turn, TS: ts,
			Role: grouped.Role, Kind: grouped.Kind, Text: strings.Join(groupTexts, "\n"),
		})
	}
	return out
}

// makeRow 按 emit 规则从作用域里取字段；文本为空的一律不落库
// （空文本事件的 hash 全局唯一，会跨会话去重串号）。
func (s Spec) makeRow(scope any, raw json.RawMessage, e *Emit, sessionID string, turn int, ts int64) (store.EventRow, bool) {
	var text string
	if e.JSON {
		// 原始 JSON 字面量（pi 的 arguments / claude 的 input 就是这么落库的）
		text = rawText(raw, e.Text)
	} else {
		text = firstText(scope, e.Text)
	}
	if strings.TrimSpace(text) == "" {
		return store.EventRow{}, false
	}
	row := store.EventRow{
		SessionID: sessionID, TurnIdx: turn, TS: ts,
		Role: e.Role, Kind: e.Kind, Text: text,
		ToolName: firstStr(scope, e.Tool),
	}
	if v, ok := firstValue(scope, e.Args); ok {
		row.Path = argPath(v, s.PathKeys)
	}
	row.ExitCode = exitCodeOf(scope, e)
	return row, true
}

// exitCodeOf 退出码：显式退出码优先（pi 的 details.exitCode），否则失败标记 → 1。
func exitCodeOf(scope any, e *Emit) *int {
	if n, ok := firstNum(scope, e.Exit); ok {
		return &n
	}
	for _, p := range e.Error {
		if v, ok := valueOf(scope, p); ok && truthy(v) {
			one := 1
			return &one
		}
	}
	return nil
}

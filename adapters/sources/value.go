package sources

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// valueOf 按 a.b.c 取 JSON 对象里的值（不支持数组下标：数组一律由 textOf 整段处理）。
func valueOf(root any, path string) (any, bool) {
	if path == "" || path == "$" {
		return root, true
	}
	cur := root
	for _, seg := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// textOf 把值当文本：字符串 → 自身；数组 → 各元素 .text 换行拼；对象 → .text。
// 没有 text 字段的元素（thinking / 图片 / reasoning）自动跳过。
func textOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			if s := textOf(e); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		s, _ := x["text"].(string)
		return s
	}
	return ""
}

// firstText 候选路径里第一个「有内容」的文本（空串跳过，方便老格式回退）。
func firstText(root any, paths []string) string {
	if len(paths) == 0 {
		return textOf(root)
	}
	for _, p := range paths {
		if v, ok := valueOf(root, p); ok {
			if s := textOf(v); strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

// firstStr 候选路径里第一个非空字符串。
func firstStr(root any, paths []string) string {
	for _, p := range paths {
		if v, ok := valueOf(root, p); ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// firstValue 候选路径里第一个存在的值。
func firstValue(root any, paths []string) (any, bool) {
	for _, p := range paths {
		if v, ok := valueOf(root, p); ok {
			return v, true
		}
	}
	return nil, false
}

// numOf 数值：float64 / int / json.Number / 数字字符串。
func numOf(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), x == x && x < 1e18 && x > -1e18
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n), true
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n, true
		}
	}
	return 0, false
}

// firstNum 候选路径里第一个可当数字的值。
func firstNum(root any, paths []string) (int, bool) {
	for _, p := range paths {
		if v, ok := valueOf(root, p); ok {
			if n, ok := numOf(v); ok {
				return n, true
			}
		}
	}
	return 0, false
}

// truthy 失败标记：bool true / 数字非 0 / "true"。
func truthy(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	if n, ok := numOf(v); ok {
		return n != 0
	}
	s, _ := v.(string)
	return strings.EqualFold(strings.TrimSpace(s), "true")
}

// parseTS 时间：RFC3339 字符串（pi 0.87+/claude/codex）或 unix 秒/毫秒（老格式）。
// 认不出的格式返回 0，不阻塞整行。
func parseTS(v any) int64 {
	switch x := v.(type) {
	case string:
		if t, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return t.UnixMilli()
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return secondsToMS(n)
		}
	case float64:
		return secondsToMS(int64(x))
	case int64:
		return secondsToMS(x)
	}
	return 0
}

// firstTS 候选路径里第一个解析得出的时间。
func firstTS(root any, paths []string) int64 {
	for _, p := range paths {
		if v, ok := valueOf(root, p); ok {
			if ms := parseTS(v); ms != 0 {
				return ms
			}
		}
	}
	return 0
}

func secondsToMS(n int64) int64 {
	if n > 0 && n < 1e12 { // 秒级时间戳
		return n * 1000
	}
	return n
}

// argPath 从工具入参里抽文件路径（入参可能是 JSON 字符串，也可能是对象）。
func argPath(v any, keys []string) string {
	var args map[string]any
	switch x := v.(type) {
	case string:
		if json.Unmarshal([]byte(x), &args) != nil {
			return ""
		}
	case map[string]any:
		args = x
	default:
		return ""
	}
	for _, k := range keys {
		if s, ok := args[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// rawValue 在原始 JSON 字节里按 a.b.c 取字段（键序与引号原样保留的那份）。
func rawValue(raw json.RawMessage, path string) (json.RawMessage, bool) {
	cur := raw
	if path != "" && path != "$" {
		for _, seg := range strings.Split(path, ".") {
			var m map[string]json.RawMessage
			if json.Unmarshal(cur, &m) != nil {
				return nil, false
			}
			v, ok := m[seg]
			if !ok {
				return nil, false
			}
			cur = v
		}
	}
	if len(cur) == 0 || string(cur) == "null" {
		return nil, false
	}
	return cur, true
}

// rawText 第一个有内容的候选字段的原始 JSON 文本（对象/数组原样，字符串带引号 ——
// 与老 adapter 的 string(rawMessage) 逐字节一致）。
func rawText(raw json.RawMessage, paths []string) string {
	for _, p := range paths {
		v, ok := rawValue(raw, p)
		if !ok {
			continue
		}
		if s := strings.TrimSpace(string(v)); s != "" && s != "null" && s != `""` {
			return string(v)
		}
	}
	return ""
}

// titleOf 取首轮用户意图当标题：折行压平，按字符截到 120。
func titleOf(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return s
}

// titlePicker 采会话标题：首条 user turn 若是 ProbeSkipReason 判的机器形状
// （'}'、'git diff …'、'Task: …'），向后找首个自然语言 turn；全无则回退旧行为（第一条）。
type titlePicker struct {
	first, natural string
}

func (p *titlePicker) Add(s string) {
	t := titleOf(s)
	if t == "" {
		return
	}
	if p.first == "" {
		p.first = t
	}
	if p.natural == "" && store.ProbeSkipReason(s) == "" {
		p.natural = t
	}
}

func (p *titlePicker) Title() string {
	if p.natural != "" {
		return p.natural
	}
	return p.first
}

// TitleFrom 从一组 user turn 文本里挑标题（供存量标题回填与单测复用同一取法）。
func TitleFrom(texts []string) string {
	var p titlePicker
	for _, s := range texts {
		p.Add(s)
	}
	return p.Title()
}

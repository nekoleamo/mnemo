package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
)

// lineCollect 收集体检输出，既能原样打印也能出结构化 JSON。
//
// 为什么这么做（而不是"再写一套 JSON 版检查逻辑"）：doctor 的检查散在
// derivedGapCheck / 笔记 / 文档层 / 保鲜几处，各自直接写 out。如果为 JSON 复制一遍判断，
// 就会出现"终端说 A、JSON 说 B"的分叉 —— 那正是可视化界面方案里明令禁止的反模式。
// 所以只加一层 writer：所有检查照旧写，结构化视图由同一批输出行**分类**得到。
type lineCollect struct {
	mu   sync.Mutex
	rows []checkRow
	raw  strings.Builder
}

// checkRow 一条体检结论（GUI 按 level 上色即可）。
type checkRow struct {
	Level  string `json:"level"` // ok | warn | info
	Text   string `json:"text"`  // 去掉前缀标记后的正文
	Marker string `json:"marker"`
}

func (c *lineCollect) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.raw.Write(p)
	// 逐行分类；不完整的行留着（调用方都是按行写，这里仍按 \n 切）
	for {
		s := c.raw.String()
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			break
		}
		line := s[:i]
		c.raw.Reset()
		c.raw.WriteString(s[i+1:])
		c.rows = append(c.rows, classifyLine(line))
	}
	return len(p), nil
}

func classifyLine(line string) checkRow {
	t := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(t, "⚠"):
		return checkRow{Level: "warn", Marker: "⚠", Text: strings.TrimSpace(strings.TrimPrefix(t, "⚠"))}
	case strings.HasPrefix(t, "✓"):
		return checkRow{Level: "ok", Marker: "✓", Text: strings.TrimSpace(strings.TrimPrefix(t, "✓"))}
	case strings.HasPrefix(t, "·"):
		return checkRow{Level: "info", Marker: "·", Text: strings.TrimSpace(strings.TrimPrefix(t, "·"))}
	default:
		return checkRow{Level: "info", Text: t}
	}
}

// Rows 已分类的行（含还没遇到换行的尾巴）。
func (c *lineCollect) Rows() []checkRow {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]checkRow(nil), c.rows...)
	if tail := strings.TrimSpace(c.raw.String()); tail != "" {
		out = append(out, classifyLine(tail))
	}
	return out
}

// flush 按请求的格式把结果写到 w：json=true 出结构化视图，否则原样回放。
func (c *lineCollect) flush(w io.Writer, asJSON bool, problems int) {
	rows := c.Rows()
	if !asJSON {
		for _, r := range rows {
			if r.Marker != "" {
				fmt.Fprintf(w, "%s %s\n", r.Marker, r.Text)
			} else if r.Text != "" {
				fmt.Fprintln(w, r.Text)
			}
		}
		return
	}
	out := struct {
		Problems int        `json:"problems"`
		OK       int        `json:"ok"`
		Checks   []checkRow `json:"checks"`
	}{Problems: problems, Checks: rows}
	for _, r := range rows {
		if r.Level == "ok" {
			out.OK++
		}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

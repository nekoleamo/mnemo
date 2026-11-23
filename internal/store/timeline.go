package store

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// TimelineEntry 时间线上的一条（笔记 / 会话 / 页三种）。
type TimelineEntry struct {
	At      int64  `json:"at"`   // UnixMilli
	Kind    string `json:"kind"` // note | session | page
	ID      string `json:"id"`
	Title   string `json:"title"`   // 笔记正文首行 / 会话标题 / 页的问题
	Project string `json:"project"` // 项目（笔记与页有，会话取 cwd 的末段）
	Meta    string `json:"meta"`    // 补充信息（笔记类型 / 会话轮数 / 页的档位）
}

// Timeline 一段时间里"发生了什么"：笔记（定下了什么）、会话（干了哪些活）、页（聚出来的主题）。
//
// 为什么要有它：现有命令都是"按查询找"（recall / sessions ls），缺一个"按时间看"的视角 ——
// 而人回忆过去的方式常常是先想起时间（"上周""那次重构前后"）。
//
// 三种各取 perKind 条（按时间倒序），再合并排序：不追求全量，
// 只要"这段时间的主线"能在 20~30 行里看出来。
func (d *DB) Timeline(since, until int64, project string, perKind int) ([]TimelineEntry, error) {
	if perKind <= 0 {
		perKind = 20
	}
	if until == 0 {
		until = time.Now().UnixMilli()
	}
	like := ""
	var args []any
	if p := strings.TrimSpace(project); p != "" {
		like = " AND project LIKE ?"
	}
	var out []TimelineEntry

	// 笔记：只取会被召回的（accepted / provisional）—— rejected 与 superseded 是"历史噪声"
	if rows, err := d.r[0].Query(`SELECT id, kind, text, COALESCE(project,''), created_at FROM notes
		WHERE state IN ('accepted','provisional') AND created_at BETWEEN ? AND ?`+like+`
		ORDER BY created_at DESC LIMIT ?`,
		append([]any{since, until}, append(args, perKind)...)...); err == nil {
		defer rows.Close()
		for rows.Next() {
			var id int64
			var kind, text, proj string
			var at int64
			if err := rows.Scan(&id, &kind, &text, &proj, &at); err != nil {
				break
			}
			out = append(out, TimelineEntry{
				At: at, Kind: "note", ID: strconv.FormatInt(id, 10), Title: firstLine(text), Project: proj, Meta: kind,
			})
		}
	}

	// 会话：标题就是"这件事是什么"，没有标题的用 cwd 末段凑一句
	if rows, err := d.r[0].Query(`SELECT id, COALESCE(title,''), COALESCE(project,''), COALESCE(cwd,''),
		started_at, turn_count FROM sessions
		WHERE deleted_at IS NULL AND started_at BETWEEN ? AND ?`+like+`
		ORDER BY started_at DESC LIMIT ?`,
		append([]any{since, until}, append(args, perKind)...)...); err == nil {
		defer rows.Close()
		for rows.Next() {
			var id, title, proj, cwd string
			var at int64
			var turns int
			if err := rows.Scan(&id, &title, &proj, &cwd, &at, &turns); err != nil {
				break
			}
			if proj == "" {
				proj = projectOfPath(cwd)
			}
			out = append(out, TimelineEntry{
				At: at, Kind: "session", ID: id, Title: title, Project: proj,
				Meta: turnsText(turns),
			})
		}
	}

	// 页：没有创建时间，用 updated_at（页是"被重建过"的东西，更新时间才是它的新鲜度）
	if rows, err := d.r[0].Query(`SELECT id, COALESCE(question,''), COALESCE(slug,''), COALESCE(project,''), updated_at
		FROM pages WHERE updated_at BETWEEN ? AND ?`+like+`
		ORDER BY updated_at DESC LIMIT ?`,
		append([]any{since, until}, append(args, perKind)...)...); err == nil {
		defer rows.Close()
		for rows.Next() {
			var id int64
			var q, slug, proj string
			var at int64
			if err := rows.Scan(&id, &q, &slug, &proj, &at); err != nil {
				break
			}
			title := q
			if title == "" {
				title = slug
			}
			out = append(out, TimelineEntry{At: at, Kind: "page", ID: strconv.FormatInt(id, 10), Title: title, Project: proj})
		}
	}

	sort.SliceStable(out, func(i, j int) bool { return out[i].At > out[j].At })
	return out, nil
}

// firstLine 首行（笔记正文可能多行；时间线只显示一句）。
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// projectOfPath 路径末段当项目名（与 internal/project 的口径一致：不做 git 探测，只看末段）。
func projectOfPath(p string) string {
	p = strings.TrimRight(strings.TrimSpace(p), "/\\")
	if p == "" {
		return ""
	}
	if i := strings.LastIndexAny(p, "/\\"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// turnsText 轮数的展示（0 轮就不写，省得时间线上出现一堆 "0 轮"）。
func turnsText(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n) + " 轮"
}

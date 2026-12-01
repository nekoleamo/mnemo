package main

import (
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 排除表的一键补：`bench verify` 报"真值不唯一/永久污染"时，人是知道该排哪个会话的
// （就是刚写文档、刚贴评测清单的那个），但此前得自己去库里去翻 id。
//
// 2026-12-01 本轮两次漏了污染会话（xling 3/39 真值不唯一、multi-pages 命中掉），
// 每次都是"发现数字不对 → 手查 → 加到排除表"的人工往返。现在 verify 直接把候选摆出来。

// excludeCandidates 一条脏查询里"真值之外"的会话（该加进排除表的那批）。
//
// 判据：真值是会话时，扣掉它自己（前缀匹配，排除表与 expect 都是半截 id 的写法）；
// 真值是笔记/页/文档或没有真值时，全部算候选（那类查询本来就不该出现在任何会话正文里）。
func excludeCandidates(c VerifyCase) []string {
	var out []string
	expect := strings.ToLower(strings.TrimSpace(c.Expect))
	for _, sid := range c.Matched {
		s := strings.ToLower(sid)
		if expect != "" && !isPseudoSession(expect) && strings.HasPrefix(s, expect) {
			continue
		}
		out = append(out, sid)
	}
	return out
}

// sessionBriefLines 会话 id → 一行身份，按开始时间**新→旧**排列。
//
// 排序有讲究：最新那个通常是"刚刚在写文档/贴数字的会话"（本轮两次污染都是它），
// 排在最上面，人一眼就能确认要不要排掉。
func sessionBriefLines(db *store.DB, ids []string) []string {
	if db == nil || len(ids) == 0 {
		return nil
	}
	type row struct {
		id, project, title string
		at                 int64
	}
	byID := make(map[string]*row, len(ids))
	// 分批：SQLite 变量上限默认 999
	for i := 0; i < len(ids); i += 400 {
		j := i + 400
		if j > len(ids) {
			j = len(ids)
		}
		chunk := ids[i:j]
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for k := range chunk {
			ph[k] = "?" + strconv.Itoa(k+1)
			args[k] = chunk[k]
		}
		rows, err := db.R().Query(`SELECT id, COALESCE(project,''), COALESCE(title,''), started_at
			FROM sessions WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			r := &row{}
			if err := rows.Scan(&r.id, &r.project, &r.title, &r.at); err != nil {
				continue
			}
			byID[r.id] = r
		}
		rows.Close()
	}
	out := make([]struct {
		line string
		at   int64
	}, 0, len(ids))
	var rest []string // 库里查不到的 id（会话被删/soft delete）也要报，不能静默吞掉
	for _, id := range ids {
		r := byID[id]
		if r == nil {
			rest = append(rest, id)
			continue
		}
		line := shortID(r.id) + " · " + agoShort(r.at) + " · " + oneLine(r.project, 24)
		if t := oneLine(r.title, 40); t != "" {
			line += " · " + t
		}
		out = append(out, struct {
			line string
			at   int64
		}{line, r.at})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at > out[j].at })
	lines := make([]string, 0, len(out)+len(rest))
	for _, o := range out {
		lines = append(lines, o.line)
	}
	return append(lines, rest...)
}

// appendExcludeFile 把会话 id 追加进排除表：先备份、只追加新 id、带一行出处。
//
// 为什么先备份：golden 集与排除表是评测口径的唯一记录，写坏了没法复原（与 --mark 同一考虑）。
func appendExcludeFile(path string, ids []string) ([]string, error) {
	existing := evalExcludes(path)
	have := func(sid string) bool {
		s := strings.ToLower(sid)
		for _, e := range existing {
			if e != "" && strings.HasPrefix(s, e) {
				return true
			}
		}
		return false
	}
	old, _ := os.ReadFile(path)
	if len(old) > 0 {
		if err := os.WriteFile(path+".bak", old, 0o644); err != nil {
			return nil, err
		}
	}
	var buf strings.Builder
	var added []string
	for _, sid := range ids {
		if sid == "" || have(sid) {
			continue
		}
		buf.WriteString(shortID(sid) + "  # bench verify " + time.Now().Format("2006-01-02") + "\n")
		added = append(added, sid)
	}
	if len(added) == 0 {
		return nil, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(buf.String()); err != nil {
		f.Close()
		return nil, err
	}
	return added, f.Close()
}

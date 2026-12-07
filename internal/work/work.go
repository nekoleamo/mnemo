// Package work 回答"过去这些活是怎么干的"这类**按文件/按周/按当前现场**的问题。
//
// 与 recall/reflect 的分工：那两者回答"关于某个话题我们说过什么"（按语义相关），
// 这里回答的是**结构化**问题，全部来自 events 里本来就有的列（path / tool_name / exit_code / ts），
// 零模型、零新表、零新索引：
//
//	Files  某个主题动过哪些文件（哪个文件被最多会话碰过）
//	Trail  某个文件被哪些会话碰过，按时间正序
//	Tests  测试/构建跑批按周统计（哪周开始红了）
//	WIP    最近一个会话干到哪儿（接手前先看这个）
//
// 四问：碰过哪些文件 / 走过什么路 / 跑过哪些测试 / 什么没做完。
package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// FileHit 一个文件在"某主题相关的会话"里被碰的次数。
type FileHit struct {
	Path     string `json:"path"`
	Sessions int    `json:"sessions"`
	Events   int    `json:"events"`
	LastTS   int64  `json:"last_ts"`
}

// Files 某主题动过哪些文件：先用召回找"这件事相关的会话"，再统计这些会话里的 path。
//
// 为什么不直接对 events.path 做词法搜索：问"清理下载缓存"时没人会在路径里写"下载缓存"，
// 主题只在**会话正文**里；召回给的是会话，path 是这些会话的副产品。
func Files(ctx context.Context, db *store.DB, query string, sessions int) ([]FileHit, []string, error) {
	if sessions <= 0 {
		sessions = 5
	}
	r := retrieve.New(db)
	opts := retrieve.DefaultOptions()
	opts.Mode = "orient"
	opts.Limit = sessions * 2
	hits, _, err := r.Recall(ctx, query, opts)
	if err != nil {
		return nil, nil, err
	}
	var sids []string
	seen := map[string]struct{}{}
	for _, h := range hits {
		if strings.HasPrefix(h.SessionID, "note:") || strings.HasPrefix(h.SessionID, "page:") {
			continue
		}
		if _, dup := seen[h.SessionID]; dup {
			continue
		}
		seen[h.SessionID] = struct{}{}
		sids = append(sids, h.SessionID)
		if len(sids) >= sessions {
			break
		}
	}
	if len(sids) == 0 {
		return nil, nil, nil
	}
	rows, err := db.R().Query(`SELECT path, COUNT(*) AS n, COUNT(DISTINCT session_id) AS s, MAX(ts) AS last
		FROM events WHERE path IS NOT NULL AND path <> ''
		  AND session_id IN (`+placeholders(len(sids))+`)
		GROUP BY path ORDER BY s DESC, n DESC LIMIT 40`, toAny(sids)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []FileHit
	for rows.Next() {
		var f FileHit
		if err := rows.Scan(&f.Path, &f.Events, &f.Sessions, &f.LastTS); err != nil {
			return nil, nil, err
		}
		out = append(out, f)
	}
	return out, sids, rows.Err()
}

// TrailRow 一个会话碰过某文件多少回、什么时候。
type TrailRow struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	Project   string `json:"project"`
	Events    int    `json:"events"`
	FirstTS   int64  `json:"first_ts"`
	LastTS    int64  `json:"last_ts"`
	// Via 这条证据是不是**一跳**来的（v22）："" 直接碰过；"parent" 是子会话碰过、父会话因此被带出来；
	// "child" 反过来。为什么要这一列：wf 一轮工作被切成父 + 若干 subagent 会话，
	// 只按"谁的文件事件里出现过这个路径"列，父子会被当成两个不相干的工作，问题
	// "上一轮 wf-code 那次改的文件谁最后确认过"就答不了。
	Via string `json:"via,omitempty"`
	// ParentID 该会话的父（空 = 顶层）：调用方据此把父子渲染成一组。
	ParentID string `json:"parent_id,omitempty"`
}

// trailPathCond 把"路径怎么匹配"抽成一处：绝对路径精确、相对路径后缀、基名后缀+全等。
//
// 抽出来是为了给一跳扩展复用（tail 里那句 SQL 与"这个邻居会话碰过没有"必须同一套口径，
// 否则会出现"列出父会话但统计为 0 次"这种自相矛盾的行）。
func trailPathCond(q string) (cond string, args []any) {
	base := q
	if i := strings.LastIndexAny(base, `/\`); i >= 0 && i+1 < len(base) {
		base = base[i+1:]
	}
	abs := strings.HasPrefix(q, "/") || strings.HasPrefix(q, "~") ||
		(len(q) > 2 && q[1] == ':')
	switch {
	case abs:
		return `e.path = ?`, []any{q}
	case strings.ContainsAny(q, `/\`):
		return `(e.path LIKE ? OR e.path LIKE ?)`, []any{"%/" + q, "%\\" + q}
	default:
		return `(e.path = ? OR e.path LIKE ? OR e.path LIKE ?)`, []any{base, "%/" + base, "%\\" + base}
	}
}

// trailNeighborTouches 邻居会话（父或子）在这个文件上的命中（0 表示没碰过，不列）。
func trailNeighborTouches(db *store.DB, q, sessionID string) (n int, first, last int64, err error) {
	cond, args := trailPathCond(q)
	// COUNT 为 0 时 MIN/MAX 是 NULL：不 COALESCE 会让 Scan 报错，而调用方会把"扫描失败"
	// 当成"没碰过"静默跳过 —— 一跳就永远不生效（2026-12-07 踩到）。
	err = db.R().QueryRow(`SELECT COUNT(*), COALESCE(MIN(e.ts),0), COALESCE(MAX(e.ts),0) FROM events e
		WHERE e.session_id = ? AND e.path IS NOT NULL AND e.path <> '' AND `+cond,
		append([]any{sessionID}, args...)...).Scan(&n, &first, &last)
	return n, first, last, err
}

// Trail 一个文件被哪些会话碰过（时间正序），并可附上"提到它"的会话（path 列没记的情况）。
//
// 匹配用**后缀**（`/sandbox.sh`）而不是全等：同一文件在不同项目下绝对路径不同，
// 但人问"这个文件谁改过"时说的是基名。
func Trail(db *store.DB, path string, limit int) ([]TrailRow, error) {
	if limit <= 0 {
		limit = 20
	}
	q := strings.TrimSpace(path)
	if q == "" {
		return nil, fmt.Errorf("要问哪个文件？mnemo sessions trail <文件路径或基名>")
	}
	// 匹配口径与一跳扩展共用一处（trailPathCond）：绝对路径精确、相对路径后缀、基名后缀+全等。
	// 混用会答错，两种都实测踩过 —— 绝对路径按后缀匹配会把同名文件一起拉进来，
	// 相对路径按全等匹配相当于查不到（库里存的是绝对路径）。
	const sel = `SELECT e.session_id, COALESCE(s.title,''), COALESCE(s.project,''),
		COUNT(*) AS n, MIN(e.ts), MAX(e.ts)
		FROM events e LEFT JOIN sessions s ON s.id = e.session_id
		WHERE s.deleted_at IS NULL AND e.path IS NOT NULL AND e.path <> '' AND `
	cond, condArgs := trailPathCond(q)
	args := append(condArgs, limit)
	rows, err := db.R().Query(sel+cond+`
		GROUP BY e.session_id ORDER BY MAX(e.ts) ASC LIMIT ?`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrailRow
	for rows.Next() {
		var t TrailRow
		if err := rows.Scan(&t.SessionID, &t.Title, &t.Project, &t.Events, &t.FirstTS, &t.LastTS); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return trailOneHop(db, q, out, limit), nil
}

// trailOneHop 父子一跳扩展（v22）：把"同一轮工作的另一端"带进来，并标清楚是怎么来的。
//
// 为什么需要（2026-12-06）：wf 的一轮工作 = 父会话 + 若干 subagent 会话，文件事件分散在
// 父子两边（父提要求、子真去改）。只列直接命中，读的人会以为这是两次不相干的工作。
// 一跳足够回答"这一轮还有谁碰过它"；两跳以上会把整条链拉进来，反而看不出边界。
func trailOneHop(db *store.DB, q string, rows []TrailRow, limit int) []TrailRow {
	if len(rows) == 0 {
		return rows
	}
	seen := map[string]bool{}
	var ids []string
	for _, r := range rows {
		seen[r.SessionID] = true
		ids = append(ids, r.SessionID)
	}
	// add 把邻居带进来。**碰没碰过都列**：父会话常常只提要求（File 事件为 0），
	// 而"这一轮为了这个文件做了哪些事"里它恰恰是最该读的那条。Events=0 时由调用方标注
	// "未直接碰过"，不假装它改过文件。
	add := func(sid, via, parentOf string) {
		if seen[sid] {
			return
		}
		n, first, last, err := trailNeighborTouches(db, q, sid)
		if err != nil {
			seen[sid] = true
			return
		}
		seen[sid] = true
		var title, proj string
		_ = db.R().QueryRow(`SELECT COALESCE(title,''), COALESCE(project,'') FROM sessions WHERE id = ?`, sid).
			Scan(&title, &proj)
		rows = append(rows, TrailRow{SessionID: sid, Title: title, Project: proj,
			Events: n, FirstTS: first, LastTS: last, Via: via, ParentID: parentOf})
	}
	for _, id := range ids {
		// 这条是谁的父 / 有没有父
		if p, err := db.SessionParent(id); err == nil && p != "" && !seen[p] {
			add(p, "parent", "")
		}
		if kids, err := db.SessionChildren(id, 8); err == nil {
			for _, k := range kids {
				if !seen[k.ID] {
					add(k.ID, "child", id)
				}
			}
		}
		if len(rows) >= limit*2 { // 一跳最多把结果翻倍，再多人也不会读
			break
		}
	}
	return rows
}

// testsPatterns 测试/构建跑批的特征串（小写比）。宁可少列，也不要拿"go run"当测试。
var testsPatterns = []string{
	"go test", "go vet", "staticcheck", "golangci-lint",
	"npm test", "npm run test", "pnpm test", "pnpm run test", "yarn test",
	"pytest", "python -m pytest", "cargo test", "make test", "make check",
	"vitest", "jest", "playwright test", "go build", "pnpm build", "npm run build",
}

// TestWeek 一周的测试跑批。
type TestWeek struct {
	Week   string `json:"week"` // 2026-W48
	Runs   int    `json:"runs"`
	Failed int    `json:"failed"` // exit_code != 0（没记到结果的不计）
	Known  int    `json:"known"`  // 有 exit_code 的条数（分母）
}

// Tests 测试/构建跑批按周统计（哪一周开始红了）。
//
// 为什么要配对 tool_call 与 tool_result：命令在 call 上（text + tool_name），退出码在 result 上，
// 事件表没有 tool_call_id 列，只能按"同一会话 + 同一 tool_name + turn_idx 之后第一条 result"配对。
// 这是启发式，所以输出里分开报「有退出码的条数」，不假装 100% 配对成功。
func Tests(db *store.DB, weeks int) ([]TestWeek, error) {
	if weeks <= 0 {
		weeks = 12
	}
	rows, err := db.R().Query(`SELECT session_id, turn_idx, ts, tool_name, text FROM events
		WHERE kind = 'tool_call' AND tool_name IN ('bash','powershell')
		ORDER BY ts`)
	if err != nil {
		return nil, err
	}
	type call struct {
		sid  string
		idx  int
		ts   int64
		tool string
	}
	var calls []call
	for rows.Next() {
		var sid, tool, text string
		var idx int
		var ts int64
		if err := rows.Scan(&sid, &idx, &ts, &tool, &text); err != nil {
			rows.Close()
			return nil, err
		}
		low := strings.ToLower(text)
		hit := false
		for _, p := range testsPatterns {
			if strings.Contains(low, p) {
				hit = true
				break
			}
		}
		if hit {
			calls = append(calls, call{sid: sid, idx: idx, ts: ts, tool: tool})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	byWeek := map[string]*TestWeek{}
	for _, c := range calls {
		var code sql.NullInt64
		err := db.R().QueryRow(`SELECT exit_code FROM events
			WHERE session_id = ?1 AND tool_name = ?2 AND kind = 'tool_result' AND turn_idx >= ?3
			ORDER BY turn_idx LIMIT 1`, c.sid, c.tool, c.idx).Scan(&code)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		y, w := time.UnixMilli(c.ts).ISOWeek()
		key := fmt.Sprintf("%04d-W%02d", y, w)
		wk := byWeek[key]
		if wk == nil {
			wk = &TestWeek{Week: key}
			byWeek[key] = wk
		}
		wk.Runs++
		if code.Valid {
			wk.Known++
			if code.Int64 != 0 {
				wk.Failed++
			}
		}
	}
	var out []TestWeek
	for _, wk := range byWeek {
		out = append(out, *wk)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Week < out[j].Week })
	if len(out) > weeks {
		out = out[len(out)-weeks:]
	}
	return out, nil
}

// WIP 最近一个会话干到哪儿了（接手前先看这个）。
type WIPInfo struct {
	SessionID string   `json:"session_id"`
	Title     string   `json:"title"`
	Project   string   `json:"project"`
	StartedAt int64    `json:"started_at"`
	LastTS    int64    `json:"last_ts"`
	UserTurns []string `json:"user_turns"`
	Files     []string `json:"files"`
	Commands  []string `json:"commands"`
}

// WIP 取最近一个会话的现场：最后几条用户提问 + 动过的文件 + 最后跑的命令。
//
// 为什么这些三样：接手的人要的是"他在追什么（提问）、改到哪（文件）、跑过什么（命令）"，
// 而不是完整事件流 —— 完整流用 `mnemo sessions show`。
func WIP(db *store.DB, project string) (*WIPInfo, error) {
	var w WIPInfo
	err := db.R().QueryRow(`SELECT id, COALESCE(title,''), COALESCE(project,''), started_at
		FROM sessions WHERE deleted_at IS NULL AND (?1 = '' OR project = ?1)
		ORDER BY started_at DESC LIMIT 1`, project).
		Scan(&w.SessionID, &w.Title, &w.Project, &w.StartedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := db.R().QueryRow(`SELECT COALESCE(MAX(ts),0) FROM events WHERE session_id = ?1`, w.SessionID).
		Scan(&w.LastTS); err != nil {
		return nil, err
	}
	// 最后 5 条用户提问（提问换话题，是意图最密的信号）
	rows, err := db.R().Query(`SELECT text FROM events WHERE session_id = ?1
		AND role = 'user' AND kind = 'turn' AND length(text) > 4
		ORDER BY turn_idx DESC LIMIT 5`, w.SessionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			w.UserTurns = append(w.UserTurns, oneLine(t, 120))
		}
	}
	rows.Close()
	// 动过的文件（最近的在前）
	if files, err := db.SessionFiles(w.SessionID, 8); err == nil {
		w.Files = files
	}
	rows, err = db.R().Query(`SELECT text FROM events WHERE session_id = ?1
		AND kind = 'tool_call' AND tool_name IN ('bash','powershell')
		ORDER BY turn_idx DESC LIMIT 5`, w.SessionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			w.Commands = append(w.Commands, CommandText(t))
		}
	}
	rows.Close()
	return &w, rows.Err()
}

// CommandText 把 tool_call 的载荷压成"人读的那条命令"。
//
// 不同 harness 存法不同：有的是裸命令（`go test ./...`），有的是 `{"command":"cd … && …"}`
// 或 `{"cmd":"…"}` 的 JSON 载荷（pi 的 bash 工具就是这样）。展示时不把它压平，
// 交接包里就会出现 `{"command":"cd …` 这种一眼看不懂的东西。
func CommandText(s string) string {
	t := strings.TrimSpace(s)
	if !strings.Contains(t, `"command"`) && !strings.HasPrefix(t, "{") {
		return oneLine(t, 200) // 裸命令（claude/codex 的存法）
	}
	// pi 的载荷会长这样：{"command":"…"}、{"commands":[{"command":"…"}]}、{"questions":[…]}
	// 所以一律深度优先找第一个 command/cmd 值，而不是只看顶层键。
	if v := jsonCommand(t); v != "" {
		return oneLine(unescapePayload(v), 200)
	}
	if m := sigCommand.FindStringSubmatch(t); m != nil && len(m[1]) > 0 {
		return oneLine(unescapePayload(m[1]), 200)
	}
	// 最后一道兑底：JSON 有多层转义/被截断时正则也对不上，但至少把载荷外壳剥掉，
	//	别让 `sessions how` 的每一行都以 `{"command":` 开头（实测这类占少数但刺眼）。
	if i := strings.Index(t, `"command"`); i >= 0 {
		rest := strings.TrimLeft(t[i+len(`"command"`):], `: `)
		rest = strings.TrimPrefix(rest, `"`)
		rest = strings.TrimSuffix(rest, `"}`)
		rest = strings.TrimSuffix(rest, `"`)
		return oneLine(unescapePayload(rest), 200)
	}
	return oneLine(unescapePayload(t), 200)
}

// jsonCommand 在任意层级的 JSON 里找第一个命令字段。
func jsonCommand(t string) string {
	var v any
	if json.Unmarshal([]byte(t), &v) != nil {
		return ""
	}
	var walk func(any) string
	walk = func(x any) string {
		switch y := x.(type) {
		case map[string]any:
			for _, k := range []string{"command", "cmd", "shell_command", "script"} {
				if s, ok := y[k].(string); ok && strings.TrimSpace(s) != "" {
					return s
				}
			}
			for _, val := range y {
				if s := walk(val); s != "" {
					return s
				}
			}
		case []any:
			for _, val := range y {
				if s := walk(val); s != "" {
					return s
				}
			}
		}
		return ""
	}
	return walk(v)
}

// unescapePayload JSON 里剩下的转义（\n / \t / \"）在终端里不该原样露出来。
func unescapePayload(t string) string {
	t = strings.ReplaceAll(t, `\"`, `"`)
	t = strings.ReplaceAll(t, `\n`, " ")
	t = strings.ReplaceAll(t, `\t`, " ")
	return t
}

// projectDisplayName 项目路径 → 人认的短名（末尾两段够了：仓库名 + 上一级）。
//
// 与 cmd 层的 projectName 同一个规则，但那是渲染用的（只给一段）；
// 统计要合并不同机器上的同一仓库，所以这里自己实现一份、不跨包依赖 cmd。
func projectDisplayName(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "(未标注)"
	}
	if p == "*" {
		return "*"
	}
	parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return p
	}
	if len(parts) == 1 {
		return parts[0]
	}
	// 家目录不是"项目"：pi 在非仓库目录里跑时 cwd 就是 ~，统计里它该单独一栏，
	// 否则 300 个会话会跟恰好同名的仓库并成一行（真库上撞过）。
	parent := strings.ToLower(parts[len(parts)-2])
	if parent == "users" || parent == "home" {
		return "(家目录)"
	}
	return parts[len(parts)-2] + "/" + parts[len(parts)-1]
}

// placeholders 生成 ?,?,? 。
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func toAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

// oneLine 压成一行、按 rune 截断。
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// Friction 反复出现的失败：失败的 tool_result（exit_code≠0）按"错误签名"聚类。
//
// 为什么按签名而不是按原文：同一个失败每次的路径、行号、哈希、时间戳都不一样，
// 原文计数会把同一件事拆成几十条。签名把"看起来不同的同一件事"折到一起
// （docs/bench-tuning.md 的旧口径里，这一层是"errmap"）。
type FrictionRow struct {
	Signature string `json:"signature"`      // 归一化后的错误指纹
	Sample    string `json:"sample"`         // 一条原始样例（首 160 字）
	Sessions  int    `json:"sessions"`       // 几个会话踩过（比次数有用）
	Hits      int    `json:"hits"`           // 总次数
	FirstTS   int64  `json:"first_ts"`       // 首次
	LastTS    int64  `json:"last_ts"`        // 最近
	ExitCode  int    `json:"exit_code"`      // 最常见退出码
	Flow      string `json:"flow,omitempty"` // 退化用：最近一次出现在哪条命令
}

// Friction 扫失败的 tool_result，按签名聚类，按"几个会话踩过"排序。
//
// 只覆盖**有退出码**的失败（`exit_code IS NOT NULL AND exit_code <> 0`）：
// 老会话很多没记退出码，把"文本里带 error"也算进来会把正常输出里的 error 字样算成失败
// （实测噪声远大于信号）。覆盖不到的用 `sessions trail` / `recall` 兜。
func Friction(db *store.DB, sinceDays int, limit int) ([]FrictionRow, error) {
	if limit <= 0 {
		limit = 15
	}
	q := `SELECT e.session_id, e.ts, e.text, e.exit_code FROM events e
		JOIN sessions s ON s.id = e.session_id
		WHERE s.deleted_at IS NULL AND e.kind = 'tool_result'
		  AND e.exit_code IS NOT NULL AND e.exit_code <> 0`
	args := []any{}
	if sinceDays > 0 {
		q += ` AND e.ts >= ?1`
		args = append(args, time.Now().AddDate(0, 0, -sinceDays).UnixMilli())
	}
	q += ` ORDER BY e.ts DESC LIMIT 20000`
	rows, err := db.R().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type agg struct {
		f       FrictionRow
		session map[string]struct{}
		codes   map[int]int
	}
	groups := map[string]*agg{}
	for rows.Next() {
		var sid, text string
		var ts int64
		var code int
		if err := rows.Scan(&sid, &ts, &text, &code); err != nil {
			return nil, err
		}
		sig := ErrorSignature(text)
		if sig == "" {
			continue
		}
		g := groups[sig]
		if g == nil {
			g = &agg{f: FrictionRow{Signature: sig, Sample: oneLine(text, 160), FirstTS: ts, LastTS: ts},
				session: map[string]struct{}{}, codes: map[int]int{}}
			groups[sig] = g
		}
		g.session[sid] = struct{}{}
		g.codes[code]++
		g.f.Hits++
		if ts < g.f.FirstTS {
			g.f.FirstTS = ts
		}
		if ts > g.f.LastTS {
			g.f.LastTS = ts
			g.f.Sample = oneLine(text, 160)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []FrictionRow
	for _, g := range groups {
		g.f.Sessions = len(g.session)
		best, n := 0, -1
		for code, c := range g.codes {
			if c > n {
				best, n = code, c
			}
		}
		g.f.ExitCode = best
		out = append(out, g.f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Sessions != out[j].Sessions {
			return out[i].Sessions > out[j].Sessions
		}
		return out[i].Hits > out[j].Hits
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ErrorSignature 错误指纹：把"同一件事的不同次"折到一起。
//
// 折叠的三类东西是实测里噪声最大的：路径（同一文件在不同机器/项目下绝对路径不同）、
// 数字（行号、端口、字节数、耗时）、提交哈希。折叠后再截断，
// 于是"open …/a.go:42" 与 "open …/b.go:777" 是同一个指纹。
var (
	sigPath  = regexp.MustCompile(`[\w.@~-]*[/\\][\w.@~/-]*`)
	sigHash  = regexp.MustCompile(`\b[0-9a-f]{7,}\b`)
	sigNum   = regexp.MustCompile(`\d+`)
	sigSpace = regexp.MustCompile(`\s+`)
	// tool_call 载荷里 command 的值（JSON 不完整时的兑底提取）
	sigCommand = regexp.MustCompile(`"command"\s*:\s*"((?:[^"\\]|\\.)*)"`)
)

// ErrorSignature 错误指纹（空 = 这段输出不像错误，不进统计）。
func ErrorSignature(text string) string {
	s := strings.ToLower(oneLine(text, 400))
	if s == "" {
		return ""
	}
	// 没有错误迹象（exit 非零但只打了进度）的不算失败指纹
	markers := []string{"error", "fail", "fatal", "traceback", "exception", "panic", "报错", "失败",
		"not found", "no such file", "denied", "refused", "timeout"}
	hit := false
	for _, m := range markers {
		if strings.Contains(s, m) {
			hit = true
			break
		}
	}
	if !hit {
		return ""
	}
	s = sigHash.ReplaceAllString(s, "#")
	s = sigPath.ReplaceAllString(s, "~path")
	s = sigNum.ReplaceAllString(s, "#")
	s = sigSpace.ReplaceAllString(s, " ")
	if len([]rune(s)) > 160 {
		s = string([]rune(s)[:160])
	}
	return strings.TrimSpace(s)
}

// HowRow 一条命令的复现次数。
type HowRow struct {
	Command  string   `json:"command"`
	Count    int      `json:"count"`
	Sessions []string `json:"sessions"`
	LastTS   int64    `json:"last_ts"`
}

// How 某个主题"当时到底跑的是什么命令"：先按主题召回到会话，再统计这些会话里的 tool_call。
//
// 与 `sessions files` 同一个套路（召回定范围、结构化列给答案）：问"部署怎么做的"时，
// 人要知道的是命令，不是"哪句话提到了部署"。
func How(ctx context.Context, db *store.DB, query string, sessions int, limit int) ([]HowRow, []string, error) {
	if sessions <= 0 {
		sessions = 5
	}
	if limit <= 0 {
		limit = 12
	}
	r := retrieve.New(db)
	opts := retrieve.DefaultOptions()
	opts.Mode = "orient"
	opts.Limit = sessions * 2
	hits, _, err := r.Recall(ctx, query, opts)
	if err != nil {
		return nil, nil, err
	}
	var sids []string
	seen := map[string]struct{}{}
	for _, h := range hits {
		if strings.HasPrefix(h.SessionID, "note:") || strings.HasPrefix(h.SessionID, "page:") {
			continue
		}
		if _, dup := seen[h.SessionID]; dup {
			continue
		}
		seen[h.SessionID] = struct{}{}
		sids = append(sids, h.SessionID)
		if len(sids) >= sessions {
			break
		}
	}
	if len(sids) == 0 {
		return nil, nil, nil
	}
	rows, err := db.R().Query(`SELECT session_id, ts, text FROM events
		WHERE kind = 'tool_call' AND tool_name IN ('bash','powershell')
		  AND session_id IN (`+placeholders(len(sids))+`) ORDER BY ts`, toAny(sids)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type agg struct {
		row  HowRow
		seen map[string]struct{}
	}
	groups := map[string]*agg{}
	for rows.Next() {
		var sid, text string
		var ts int64
		if err := rows.Scan(&sid, &ts, &text); err != nil {
			return nil, nil, err
		}
		cmd := oneLine(CommandText(text), 120)
		if cmd == "" {
			continue
		}
		g := groups[cmd]
		if g == nil {
			g = &agg{row: HowRow{Command: cmd}, seen: map[string]struct{}{}}
			groups[cmd] = g
		}
		g.row.Count++
		if _, dup := g.seen[sid]; !dup {
			g.seen[sid] = struct{}{}
			g.row.Sessions = append(g.row.Sessions, sid)
		}
		if ts > g.row.LastTS {
			g.row.LastTS = ts
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var out []HowRow
	for _, g := range groups {
		out = append(out, g.row)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].Sessions) != len(out[j].Sessions) {
			return len(out[i].Sessions) > len(out[j].Sessions)
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].LastTS > out[j].LastTS
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, sids, nil
}

// Handoff 下一班要拿走的东西：现场（wip）+ 最近落定的笔记 + 最后一条回复里没做完的项。
type HandoffInfo struct {
	WIP   *WIPInfo   `json:"wip"`
	Notes []NoteLine `json:"notes"`
	// Next 最后一条 assistant 回复里的"下一步/待办/TODO"行（原句，不改写）
	Next []string `json:"next"`
}

// NoteLine 一条落定的笔记（只带渲染要的字段）。
type NoteLine struct {
	ID   int64  `json:"id"`
	Text string `json:"text"`
	When int64  `json:"when"`
}

// Handoff 组装交接包。
//
// 为什么这三块就够：接手的 agent 需要的是"现场（改到哪）+ 已定的（别再翻案）+ 没做完的"。
// 完整的对话流归 `sessions show`，不进交接包（它的字节预算给不出重点）。
func Handoff(db *store.DB, project string, noteDays int) (*HandoffInfo, error) {
	w, err := WIP(db, project)
	if err != nil {
		return nil, err
	}
	h := &HandoffInfo{WIP: w}
	if noteDays <= 0 {
		noteDays = 14
	}
	since := time.Now().AddDate(0, 0, -noteDays).UnixMilli()
	notes, err := db.ListNotes(project, "", "accepted", 40)
	if err != nil {
		return nil, err
	}
	if len(notes) == 0 && project != "" {
		// note.project 与 sessions.project 不是同一套写法（笔记常写机器根目录）；
		// 按会话项目过滤不到时放宽到全部 —— 交接包宁可多一条，也不要"已定"这一段是空的。
		notes, err = db.ListNotes("", "", "accepted", 40)
		if err != nil {
			return nil, err
		}
	}
	for _, n := range notes {
		if n.UpdatedAt < since {
			continue
		}
		h.Notes = append(h.Notes, NoteLine{ID: n.ID, Text: oneLine(n.Text, 200), When: n.UpdatedAt})
		if len(h.Notes) >= 12 {
			break
		}
	}
	if w != nil {
		// 最后一条 assistant 回复里"没做完"的那些行：下一步/待办/TODO/未做/还需要
		var last string
		err := db.R().QueryRow(`SELECT CAST(substr(CAST(text AS BLOB),1,4000) AS TEXT) FROM events
			WHERE session_id = ?1 AND role = 'assistant' AND kind = 'turn'
			ORDER BY turn_idx DESC LIMIT 1`, w.SessionID).Scan(&last)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		h.Next = nextLines(last, 6)
	}
	return h, nil
}

// nextLines 从一段回复里挑"下一步/待办"的行（原句，不改写 —— 它要能对着原文核对）。
func nextLines(text string, limit int) []string {
	keys := []string{"下一步", "接下来", "待办", "未做", "没做", "还需要", "todo", "next step", "follow-up"}
	var out []string
	for _, ln := range strings.Split(text, "\n") {
		s := strings.TrimSpace(strings.TrimLeft(ln, "-*•0123456789. "))
		if s == "" || len([]rune(s)) < 6 {
			continue
		}
		low := strings.ToLower(s)
		for _, k := range keys {
			if strings.Contains(low, k) {
				out = append(out, oneLine(s, 140))
				break
			}
		}
		if len(out) >= limit {
			break
		}
	}
	return out
}

// Stats 库的总量、项目分布与周活动。
//
// 与 `mnemo status` 的分工：status 报"采集源/游标/最后一次索引"（运维视角），
// stats 报"这个库里到底有什么、按项目和时间怎么分布"（内容视角）。
type Stats struct {
	Sessions int            `json:"sessions"`
	Events   int            `json:"events"`
	Notes    int            `json:"notes"`
	Pages    int            `json:"pages"`
	Cards    int            `json:"cards"`
	Commits  int            `json:"commits"`
	Projects []ProjectStat  `json:"projects"`
	Weeks    []WeekActivity `json:"weeks"`
	FirstTS  int64          `json:"first_ts"`
	LastTS   int64          `json:"last_ts"`
}

// ProjectStat 一个项目的规模。
type ProjectStat struct {
	Project  string `json:"project"`
	Sessions int    `json:"sessions"`
	Events   int    `json:"events"`
	LastTS   int64  `json:"last_ts"`
}

// WeekActivity 一周的会话数（按会话开始时间）。
type WeekActivity struct {
	Week     string `json:"week"`
	Sessions int    `json:"sessions"`
}

// Stats 汇总：总量 + 前 N 个项目 + 最近 weeks 周的活动。
func ComputeStats(db *store.DB, projects, weeks int) (*Stats, error) {
	if projects <= 0 {
		projects = 8
	}
	if weeks <= 0 {
		weeks = 12
	}
	st := &Stats{}
	counts := []struct {
		tbl string
		dst *int
	}{
		{"sessions", &st.Sessions}, {"events", &st.Events}, {"notes", &st.Notes},
		{"pages", &st.Pages}, {"cards", &st.Cards}, {"session_commits", &st.Commits},
	}
	for _, c := range counts {
		q := `SELECT COUNT(*) FROM ` + c.tbl
		if c.tbl == "sessions" {
			q += ` WHERE deleted_at IS NULL`
		}
		if err := db.R().QueryRow(q).Scan(c.dst); err != nil {
			return nil, err
		}
	}
	_ = db.R().QueryRow(`SELECT COALESCE(MIN(started_at),0), COALESCE(MAX(started_at),0)
		FROM sessions WHERE deleted_at IS NULL`).Scan(&st.FirstTS, &st.LastTS)

	rows, err := db.R().Query(`SELECT COALESCE(project,''), COUNT(*) AS n,
		(SELECT COUNT(*) FROM events e WHERE e.session_id IN
			(SELECT id FROM sessions s2 WHERE COALESCE(s2.project,'') = COALESCE(s.project,''))),
		MAX(started_at)
		FROM sessions s WHERE deleted_at IS NULL
		GROUP BY COALESCE(project,'') ORDER BY n DESC LIMIT ?1`, projects)
	if err != nil {
		return nil, err
	}
	// 按**显示名**合并：同一仓库在不同机器/不同根目录下 project 字符串不同
	// （`/Users/x/proj` 与 `D:\\work\\proj`），短名相同就是同一个项目 ——
	// 不合并的话统计里会出现两行同名项目（实测真库上 demo-repo 就分成了两行）。
	merged := map[string]*ProjectStat{}
	var order []string
	for rows.Next() {
		var p ProjectStat
		if err := rows.Scan(&p.Project, &p.Sessions, &p.Events, &p.LastTS); err != nil {
			rows.Close()
			return nil, err
		}
		name := projectDisplayName(p.Project)
		m := merged[name]
		if m == nil {
			m = &ProjectStat{Project: name}
			merged[name] = m
			order = append(order, name)
		}
		m.Sessions += p.Sessions
		m.Events += p.Events
		if p.LastTS > m.LastTS {
			m.LastTS = p.LastTS
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, name := range order {
		st.Projects = append(st.Projects, *merged[name])
	}
	sort.SliceStable(st.Projects, func(i, j int) bool { return st.Projects[i].Sessions > st.Projects[j].Sessions })
	if len(st.Projects) > projects {
		st.Projects = st.Projects[:projects]
	}

	// 周活动：跨越多年的库按 ISO 周分桶（会话数，不是事件数 —— 事件数几乎全由长会话决定）
	wk := map[string]int{}
	rows, err = db.R().Query(`SELECT started_at FROM sessions WHERE deleted_at IS NULL ORDER BY started_at`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			rows.Close()
			return nil, err
		}
		y, w := time.UnixMilli(ts).ISOWeek()
		wk[fmt.Sprintf("%04d-W%02d", y, w)]++
	}
	rows.Close()
	var keys []string
	for k := range wk {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > weeks {
		keys = keys[len(keys)-weeks:]
	}
	for _, k := range keys {
		st.Weeks = append(st.Weeks, WeekActivity{Week: k, Sessions: wk[k]})
	}
	return st, nil
}

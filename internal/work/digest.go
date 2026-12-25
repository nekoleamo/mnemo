package work

import (
	"context"
	"database/sql"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/redact"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 这一族是"把库里已经有的东西按不同视角读出来"（log / brief / share / ctx /
// recap / fix / blame / resume）。共同点：**全是只读**，不新增任何写入路径 ——
// 所以做法统一成"SQL + 渲染"，不碰索引/召回。

// ---- log：召回与注入的记账 ----

// LogRow 一次召回（query_log）或一次注入（inject_log）的流水行。
type LogRow struct {
	TS        int64  `json:"ts"`
	Mode      string `json:"mode"` // recall|context|inject
	Bytes     int64  `json:"bytes"`
	Hits      int    `json:"hits"`
	LatencyMS int    `json:"latency_ms,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// Q 查询原文。**默认不打印**（见 LogRows 的注释）：mnemo 的评测集就在同一个库里，
	// 打印一次查询就等于把那条 needle 变成"两个会话都有"（§86 的教训）。
	Q string `json:"q,omitempty"`
}

// QueryLog 最近 N 条召回/注入记账（两个表 union，按时间倒序）。
//
// 为什么把 inject_log 也算进来：注入才是"每轮真的付出去的那 800 B"，
// 只看 query_log 会漏掉"注入了但没记召回"的那一半。
func QueryLog(db *store.DB, limit int) ([]LogRow, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := db.R().Query(`
		SELECT ts, mode, COALESCE(bytes,0), COALESCE(result_n,0), COALESCE(latency_ms,0), COALESCE(q,'')
		FROM query_log
		WHERE COALESCE(mode,'') <> 'inject_skip'
		UNION ALL
		SELECT ts, 'inject' AS mode, COALESCE(bytes,0), 0 AS result_n, 0 AS latency_ms, '' AS q
		FROM inject_log
		ORDER BY ts DESC LIMIT ?1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogRow
	for rows.Next() {
		var r LogRow
		if err := rows.Scan(&r.TS, &r.Mode, &r.Bytes, &r.Hits, &r.LatencyMS, &r.Q); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastInject 最近一次注入的完整条目（inject_log.items_json）。
func LastInject(db *store.DB) (*LogRow, string, error) {
	var r LogRow
	var items sql.NullString
	var hook string
	err := db.R().QueryRow(`SELECT ts, COALESCE(bytes,0), COALESCE(session_id,''), COALESCE(items_json,''), COALESCE(hook,'')
		FROM inject_log ORDER BY ts DESC LIMIT 1`).
		Scan(&r.TS, &r.Bytes, &r.SessionID, &items, &hook)
	if err != nil {
		return nil, "", err
	}
	r.Mode = "inject(" + hook + ")"
	return &r, items.String, nil
}

// ---- brief：一眼看"这周记忆系统在干什么" ----

// BriefInfo 概览（六行：现场/已落定/没做完/碰过的文件/跑过的命令/下一步）。
type BriefInfo struct {
	Sessions      int            `json:"sessions"`
	TodaySessions int            `json:"today_sessions"`
	TodayRecalls  int            `json:"today_recalls"`
	WeekSessions  int            `json:"week_sessions"`
	WeekRecalls   int            `json:"week_recalls"`
	Recent        []BriefSession `json:"recent"`
	Frictions     int            `json:"frictions"`
	Notes         int            `json:"notes"`
	Pages         int            `json:"pages"`
}

// BriefSession 最近会话的一行。
type BriefSession struct {
	ID      string `json:"id"`
	Short   string `json:"short"`
	Project string `json:"project"`
	Harness string `json:"harness"`
	Title   string `json:"title"`
	When    string `json:"when"`
}

// Brief 生成概览。
func Brief(db *store.DB, recent int) (*BriefInfo, error) {
	if recent <= 0 {
		recent = 5
	}
	b := &BriefInfo{}
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).UnixMilli()
	weekStart := dayStart - 6*86400000

	count := func(q string, args ...any) int {
		var n int
		if err := db.R().QueryRow(q, args...).Scan(&n); err != nil {
			return 0
		}
		return n
	}
	b.Sessions = count(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL`)
	b.TodaySessions = count(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL AND started_at >= ?1`, dayStart)
	b.WeekSessions = count(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL AND started_at >= ?1`, weekStart)
	// 召回次数：query_log 里非 inject 的模式（inject 单独算"注入"）。
	//
	// `doc`/`ent` 也排除：它们是**另一层的检索**（外部文档/实体），
	// 混进来会让"今天召回了几次"这个数的含义跟着多一个入口默默变。
	b.TodayRecalls = count(`SELECT COUNT(*) FROM query_log WHERE ts >= ?1 AND mode NOT IN ('inject','inject_skip','doc','ent')`, dayStart)
	b.WeekRecalls = count(`SELECT COUNT(*) FROM query_log WHERE ts >= ?1 AND mode NOT IN ('inject','inject_skip','doc','ent')`, weekStart)
	b.Notes = count(`SELECT COUNT(*) FROM notes`)
	b.Pages = count(`SELECT COUNT(*) FROM pages`)

	rows, err := db.R().Query(`SELECT id, COALESCE(project,''), COALESCE(harness,''), COALESCE(title,''), started_at
		FROM sessions WHERE deleted_at IS NULL ORDER BY started_at DESC LIMIT ?1`, recent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s BriefSession
		var ts int64
		if err := rows.Scan(&s.ID, &s.Project, &s.Harness, &s.Title, &ts); err != nil {
			return nil, err
		}
		s.Short = shortID(s.ID)
		s.When = ago(ts)
		b.Recent = append(b.Recent, s)
	}
	return b, rows.Err()
}

// ---- share：一条会话的脱敏摘要（粘到别处用） ----

// Share 把一条会话渲染成"可以粘出去"的 markdown：项目/harness/日期 + 每轮提问与结论。
//
// 三条规矩：① 只取 user/assistant 轮次（工具调用只留命令名）；② 每段都过一遍 redact
// （凭据、URL 内嵌口令）；③ 单段截断 —— 这是摘要不是备份（要全文用 `sessions show`）。
func Share(db *store.DB, sid string, maxTurns, maxRunes int) (string, error) {
	var project, harness, title string
	var started int64
	if err := db.R().QueryRow(`SELECT COALESCE(project,''), COALESCE(harness,''), COALESCE(title,''), started_at
		FROM sessions WHERE id = ?1`, sid).Scan(&project, &harness, &title, &started); err != nil {
		return "", err
	}
	if maxTurns <= 0 {
		maxTurns = 40
	}
	if maxRunes <= 0 {
		maxRunes = 600
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# mnemo share: %s\n\n", sid)
	fmt.Fprintf(&b, "- Project: %s\n- Harness: %s\n- Date: %s\n",
		projectDisplayName(project), harness, time.UnixMilli(started).UTC().Format(time.RFC3339))
	if title != "" {
		fmt.Fprintf(&b, "- Title: %s\n", redactText(title))
	}
	b.WriteString("\n")

	rows, err := db.R().Query(`SELECT role, kind, COALESCE(tool_name,''), text
		FROM events WHERE session_id = ?1 AND role IN ('user','assistant')
		ORDER BY turn_idx, id LIMIT ?2`, sid, maxTurns*4)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	turns := 0
	for rows.Next() {
		var role, kind, tool, text string
		if err := rows.Scan(&role, &kind, &tool, &text); err != nil {
			return "", err
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if turns >= maxTurns {
			b.WriteString("\n（还有更多轮次，用 `mnemo sessions show` 看全文）\n")
			break
		}
		turns++
		head := "## " + role
		if kind == "tool_call" && tool != "" {
			head += " · " + tool
		}
		b.WriteString(head + "\n\n")
		b.WriteString(redactText(oneLine(text, maxRunes)) + "\n\n")
	}
	return b.String(), rows.Err()
}

// ---- ctx：可粘贴的上下文（一条会话的提问+结论+改动） ----

// Context 生成"给另一个 agent 的上下文"：每轮提问、结论、以及编辑过的代码（删除/新增行）。
func Context(db *store.DB, sid string, maxTurns, maxRunes int) (string, error) {
	var project, harness string
	var started int64
	if err := db.R().QueryRow(`SELECT COALESCE(project,''), COALESCE(harness,''), started_at
		FROM sessions WHERE id = ?1`, sid).Scan(&project, &harness, &started); err != nil {
		return "", err
	}
	if maxTurns <= 0 {
		maxTurns = 20
	}
	if maxRunes <= 0 {
		maxRunes = 400
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# mnemo context: %s · %s · %s · %s\n\n",
		harness, projectDisplayName(project), sid, time.UnixMilli(started).Format("2006-01-02"))

	rows, err := db.R().Query(`SELECT role, kind, COALESCE(tool_name,''), COALESCE(path,''), text
		FROM events WHERE session_id = ?1 AND role IN ('user','assistant')
		ORDER BY turn_idx, id LIMIT ?2`, sid, maxTurns*4)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var role, kind, tool, path, text string
		if err := rows.Scan(&role, &kind, &tool, &path, &text); err != nil {
			return "", err
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if n >= maxTurns {
			b.WriteString("\n（已截断）\n")
			break
		}
		n++
		fmt.Fprintf(&b, "## %s\n\n", role)
		b.WriteString(redactText(oneLine(text, maxRunes)) + "\n\n")
		// 编辑事件：把"删了什么、加了什么"按行贴出来（agent 最需要的是这个）
		if kind == "tool_call" && (tool == "edit" || tool == "Edit" || tool == "write") && path != "" {
			if spans, err := RestoreSpans(db, path, 0); err == nil {
				for i, s := range spans {
					if i >= 3 || s.EventID == 0 {
						continue
					}
					if s.NewText == "" && s.OldText == "" {
						continue
					}
					fmt.Fprintf(&b, "```diff\n%s\n```\n\n", redactText(diffLines(s.OldText, s.NewText)))
				}
			}
		}
	}
	return b.String(), rows.Err()
}

// ---- recap：这周定下了什么（按项目分组） ----

// RecapItem 一条"周结论"（来源是会话卡 digest，没有卡就用标题兜底）。
type RecapItem struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	Short     string `json:"short"`
	TS        int64  `json:"ts"`
	Text      string `json:"text"`
	Commits   string `json:"commits,omitempty"`
}

// Recap 最近 N 天的结论摘要（按项目分组、组内按时间倒序）。
func Recap(db *store.DB, sinceDays, limit int) ([]RecapItem, error) {
	if sinceDays <= 0 {
		sinceDays = 7
	}
	if limit <= 0 {
		limit = 12
	}
	since := time.Now().AddDate(0, 0, -sinceDays).UnixMilli()
	rows, err := db.R().Query(`
		SELECT COALESCE(s.project,''), s.id, s.started_at,
		       COALESCE(NULLIF(c.digest,''), NULLIF(s.title,''), '(无摘要)')
		FROM sessions s LEFT JOIN cards c ON c.session_id = s.id
		WHERE s.deleted_at IS NULL AND s.started_at >= ?1
		ORDER BY s.started_at DESC LIMIT ?2`, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecapItem
	for rows.Next() {
		var r RecapItem
		if err := rows.Scan(&r.Project, &r.SessionID, &r.TS, &r.Text); err != nil {
			return nil, err
		}
		r.Short = shortID(r.SessionID)
		r.Project = projectDisplayName(r.Project)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 附上每个会话产出的 commit（`session_commits` 已有）
	for i := range out {
		var shas []string
		rs, err := db.R().Query(`SELECT sha FROM session_commits WHERE session_id = ?1 ORDER BY ts LIMIT 5`, out[i].SessionID)
		if err != nil {
			continue
		}
		for rs.Next() {
			var s string
			if rs.Scan(&s) == nil {
				shas = append(shas, s)
			}
		}
		rs.Close()
		if len(shas) > 0 {
			out[i].Commits = strings.Join(shas, " ")
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Project < out[b].Project })
	return out, nil
}

// ---- fix：这个错误之后跑过什么 ----

// FixRow 一条"错误之后执行的命令"。
type FixRow struct {
	Command  string   `json:"command"`
	Sessions []string `json:"sessions"`
	Count    int      `json:"count"`
}

// FixAfter 给一段错误文本，找出库里"同样的错之后跑过的命令"。
//
// 与 `sessions how` 的差别：how 是"这个主题相关的会话跑过什么"（主题可以任意），
// fix 是"**在这个错误之后**紧接着跑的命令" —— 错误本身是定位锚，所以只取 turn_idx 更大的
// tool_call，且优先"错后最近的那几条"（"你的历史当时是怎么做的"）。
func FixAfter(ctx context.Context, db *store.DB, errText string, sessions, limit int) ([]FixRow, []string, error) {
	if sessions <= 0 {
		sessions = 5
	}
	if limit <= 0 {
		limit = 8
	}
	return fixAfter(ctx, db, errText, sessions, limit)
}

func fixAfter(ctx context.Context, db *store.DB, errText string, sessions, limit int) ([]FixRow, []string, error) {
	_ = ctx
	needle := strings.TrimSpace(errText)
	if needle == "" {
		return nil, nil, fmt.Errorf("错误文本为空")
	}
	// 1) 先找"哪里报过这个错"（错误事件本身）
	rows, err := db.R().Query(`SELECT session_id, turn_idx, ts FROM events
		WHERE kind = 'tool_result' AND instr(text, ?1) > 0
		ORDER BY ts DESC LIMIT 200`, needle)
	if err != nil {
		return nil, nil, err
	}
	type loc struct {
		sid  string
		turn int
	}
	var locs []loc
	seen := map[string]bool{}
	for rows.Next() {
		var l loc
		var ts int64
		if err := rows.Scan(&l.sid, &l.turn, &ts); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if seen[l.sid] || len(locs) >= sessions {
			continue
		}
		seen[l.sid] = true
		locs = append(locs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(locs) == 0 {
		return nil, nil, nil
	}

	// 2) 每个会话里，取"错之后"的 tool_call 命令
	type agg struct {
		sessions map[string]bool
		count    int
	}
	groups := map[string]*agg{}
	var sids []string
	for _, l := range locs {
		sids = append(sids, shortID(l.sid))
		cs, err := db.R().Query(`SELECT text, COALESCE(tool_name,'') FROM events
			WHERE session_id = ?1 AND turn_idx > ?2 AND kind = 'tool_call'
			ORDER BY turn_idx, id LIMIT 20`, l.sid, l.turn)
		if err != nil {
			return nil, nil, err
		}
		for cs.Next() {
			var raw, tool string
			if cs.Scan(&raw, &tool) != nil {
				continue
			}
			// 只要"跑命令"的工具：问卷/编辑/搜索的载荷不是"修复手段"（实测不筛时全是 JSON）
			if !isShellTool(tool) {
				continue
			}
			cmd := CommandText(raw)
			if cmd == "" || strings.Contains(cmd, "mnemo ") {
				continue // 别把"我们自己跑评测"当成修复手段
			}
			g := groups[cmd]
			if g == nil {
				g = &agg{sessions: map[string]bool{}}
				groups[cmd] = g
			}
			g.sessions[shortID(l.sid)] = true
			g.count++
		}
		cs.Close()
	}
	var out []FixRow
	for cmd, g := range groups {
		var ss []string
		for s := range g.sessions {
			ss = append(ss, s)
		}
		sort.Strings(ss)
		out = append(out, FixRow{Command: cmd, Sessions: ss, Count: g.count})
	}
	sort.Slice(out, func(a, b int) bool {
		if len(out[a].Sessions) != len(out[b].Sessions) {
			return len(out[a].Sessions) > len(out[b].Sessions)
		}
		return out[a].Count > out[b].Count
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, sids, nil
}

// shellTools 会真正"跑一条命令"的工具名（小写）。
//
// 为什么白名单而不是黑名单：新 harness 会带来新工具名，但"跑命令"这件事的工具名是稳定的
// （bash / shell / run / exec…）；黑名单永远漏，而且一旦漏了就会把 JSON 载荷当成命令输出。
var shellTools = map[string]bool{
	"bash": true, "shell": true, "sh": true, "zsh": true, "run": true,
	"exec": true, "exec_command": true, "shell_command": true,
	"ctx_execute": true, "ctx_batch_execute": true, "context_execute": true,
	"run_command": true, "terminal": true, "command": true, "powershell": true,
}

func isShellTool(name string) bool {
	return shellTools[strings.ToLower(strings.TrimSpace(name))]
}

// ---- blame：这一行是谁改的 ----

// BlameLine 行级归因：git blame 拿 commit，再回查是哪个会话产出的。
type BlameLine struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	SHA       string `json:"sha"`
	Author    string `json:"author,omitempty"`
	CommitMsg string `json:"commit_msg,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Short     string `json:"short,omitempty"`
	Title     string `json:"title,omitempty"`
	When      string `json:"when,omitempty"`
}

// Blame 给 `<path>:<line>` 找"最后改这行的 commit + 产出它的会话"。
//
// 为什么行级要靠 git：编辑参数里只有 oldText/newText，**没有行号**（pi 的 edits 数组
// 语义是"把这段文本换成那段"，位置由文件内容决定）。所以行号只能从 git blame 拿，
// 再回查 `session_commits`（索引会话时已经记了 commit ↔ 会话）。
func Blame(db *store.DB, repoDir, path string, line int) (*BlameLine, error) {
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(repoDir, path)
	}
	args := []string{"blame", "--porcelain"}
	if line > 0 {
		args = append(args, "-L", fmt.Sprintf("%d,%d", line, line))
	}
	args = append(args, "--", abs)
	// 必须在仓库目录里跑：blame 的路径参数是绝对路径，但 git 要先把 cwd 认成仓库
	cmd := exec.Command("git", args...)
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git blame %s: %w", abs, err)
	}
	sha, author := "", ""
	msg := ""
	for _, ln := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(ln, "author "):
			author = strings.TrimPrefix(ln, "author ")
		case strings.HasPrefix(ln, "summary "):
			msg = strings.TrimPrefix(ln, "summary ")
		}
		if sha == "" && len(ln) > 40 && ln[40] == ' ' {
			sha = ln[:40]
		}
	}
	res := &BlameLine{Path: path, Line: line, SHA: sha, Author: author, CommitMsg: msg}
	if sha != "" {
		var sid, title string
		var started int64
		err := db.R().QueryRow(`SELECT sc.session_id, COALESCE(s.title,''), s.started_at
			FROM session_commits sc JOIN sessions s ON s.id = sc.session_id
			WHERE sc.sha = ?1 OR ?1 LIKE sc.sha || '%' OR sc.sha LIKE ?1 || '%'
			ORDER BY s.started_at DESC LIMIT 1`, sha[:minInt(len(sha), 12)]).Scan(&sid, &title, &started)
		if err == nil {
			res.SessionID, res.Title, res.When = sid, title, ago(started)
			res.Short = shortID(sid)
		}
	}
	return res, nil
}

// ---- resume：重开一条会话的命令 ----

// ResumeCommand 按 harness 生成"重开这条会话"的命令。
func ResumeCommand(harness, project, sid string) string {
	cd := ""
	if project != "" {
		cd = "cd " + shellQuote(project) + " && "
	}
	switch strings.ToLower(harness) {
	case "pi":
		// pi 的会话按目录存，--session 接受 id 前缀
		return cd + "pi --session " + sid
	case "claude":
		return cd + "claude --resume " + sid
	case "codex":
		return cd + "codex resume " + sid
	default:
		return "# 未知 harness：" + harness + "（会话文件见 mnemo sessions show " + sid + "）"
	}
}

// ---- 小工具 ----

func redactText(s string) string {
	out, _ := redact.Apply(s)
	return out
}

// diffLines 把"删了什么/加了什么"渲染成 diff 行（各截断到 12 行）。
func diffLines(oldText, newText string) string {
	var b strings.Builder
	lines := func(s string) []string {
		s = strings.TrimRight(s, "\n")
		if s == "" {
			return nil
		}
		ls := strings.Split(s, "\n")
		if len(ls) > 12 {
			ls = append(ls[:12], fmt.Sprintf("…（还有 %d 行）", len(ls)-12))
		}
		return ls
	}
	for _, l := range lines(oldText) {
		b.WriteString("- " + l + "\n")
	}
	for _, l := range lines(newText) {
		b.WriteString("+ " + l + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func ago(ms int64) string {
	if ms == 0 {
		return "-"
	}
	d := time.Since(time.UnixMilli(ms))
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	}
}

// shellQuote 给路径加引号（只在含空格/特殊字符时）。
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t'\"$`\\*?[]{}()<>|&;") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var _ = strconv.Itoa

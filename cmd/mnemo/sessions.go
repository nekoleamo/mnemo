package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// sessionsCmd 会话浏览：`ls` 列表 + `show` 看单个会话的事件流。
//
// 为什么单开一个命令（而不是给 recall 加参数）：recall 回答"哪些会话和这个词有关"，
// 这里回答"库里到底存了什么、这条会话里有哪些轮次"。两种意图不该共用一条路径
// （与文档层独立入口同一个理由）。
// 它也是可视化界面 M1 的前置：GUI 的"记忆浏览"页 = 这两个命令的 JSON。
func sessionsCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "sessions",
		Short: "会话浏览：ls / show，以及 files / trail / blame / fix / how / log / brief / ctx / share / recap / resume / handoff / wip / friction / origin / review / stats",
	}
	c.PersistentFlags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.AddCommand(sessionsLsCmd(&dbPath), sessionsShowCmd(&dbPath),
		sessionsFilesCmd(&dbPath), sessionsTrailCmd(&dbPath),
		sessionsTestsCmd(&dbPath), sessionsWIPCmd(&dbPath),
		sessionsFrictionCmd(&dbPath), sessionsHowCmd(&dbPath), sessionsHandoffCmd(&dbPath),
		sessionsOriginCmd(&dbPath), sessionsReviewCmd(&dbPath), sessionsStatsCmd(&dbPath),
		// 只读视角一族（log / brief / share / ctx / recap / fix / blame / resume）
		sessionsLogCmd(&dbPath), sessionsBriefCmd(&dbPath), sessionsShareCmd(&dbPath),
		sessionsCtxCmd(&dbPath), sessionsRecapCmd(&dbPath), sessionsFixCmd(&dbPath),
		sessionsBlameCmd(&dbPath), sessionsResumeCmd(&dbPath))
	return c
}

type sessionRow struct {
	ID        string `json:"id"`
	Short     string `json:"short"`
	Project   string `json:"project"`
	Harness   string `json:"harness"`
	Title     string `json:"title,omitempty"`
	StartedAt int64  `json:"started_at"`
	When      string `json:"when"`
	Turns     int    `json:"turns"`
	Events    int    `json:"events"`
}

func sessionsLsCmd(dbPath *string) *cobra.Command {
	var (
		project  string
		limit    int
		since    string
		jsonOut  bool
		grepText string
	)
	c := &cobra.Command{
		Use:   "ls",
		Short: "列会话（最近优先）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			// 越界值直接报错，不静默换成默认 20（否则输出条数与用户给的 --limit 对不上）
			if limit < 1 {
				return fmt.Errorf("--limit 必须 >= 1，拿到 %d", limit)
			}
			var sinceMS int64
			if since != "" {
				t, err := parseSince(since)
				if err != nil {
					return err
				}
				sinceMS = t
			}
			// 会话列表只有一处实现（querySessionRows）：GUI 的会话页/总览也走它，
			// 所以"界面上一套、CLI 一套"在结构上不存在。
			out, _, err := querySessionRows(db, sessionListFilter{
				Project: project, Q: grepText, SinceMS: sinceMS, Limit: limit,
			})
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if jsonOut {
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}
			for _, r := range out {
				fmt.Fprintf(w, "%s  %-10s %-28s %5d 事件  %s\n", r.Short, r.When,
					truncRunes(r.Project, 28), r.Events, truncRunes(oneLine(r.Title, 60), 60))
			}
			if len(out) == 0 {
				fmt.Fprintln(w, "（没有匹配的会话）")
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&project, "project", "", "按项目过滤（子串匹配）")
	f.IntVar(&limit, "limit", 20, "最多几条")
	f.StringVar(&since, "since", "", "只看该时间之后开始的会话（2006-01-02 或 RFC3339）")
	f.StringVar(&grepText, "grep", "", "标题/摘要里包含该词")
	f.BoolVar(&jsonOut, "json", false, "JSON 输出")
	return c
}

// sessionListFilter 会话列表的过滤条件。
//
// Q 是"标题/项目/harness 里包含这个词"（原来的 --grep 是先 LIMIT 再过滤，limit 一大就
// 悄悄丢命中；现在下推到 SQL）。CLI 与 GUI 共用一套口径。
type sessionListFilter struct {
	Project string
	Q       string
	SinceMS int64
	Limit   int
	Offset  int
}

const sessionListWhere = `FROM sessions s WHERE s.deleted_at IS NULL
	AND (?1 = '' OR s.project LIKE '%'||?1||'%')
	AND (?2 = '' OR s.title LIKE '%'||?2||'%' OR s.project LIKE '%'||?2||'%' OR s.harness LIKE '%'||?2||'%')
	AND (?3 = 0 OR s.started_at >= ?3)`

// querySessionRows 会话列表的唯一实现（`sessions ls` + GUI 会话页/总览共用）。
//
// 事件数是相关子查询：sessions.turn_count 只记轮次，不等于事件条数。
func querySessionRows(db *store.DB, f sessionListFilter) ([]sessionRow, int, error) {
	if f.Limit <= 0 {
		f.Limit = 20
	}
	var total int
	if err := db.R().QueryRow(`SELECT COUNT(*) `+sessionListWhere, f.Project, f.Q, f.SinceMS).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.R().Query(`SELECT s.id, COALESCE(s.project,''), COALESCE(s.harness,''), COALESCE(s.title,''),
		s.started_at, COALESCE(s.turn_count,0),
		(SELECT COUNT(*) FROM events e WHERE e.session_id = s.id) AS ev_n `+sessionListWhere+
		` ORDER BY s.started_at DESC LIMIT ?4 OFFSET ?5`,
		f.Project, f.Q, f.SinceMS, f.Limit, f.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	// 空结果也返回非 nil 切片（[] 而不是 null）：JSON 输出是给脚本/GUI 读的契约，
	// `sessions ls --json` 空库时不能吐 null。
	out := []sessionRow{}
	for rows.Next() {
		var r sessionRow
		if err := rows.Scan(&r.ID, &r.Project, &r.Harness, &r.Title, &r.StartedAt, &r.Turns, &r.Events); err != nil {
			return nil, 0, err
		}
		r.Short = shortSession(r.ID)
		r.When = agoText(r.StartedAt)
		out = append(out, r)
	}
	return out, total, rows.Err()
}

func sessionsShowCmd(dbPath *string) *cobra.Command {
	var (
		limit   int
		jsonOut bool
		raw     bool
	)
	c := &cobra.Command{
		Use:   "show <id|前缀>",
		Short: "看一个会话的元信息 + 事件流",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			sid, err := resolveSession(db, args[0])
			if err != nil {
				return err
			}
			var meta sessionRow
			var parentID string
			err = db.R().QueryRow(`SELECT id, COALESCE(project,''), COALESCE(harness,''), COALESCE(title,''),
				started_at, COALESCE(turn_count,0), COALESCE(parent_id,'')
				FROM sessions WHERE id = ?`, sid).
				Scan(&meta.ID, &meta.Project, &meta.Harness, &meta.Title, &meta.StartedAt, &meta.Turns, &parentID)
			if err != nil {
				return fmt.Errorf("找不到会话 %s：%w", args[0], err)
			}
			meta.Short = shortSession(meta.ID)
			meta.When = agoText(meta.StartedAt)
			if limit < 1 {
				return fmt.Errorf("--limit 必须 >= 1，拿到 %d", limit)
			}
			type evRow struct {
				ID    int64  `json:"id"`
				Turn  int    `json:"turn"`
				Role  string `json:"role"`
				Kind  string `json:"kind"`
				Tool  string `json:"tool,omitempty"`
				Text  string `json:"text"`
				Trunc bool   `json:"truncated,omitempty"`
				TS    int64  `json:"ts"`
			}
			rows, err := db.R().Query(`SELECT id, turn_idx, role, kind, COALESCE(tool_name,''),
				CAST(substr(CAST(text AS BLOB),1,?) AS TEXT), length(CAST(text AS BLOB)), ts
				FROM events WHERE session_id = ? ORDER BY id LIMIT ?`, 1200, sid, limit)
			if err != nil {
				return err
			}
			var evs []evRow
			for rows.Next() {
				var e evRow
				var fullLen int
				if err := rows.Scan(&e.ID, &e.Turn, &e.Role, &e.Kind, &e.Tool, &e.Text, &fullLen, &e.TS); err != nil {
					rows.Close()
					return err
				}
				// 去掉按字节截断后末尾的半个字符（SQLite 侧按 BLOB 切）
				for len(e.Text) > 0 {
					r, size := utf8.DecodeLastRuneInString(e.Text)
					if r != utf8.RuneError || size > 1 {
						break
					}
					e.Text = e.Text[:len(e.Text)-1]
				}
				e.Trunc = fullLen > len(e.Text)
				evs = append(evs, e)
			}
			rows.Close()
			meta.Events = len(evs)

			// 父子边（v22）：wf/subagent 的一轮工作常被切成多个会话，
			// 看一个会话时必须能一步跳到它的父与会话，否则"上一轮定了什么"只能靠时间猜。
			var parent *store.SessionChild
			if parentID != "" {
				var p store.SessionChild
				if err := db.R().QueryRow(`SELECT id, COALESCE(title,''), COALESCE(project,''), started_at, COALESCE(turn_count,0)
					FROM sessions WHERE id = ?`, parentID).
					Scan(&p.ID, &p.Title, &p.Project, &p.StartedAt, &p.Turns); err == nil {
					parent = &p
				}
			}
			children, _ := db.SessionChildren(sid, 10)
			if children == nil {
				children = []store.SessionChild{}
			}

			w := cmd.OutOrStdout()
			if jsonOut {
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				files, _ := db.SessionFiles(sid, 50)
				// 空结果必须是 [] 而不是 null（events / children / files 同理）
				if evs == nil {
					evs = []evRow{}
				}
				if files == nil {
					files = []string{}
				}
				return enc.Encode(map[string]any{"session": meta, "parent": parent, "children": children,
					"files": files, "events": evs})
			}
			fmt.Fprintf(w, "%s  %s · %s · %s\n", meta.Short, meta.When, meta.Project, meta.Harness)
			if meta.Title != "" {
				fmt.Fprintf(w, "标题：%s\n", meta.Title)
			}
			if parent != nil {
				// wf 的会话 id 是同一前缀下连续分配的（父 01a00000-cd6a / 子 01a00000-709a），
				// 8 位短 id 会撞在一起，读的人会以为"父会话就是自己"。撞了就打全长 id。
				if shortSession(parent.ID) == shortSession(meta.ID) {
					fmt.Fprintf(w, "父会话：%s（与该会话同前缀，用全长 id）  %s  %s\n",
						parent.ID, oneLine(parent.Title, 40), projectName(parent.Project))
				} else {
					fmt.Fprintf(w, "父会话：%s  %s  %s（mnemo sessions show %s）\n", shortSession(parent.ID),
						oneLine(parent.Title, 40), projectName(parent.Project), shortSession(parent.ID))
				}
			} else if parentID != "" {
				fmt.Fprintf(w, "父会话：%s（库里没有这一行 —— 索引顺序问题或父边写错）\n", shortSession(parentID))
			}
			if len(children) > 0 {
				fmt.Fprintf(w, "子会话 %d 个：\n", len(children))
				for _, c := range children {
					fmt.Fprintf(w, "  %s  %-6s %s\n", shortSession(c.ID), agoText(c.StartedAt), oneLine(c.Title, 50))
				}
			}
			fmt.Fprintf(w, "事件 %d 条（本次显示 %d）\n", meta.Events, len(evs))
			for _, e := range evs {
				tool := ""
				if e.Tool != "" {
					tool = " " + e.Tool
				}
				body := e.Text
				if !raw {
					body = oneLine(body, 200)
				} else {
					body = strings.ReplaceAll(body, "\n", "\n    ")
				}
				marks := ""
				if e.Trunc {
					marks = "（已截断，全文用 mnemo blob " + strconv.FormatInt(e.ID, 10) + "）"
				}
				fmt.Fprintf(w, "  #%-3d [%s%s] %s%s\n", e.Turn, e.Role, tool, body, marks)
			}
			return nil
		},
	}
	f := c.Flags()
	f.IntVar(&limit, "limit", 50, "最多显示几条事件")
	f.BoolVar(&jsonOut, "json", false, "JSON 输出")
	f.BoolVar(&raw, "raw", false, "正文保留换行（默认压成一行）")
	return c
}

// resolveSession 支持 8 位前缀（人不会去敲 36 位 uuid）。
func resolveSession(db *store.DB, prefix string) (string, error) {
	// 精确命中优先；否则按前缀取候选。
	var exact string
	if err := db.R().QueryRow(`SELECT id FROM sessions WHERE id = ?`, prefix).Scan(&exact); err == nil {
		return exact, nil
	}
	rows, err := db.R().Query(`SELECT id FROM sessions WHERE id LIKE ? ORDER BY started_at DESC LIMIT 5`,
		prefix+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("找不到会话 %q（mnemo sessions ls 看可用列表）", prefix)
	case 1:
		return ids[0], nil
	}
	// 前缀撞车不是罕见情况：wf 的会话 id 是同一前缀下连续分配的（01a00000-aaaa / 01a00000-bbbb），
	// 以前会静默挑"最近的那个"，于是 `sessions show <父>` 有可能打开子会话 —— 看的人不会发现。
	return "", fmt.Errorf("前缀 %q 命中 %d 个会话，请给更长的前缀：\n  %s",
		prefix, len(ids), strings.Join(ids, "\n  "))
}

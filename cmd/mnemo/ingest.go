package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// ingestCmd 通用写入入口：任何 harness / 脚本都能把 turn 流推进来。
//
// 为什么需要它（而不是再写 N 个 adapter）：真正的"适配"是**格式归一**，不是给每个
// harness 写一个解析器。所有会话都能投影到同一组最小字段：
//
//	{session_id, project, cwd, role, kind, ts, text, tool, path, exit_code}
//
// 缺的字段留空即可 —— 召回只对 path/role 有弱先验，不依赖它们。
// 所以任何能跑 shell 的 harness 写 10 行 hook 就能接上；接上之后写入的记忆
// 与 pi/claude 完全同构（同一张 events 表、同一套 FTS、同一套召回）。
//
// 输入格式：NDJSON，一行一个 turn。示例（三种写法都认）：
//
//	{"session_id":"2026-11-24-x","project":"/repo","role":"user","text":"沙箱里构建失败"}
//	{"session":"...","ts":"2026-11-24T10:00:00Z","role":"assistant","text":"用 sandbox.sh"}
//	{"role":"tool","tool":"bash","text":"go build ./...","path":"/repo","exit_code":1}
//
// 同一 session_id 重复喂同一段文本是幂等的（事件去重键是会话内 hash）。
func ingestCmd() *cobra.Command {
	var (
		dbPath    string
		source    string
		harness   string
		project   string
		sessionID string
		title     string
		fromFile  string
		quiet     bool
	)
	c := &cobra.Command{
		Use:   "ingest [--source X] [--session-id Y] < turns.ndjson",
		Short: "通用写入入口：把任意 harness 的 turn 流（NDJSON）读进库",
		Long: `把 NDJSON 的 turn 流写进库。一行一个 turn，字段：

  session_id / session   会话 id（缺省用 --session-id，再不填就用「源-当天」）
  project / cwd         项目路径（缺省用 --project）
  role                   user | assistant | tool | system
  kind                   turn | tool_call | tool_result（缺省按 role 推断）
  ts / timestamp         Unix 毫秒或 RFC3339
  text / content         正文
  tool / tool_name       工具名（bash/read/edit…）
  path / file_path       涉及的文件
  exit_code              工具退出码
  title                  会话标题（首个非空值生效）

例（把它挂进任何 harness 的 hook）：
  printf '%s\n' "{\"role\":\"user\",\"text\":\"$USER_MSG\"}" | mnemo ingest --session-id "$SESSION"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in := io.Reader(cmd.InOrStdin())
			if fromFile != "" {
				f, err := os.Open(fromFile)
				if err != nil {
					return err
				}
				defer f.Close()
				in = f
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if harness == "" {
				harness = source // harness 列不能空：orient/blame 按它分组
			}

			// 源必须存在（sessions.source_id 有外键）；缺了就当 "generic" 建一个
			if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES (?1, 'ndjson', '-')
				ON CONFLICT(id) DO NOTHING`, source); err != nil {
				return err
			}

			sc := bufio.NewScanner(in)
			sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
			var rows []store.EventRow
			var batch int
			var read, bad int
			sessions := map[string]*store.SessionRow{}
			turns := map[string]int{}
			flush := func() error {
				if len(rows) == 0 {
					return nil
				}
				n, err := db.InsertEvents(rows)
				if err != nil {
					return err
				}
				batch += n
				rows = rows[:0]
				return nil
			}
			line := 0
			var lastSID string
			for sc.Scan() {
				line++
				text := strings.TrimSpace(sc.Text())
				if text == "" {
					continue
				}
				var r turnIn
				if err := json.Unmarshal([]byte(text), &r); err != nil {
					bad++
					continue
				}
				read++
				// 会话归属的优先级：行内 id > --session-id > 上一条见到的 id > 「源-当天」。
				// "继承上一条"很重要：hook 形态的 harness 一般只在第一行给 session_id，
				// 后面每行都是同一段对话的后续 turn。
				sid := firstNonEmpty(r.Session, r.SessionID, sessionID, lastSID)
				if sid == "" {
					sid = fmt.Sprintf("%s-%s", source, time.Now().Format("2006-01-02"))
				}
				lastSID = sid
				proj := firstNonEmpty(r.Project, r.Cwd, project, "-")
				ts := r.ts()
				if ts == 0 {
					ts = store.NowMS()
				}
				role := firstNonEmpty(r.Role, r.Type, "user")
				kind := r.Kind
				if kind == "" {
					switch role {
					case "tool":
						kind = "tool_result"
					case "assistant", "user":
						kind = "turn"
					default:
						kind = "turn"
					}
				}
				body := firstNonEmpty(r.Text, r.Content, r.Message)
				if strings.TrimSpace(body) == "" {
					continue // 空文本会在 FTS 里制造噪声（events 侧已有同类兜底）
				}
				if sessions[sid] == nil {
					// 会话行必须先落库：events.session_id 有外键
					sessions[sid] = &store.SessionRow{
						ID: sid, SourceID: source, Harness: harness,
						Project: proj, Cwd: proj, StartedAt: ts,
						Title: firstNonEmpty(r.Title, title),
					}
					if err := db.UpsertSession(*sessions[sid]); err != nil {
						return err
					}
				}
				if s := sessions[sid]; s.StartedAt == 0 || ts < s.StartedAt {
					s.StartedAt = ts
				}
				if ts > sessions[sid].EndedAt {
					sessions[sid].EndedAt = ts
				}
				turns[sid]++
				rows = append(rows, store.EventRow{
					SessionID: sid, TurnIdx: turns[sid], TS: ts, Role: role, Kind: kind,
					Text: body, ToolName: r.tool(), Path: firstNonEmpty(r.Path, r.FilePath),
					ExitCode: r.ExitCode,
				})
				if len(rows) >= 200 {
					if err := flush(); err != nil {
						return err
					}
				}
			}
			if err := sc.Err(); err != nil {
				return err
			}
			if err := flush(); err != nil {
				return err
			}
			// 会话行最后写：标题/时间窗等信息此时才全
			for _, s := range sessions {
				s.Turns = turns[s.ID]
				if err := db.UpsertSession(*s); err != nil {
					return err
				}
			}
			// 标记这个源"刚成功索引过"：否则 doctor 会一直报"源 X 从未成功索引"
			// （ingest 走的是手工 NDJSON，没有游标；last_ok_at 是它唯一能表达"这条通路是活的"的方式）
			if err := db.SaveCursor(source, ""); err != nil {
				return err
			}
			if !quiet {
				fmt.Fprintf(cmd.OutOrStdout(), "读入 %d 行（坏行 %d）/ %d 个会话 → 新增事件 %d 条\n",
					read, bad, len(sessions), batch)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&source, "source", "generic", "源 id（写入 sources 表，缺了就建）")
	c.Flags().StringVar(&harness, "harness", "", "harness 名（默认同 --source）")
	c.Flags().StringVar(&project, "project", "", "缺省项目路径")
	c.Flags().StringVar(&sessionID, "session-id", "", "缺省会话 id")
	c.Flags().StringVar(&title, "title", "", "缺省会话标题")
	c.Flags().StringVar(&fromFile, "file", "", "从文件读（默认 stdin）")
	c.Flags().BoolVar(&quiet, "quiet", false, "不打印统计行")
	return c
}

// turnIn 一行输入（字段名做别名，方便各 harness 直接映射自己的字段）。
type turnIn struct {
	Session   string `json:"session"`
	SessionID string `json:"session_id"`
	Project   string `json:"project"`
	Cwd       string `json:"cwd"`
	Role      string `json:"role"`
	Type      string `json:"type"`
	Kind      string `json:"kind"`
	TS        any    `json:"ts"`
	Timestamp any    `json:"timestamp"`
	Text      string `json:"text"`
	Content   string `json:"content"`
	Message   string `json:"message"`
	Tool      string `json:"tool"`
	ToolName  string `json:"tool_name"`
	Path      string `json:"path"`
	FilePath  string `json:"file_path"`
	ExitCode  *int   `json:"exit_code"`
	Title     string `json:"title"`
}

// ts 解析时间：支持 Unix 毫秒/秒与 RFC3339。
func (t turnIn) ts() int64 {
	for _, v := range []any{t.TS, t.Timestamp} {
		switch x := v.(type) {
		case float64:
			if x > 1e12 { // 毫秒
				return int64(x)
			}
			if x > 1e9 { // 秒
				return int64(x) * 1000
			}
		case string:
			if x == "" {
				continue
			}
			if t2, err := time.Parse(time.RFC3339Nano, x); err == nil {
				return t2.UnixMilli()
			}
		}
	}
	return 0
}

func (t turnIn) tool() string { return firstNonEmpty(t.Tool, t.ToolName) }

// firstNonEmpty 取第一个非空串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

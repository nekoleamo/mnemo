package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/work"
)

// 这一族是判过后置的 8 条命令（log / brief / share / ctx / recap / fix /
// blame / resume）——**全部只读**，只是把库里已有的东西按不同视角读出来。
//
// 为什么不放在顶层：首屏 ≤26 条（F3 口径），而且它们都属于"会话浏览"这一个意图。

func sessionsLogCmd(dbPath *string) *cobra.Command {
	var (
		limit   int
		last    bool
		jsonOut bool
		jsonl   bool
		withQ   bool
	)
	c := &cobra.Command{
		Use:   "log [n]",
		Short: "召回/注入的记账（最近 n 条，--last 看最近一次注入的完整块）",
		Long: `看过"记忆系统最近被用得怎么样"：哪次召回、多少字节、几毫秒。

--last 打印最近一次注入的完整条目（agent 当时拿到的那一块）。
--queries 才打印查询原文 —— 默认**不打印**：mnemo 的评测集就在同一个库里，
打印一次查询就等于把那条 needle 变成"两个会话都有"（docs/bench-tuning.md §86）。`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := openDBReadOnly(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			if last {
				row, items, err := work.LastInject(db)
				if err != nil {
					return fmt.Errorf("还没有注入记录：%w", err)
				}
				if jsonOut {
					enc := json.NewEncoder(out)
					enc.SetIndent("", "  ")
					return enc.Encode(map[string]any{"log": row, "items": items})
				}
				fmt.Fprintf(out, "%s  %s  %d 字节  %s\n\n", workTime(row.TS), row.Mode, row.Bytes, row.SessionID)
				if items == "" || items == "null" {
					fmt.Fprintln(out, "（这一轮没有注入任何条目）")
					return nil
				}
				fmt.Fprintln(out, items)
				return nil
			}

			n := limit
			if len(args) == 1 {
				fmt.Sscanf(args[0], "%d", &n)
			}
			rows, err := work.QueryLog(db, n)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				fmt.Fprintln(out, "还没有记账（跑几次 recall / 让它注入一次就有了）")
				return nil
			}
			if jsonOut || jsonl {
				enc := json.NewEncoder(out)
				if !jsonl {
					enc.SetIndent("", "  ")
				}
				for _, r := range rows {
					if !withQ {
						r.Q = ""
					}
					if err := enc.Encode(r); err != nil {
						return err
					}
				}
				return nil
			}
			for _, r := range rows {
				q := ""
				if withQ && r.Q != "" {
					q = "  " + oneLineText(r.Q, 60)
				}
				fmt.Fprintf(out, "%s  %-8s %5d B · %d 条 · %d ms%s\n",
					workTime(r.TS), r.Mode, r.Bytes, r.Hits, r.LatencyMS, q)
			}
			fmt.Fprintf(out, "\n最近一次注入的完整块：mnemo sessions log --last\n")
			return nil
		},
	}
	f := c.Flags()
	f.IntVar(&limit, "limit", 20, "最多几条（也可直接写 sessions log 50）")
	f.BoolVar(&last, "last", false, "打印最近一次注入的完整条目")
	f.BoolVar(&withQ, "queries", false, "打印查询原文（会污染评测集，默认关）")
	f.BoolVar(&jsonOut, "json", false, "JSON 输出")
	f.BoolVar(&jsonl, "jsonl", false, "每行一个 JSON")
	return c
}

func sessionsBriefCmd(dbPath *string) *cobra.Command {
	var recent int
	c := &cobra.Command{
		Use:   "brief",
		Short: "一眼看这周记忆系统在做什么（会话数 / 召回次数 / 最近工作）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDBReadOnly(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			b, err := work.Brief(db, recent)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "mnemo · %d 会话 · %d 笔记 · %d 页\n", b.Sessions, b.Notes, b.Pages)
			fmt.Fprintf(out, "today      %d 会话 · %d 次召回\n", b.TodaySessions, b.TodayRecalls)
			fmt.Fprintf(out, "this week  %d 会话 · %d 次召回\n", b.WeekSessions, b.WeekRecalls)
			fmt.Fprintln(out, "recent")
			for _, s := range b.Recent {
				fmt.Fprintf(out, "  [%s] %s · %s · %s\n", s.Harness, workProjectName(s.Project), s.When, oneLineText(s.Title, 60))
			}
			fmt.Fprintln(out, "more       mnemo sessions log · mnemo sessions stats · mnemo doctor")
			return nil
		},
	}
	c.Flags().IntVar(&recent, "recent", 5, "列几条最近会话")
	return c
}

func sessionsShareCmd(dbPath *string) *cobra.Command {
	var (
		maxTurns int
		maxRunes int
		outPath  string
	)
	c := &cobra.Command{
		Use:   "share <id|前缀>",
		Short: "一条会话的脱敏摘要（可粘到别处）",
		Long: `只取 user/assistant 轮次，每段都过一遍打码（凭据、URL 内嵌口令），单段截断。

要全文用 mnemo sessions show；要"给下一个 agent 的上下文"用 mnemo sessions ctx。`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := openDBReadOnly(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			sid, err := resolveSession(db, args[0])
			if err != nil {
				return err
			}
			text, err := work.Share(db, sid, maxTurns, maxRunes)
			if err != nil {
				return err
			}
			if outPath == "" {
				fmt.Fprint(cmd.OutOrStdout(), text)
				return nil
			}
			if err := os.WriteFile(outPath, []byte(text), 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已写出 %s（%d 字节，已打码）\n", outPath, len(text))
			return nil
		},
	}
	f := c.Flags()
	f.IntVar(&maxTurns, "turns", 40, "最多几轮")
	f.IntVar(&maxRunes, "runes", 600, "单段最多几个字")
	f.StringVarP(&outPath, "out", "o", "", "写到文件（默认打印）")
	return c
}

func sessionsCtxCmd(dbPath *string) *cobra.Command {
	var (
		maxTurns int
		maxRunes int
		outPath  string
	)
	c := &cobra.Command{
		Use:   "ctx <id|前缀|查询>",
		Short: "可粘贴的上下文（提问 + 结论 + 改动的代码）",
		Long: `给一个会话 id（或一句查询，取最匹配的那条会话），输出可以直接粘进另一个 agent 的 markdown：
每轮提问、结论，以及编辑过的代码（删除/新增行）。

与 share 的差别：share 是"给人看的摘要"，ctx 是"给 agent 的上下文"（带 diff）。`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := openDBReadOnly(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			sid, err := resolveSession(db, args[0])
			if err != nil {
				// 不是 id → 当查询用（取最匹配会话）
				sid = topSessionFor(cmd, *dbPath, args[0])
				if sid == "" {
					return fmt.Errorf("既不是会话 id 也没有召回到任何会话：%q", args[0])
				}
			}
			text, err := work.Context(db, sid, maxTurns, maxRunes)
			if err != nil {
				return err
			}
			if outPath == "" {
				fmt.Fprint(cmd.OutOrStdout(), text)
				return nil
			}
			if err := os.WriteFile(outPath, []byte(text), 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已写出 %s（%d 字节）\n", outPath, len(text))
			return nil
		},
	}
	f := c.Flags()
	f.IntVar(&maxTurns, "turns", 20, "最多几轮")
	f.IntVar(&maxRunes, "runes", 400, "单段最多几个字")
	f.StringVarP(&outPath, "out", "o", "", "写到文件（默认打印）")
	return c
}

func sessionsRecapCmd(dbPath *string) *cobra.Command {
	var (
		sinceDays int
		limit     int
		jsonOut   bool
	)
	c := &cobra.Command{
		Use:   "recap",
		Short: "这周定下了什么（按项目分组，带产出它的会话）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDBReadOnly(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			items, err := work.Recap(db, sinceDays, limit)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(items)
			}
			if len(items) == 0 {
				fmt.Fprintf(out, "最近 %d 天没有会话\n", sinceDays)
				return nil
			}
			fmt.Fprintf(out, "last %dd: %d 条会话\n", sinceDays, len(items))
			cur := ""
			for _, it := range items {
				if it.Project != cur {
					cur = it.Project
					fmt.Fprintf(out, "\n%s\n", cur)
				}
				commit := ""
				if it.Commits != "" {
					commit = " (" + it.Commits + ")"
				}
				fmt.Fprintf(out, "  · %s  %s%s\n", it.Short, oneLineText(it.Text, 110), commit)
			}
			return nil
		},
	}
	f := c.Flags()
	f.IntVar(&sinceDays, "since", 7, "最近几天")
	f.IntVar(&limit, "limit", 12, "最多几条会话")
	f.BoolVar(&jsonOut, "json", false, "JSON 输出")
	return c
}

func sessionsFixCmd(dbPath *string) *cobra.Command {
	var (
		limit    int
		sessions int
		jsonOut  bool
	)
	c := &cobra.Command{
		Use:   "fix <错误文本>",
		Short: "同样的错之后，历史上跑过什么命令（不是你自己的历史，别当保证）",
		Long: `把错误粘进来（或把失败的输出 pipe 进来），列出历史上"在这个错误之后"跑过的命令。

三条要知道：
  1. 这是**你自己的历史**，不是保证能修；
  2. 只取错误事件之后（turn_idx 更大）的 tool_call，且多个会话都跑过同一命令的排前面；
  3. 输入从参数或 stdin 读（pipe 整段失败输出最省事）。`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			text := strings.Join(args, " ")
			if strings.TrimSpace(text) == "" {
				b, err := readAllStdin(cmd)
				if err != nil {
					return err
				}
				text = b
			}
			if strings.TrimSpace(text) == "" {
				return fmt.Errorf("错误文本为空（参数或 stdin 给一段）")
			}
			db, err := openDBReadOnly(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rows, sids, err := work.FixAfter(cmd.Context(), db, text, sessions, limit)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{"sessions": sids, "commands": rows})
			}
			if len(rows) == 0 {
				fmt.Fprintf(out, "历史里没有「%s」之后跑过命令的记录（换个更短的片段试试）\n", oneLineText(text, 40))
				return nil
			}
			fmt.Fprintf(out, "「%s」之后，历史上跑过的命令（%d 个会话里）：\n", oneLineText(text, 50), len(sids))
			for _, r := range rows {
				fmt.Fprintf(out, "  %d 会话 / %d 次  $ %s\n", len(r.Sessions), r.Count, oneLineText(r.Command, 200))
			}
			return nil
		},
	}
	f := c.Flags()
	f.IntVar(&limit, "limit", 8, "最多几条命令")
	f.IntVar(&sessions, "sessions", 5, "看前几个相关会话")
	f.BoolVar(&jsonOut, "json", false, "JSON 输出")
	return c
}

func sessionsBlameCmd(dbPath *string) *cobra.Command {
	var (
		jsonOut     bool
		attribution bool
		gitNote     bool
	)
	c := &cobra.Command{
		Use:   "blame <path>[:line]",
		Short: "这一行/这个文件是哪个会话改的（行级靠 git blame 回查）",
		Long: `不带行号：列出改动过这个文件的会话（按时间倒序，同 sessions trail）。
带 :line：git blame 拿到最后改这行的 commit，再回查是哪个会话产出的。

为什么行级要绕 git：编辑参数里只有 oldText/newText，**没有行号**（位置由文件内容决定），
所以行号只能从 git blame 拿。--git-note 把答案写成 git note（默认不写）。`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := args[0]
			path := arg
			line := 0
			if i := strings.LastIndex(arg, ":"); i > 0 {
				if n, err := parseInt(arg[i+1:]); err == nil && n > 0 {
					path, line = arg[:i], n
				}
			}
			db, err := openDBReadOnly(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			if line == 0 {
				rows, err := work.Trail(db, path, 20)
				if err != nil {
					return err
				}
				if jsonOut {
					enc := json.NewEncoder(out)
					enc.SetIndent("", "  ")
					return enc.Encode(rows)
				}
				if len(rows) == 0 {
					fmt.Fprintf(out, "没有会话碰过 %s\n", path)
					return nil
				}
				for i, r := range rows {
					fmt.Fprintf(out, "%2d. %s  %-3d 次  %s  %s\n", i+1, shortSession(r.SessionID),
						r.Events, oneLineText(r.Title, 46), workProjectName(r.Project))
				}
				return nil
			}

			wd, err := os.Getwd()
			if err != nil {
				return err
			}
			bl, err := work.Blame(db, wd, path, line)
			if err != nil {
				return err
			}
			if jsonOut {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(bl)
			}
			if bl.SessionID == "" {
				fmt.Fprintf(out, "%s:%d  → commit %s（%s）· 没有找到产出它的会话\n", path, line, shortSHA(bl.SHA), bl.Author)
				return nil
			}
			fmt.Fprintf(out, "%s:%d  → commit %s（%s）· 会话 %s · %s · %s\n",
				path, line, shortSHA(bl.SHA), bl.Author, bl.Short, bl.When, oneLineText(bl.Title, 60))
			if attribution {
				return nil
			}
			if gitNote {
				if err := addGitNote(wd, bl); err != nil {
					return err
				}
				fmt.Fprintf(out, "已写成 git note（commit %s）\n", shortSHA(bl.SHA))
			}
			return nil
		},
	}
	f := c.Flags()
	f.BoolVar(&jsonOut, "json", false, "JSON 输出")
	f.BoolVar(&attribution, "attribution", false, "只打印归因答案")
	f.BoolVar(&gitNote, "git-note", false, "把答案写成 git note（写操作，默认关）")
	return c
}

func sessionsResumeCmd(dbPath *string) *cobra.Command {
	var (
		execIt       bool
		writeBack    bool
		force        bool
		outPath      string
		sessionsRoot string
	)
	c := &cobra.Command{
		Use:   "resume <id|前缀>",
		Short: "重开这条会话的命令（--exec 直接跑，--write-back 先把删掉的 transcript 写回去）",
		Long: `重开一条会话。

--write-back 先把 transcript 写回 agent 的会话目录：
agent 清理旧会话文件后，库里还留着事件流，所以文件是能"放回去"的。

三条边界（都是真的，不是免责声明）：
  1. 凭据**已打码**（入库时就换成 sk-1…f9a2），写回的是打码后的文本，不可逆；
  2. 超 2 KB 的正文来自 event_blobs（同样是打码后的全文）；
  3. harness 专有字段（pi 的 custom / model_change / 工具调用的结构化 args）**没法重建** ——
     写出来是线性消息流：能加载、能读、能接着聊，但扩展事件与工具结构会丢。

目前只支持 pi；其它 harness 用 ` + "`mnemo sessions share`" + ` 导出。`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := openDBReadOnly(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			sid, err := resolveSession(db, args[0])
			if err != nil {
				return err
			}
			var harness, project string
			if err := db.R().QueryRow(`SELECT COALESCE(harness,''), COALESCE(project,'') FROM sessions WHERE id = ?1`, sid).
				Scan(&harness, &project); err != nil {
				return err
			}
			out := cmd.OutOrStdout()

			if writeBack {
				path, stats, err := writeBackSession(db, sid, outPath, sessionsRoot, force)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "已写回 %s（%d 条消息 / %d 字节）\n", path, stats.Messages, stats.Bytes)
				if stats.Skipped > 0 {
					fmt.Fprintf(out, "跳过 %d 条非对话事件（tool 输出 / 空正文；结构已丢，不写）\n", stats.Skipped)
				}
				fmt.Fprintln(out, "注意：凭据已打码、工具调用的结构化参数与扩展事件无法重建（线性消息流）")
			}

			command := work.ResumeCommand(harness, project, sid)
			if !execIt {
				fmt.Fprintln(out, command)
				return nil
			}
			// --exec：只跑"cd … && <agent>" 这一段（命令是本地生成的，不接受外部输入拼接）
			fmt.Fprintf(cmd.ErrOrStderr(), "执行：%s\n", command)
			c := exec.Command("/bin/sh", "-c", command)
			c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
			return c.Run()
		},
	}
	f := c.Flags()
	f.BoolVar(&execIt, "exec", false, "直接执行（默认只打印命令）")
	f.BoolVar(&writeBack, "write-back", false, "先把 transcript 写回 agent 的会话目录（目前只支持 pi）")
	f.BoolVar(&force, "force", false, "--write-back 时允许覆盖已存在的文件")
	f.StringVar(&outPath, "out", "", "--write-back 的目标路径（默认按 harness 的目录布局算）")
	f.StringVar(&sessionsRoot, "sessions-root", "", "pi 的会话根目录（默认 ~/.pi/agent/sessions）")
	return c
}

// writeBackSession 把会话重建为 transcript 文件落盘（带 --force 与已存在检查）。
func writeBackSession(db *store.DB, sid, outPath, sessionsRoot string, force bool) (string, work.WriteBackStats, error) {
	var cwd, harness string
	var startedAt int64
	if err := db.R().QueryRow(`SELECT COALESCE(cwd,''), COALESCE(harness,''), started_at
		FROM sessions WHERE id = ?1`, sid).Scan(&cwd, &harness, &startedAt); err != nil {
		return "", work.WriteBackStats{}, err
	}

	// 先算目标路径并检查覆盖，再重建内容（避免白干活）
	path := outPath
	if path == "" {
		root := sessionsRoot
		if root == "" {
			home, herr := os.UserHomeDir()
			if herr != nil {
				return "", work.WriteBackStats{}, herr
			}
			root = filepath.Join(home, ".pi", "agent", "sessions")
		}
		path = work.PiSessionPath(root, cwd, sid, startedAt)
	}
	if _, err := os.Stat(path); err == nil && !force {
		return "", work.WriteBackStats{}, fmt.Errorf("%s 已存在（真要覆盖用 --force）", path)
	}

	body, stats, err := work.WriteBackPi(db, sid)
	if err != nil {
		return "", stats, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", stats, err
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		return "", stats, err
	}
	stats.Path = path
	return path, stats, nil
}

// ---- 小工具（只在 CLI 侧用） ----

func workTime(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04")
}

func workProjectName(p string) string {
	if p == "" {
		return "-"
	}
	if i := strings.LastIndex(strings.TrimRight(p, "/"), "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func parseInt(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func readAllStdin(cmd *cobra.Command) (string, error) {
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := cmd.InOrStdin().Read(buf)
		if n > 0 {
			b.Write(buf[:n])
			if b.Len() > 1<<20 {
				break
			}
		}
		if err != nil {
			break
		}
	}
	return b.String(), nil
}

// topSessionFor 用召回把一句查询变成会话 id（ctx 的"给查询"路径）。
func topSessionFor(cmd *cobra.Command, dbPath, query string) string {
	db, err := openDBReadOnly(dbPath)
	if err != nil {
		return ""
	}
	defer db.Close()
	res, err := retrieve.New(db).SearchWith(cmd.Context(), query, retrieve.ModeRecall,
		retrieve.Options{Limit: 1, Mode: string(retrieve.ModeRecall), NoLog: true})
	if err != nil {
		return ""
	}
	// 只要真实会话：笔记/页是伪会话（note: / page: 前缀），拿不到事件流
	for _, h := range res.Hits {
		if h.SessionID != "" && !strings.Contains(h.SessionID, ":") {
			return h.SessionID
		}
	}
	return ""
}

func addGitNote(dir string, bl *work.BlameLine) error {
	msg := fmt.Sprintf("mnemo: session %s (%s) · %s", bl.Short, bl.When, oneLineText(bl.Title, 80))
	c := exec.Command("git", "notes", "add", "-f", "-m", msg, bl.SHA)
	c.Dir = dir
	return c.Run()
}

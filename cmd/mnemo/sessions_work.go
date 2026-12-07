package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"time"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/work"
)

// "过去这些活是怎么干的"四问：碰过哪些文件 / 走过什么路 / 跑过哪些测试 / 什么没做完。
//
// 为什么挂在 `sessions` 下面而不是新开顶层命令：顶层命令面有 26 条的红线
// （TestTopLevelHelpSurface），这四问都是"关于会话的结构化查询"，与 ls/show 同类。
// 也不塞进 recall：recall 回答"和这个词有关的是哪些会话"（语义相关），
// 这四问回答的是"哪个文件/哪一周/接手前的现场"（结构化列），混进去会让 Mode 语义变浑。
func sessionsFilesCmd(dbPath *string) *cobra.Command {
	var sessions int
	var format string
	c := &cobra.Command{
		Use:   "files <主题>",
		Short: "某个主题动过哪些文件（先按主题召回到会话，再统计这些会话里的 path）",
		Long: `例：mnemo sessions files "清理下载缓存"

输出按"被几个会话碰过"排序 —— 这个数字比总次数有用：
一个文件被 5 个会话改过说明它是这件事的主战场，被同一个会话改 20 次只是那次改得碎。`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			hits, sids, err := work.Files(cmd.Context(), db, joinArgs(args), sessions)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(map[string]any{"query": joinArgs(args), "sessions": sids, "files": hits})
			}
			if len(hits) == 0 {
				fmt.Fprintf(out, "没找到（召回到 %d 个会话；查询词越少越灵，试试两三个关键词）\n", len(sids))
				return nil
			}
			fmt.Fprintf(out, "「%s」相关的 %d 个会话里动过 %d 个文件：\n", joinArgs(args), len(sids), len(hits))
			for _, f := range hits {
				fmt.Fprintf(out, "  %-2d 会话 / %-3d 次  %s\n", f.Sessions, f.Events, shortPath(f.Path))
			}
			return nil
		},
	}
	c.Flags().IntVar(&sessions, "sessions", 5, "看前几个相关会话")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func sessionsTrailCmd(dbPath *string) *cobra.Command {
	var limit int
	var format string
	c := &cobra.Command{
		Use:   "trail <文件>",
		Short: "某个文件被哪些会话碰过（时间正序；按基名匹配）",
		Long: `例：mnemo sessions trail schema.sql

按**基名后缀**匹配而不是全等：同一个文件在不同机器/项目下的绝对路径不同，
人问"这个文件谁改过"时说的都是基名。`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rows, err := work.Trail(db, strings.Join(args, " "), limit)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(rows)
			}
			if len(rows) == 0 {
				fmt.Fprintf(out, "%s：没有会话碰过它（path 列没登记；试试 mnemo sessions show 或 recall）\n", args[0])
				return nil
			}
			fmt.Fprintf(out, "%s：%d 个会话碰过（时间正序）\n", args[0], len(rows))
			for _, r := range rows {
				via := ""
				switch r.Via {
				case "parent":
					via = "  ↳ 同一轮工作的父会话"
				case "child":
					via = "  ↳ 同一轮工作的子会话"
				}
				// 一跳来的邻居常常"没直接碰过"这个文件（父会话只提要求）：照实说，不假装它改过。
				hits := fmt.Sprintf("%-3d 次", r.Events)
				if r.Via != "" && r.Events == 0 {
					hits = "未直接碰过"
				}
				fmt.Fprintf(out, "  %s  %s  %s  %s%s\n", shortID(r.SessionID), hits,
					oneLine(r.Title, 46), projectName(r.Project), via)
			}
			return nil
		},
	}
	c.Flags().IntVar(&limit, "limit", 20, "最多列几个会话")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func sessionsTestsCmd(dbPath *string) *cobra.Command {
	var weeks int
	var format string
	c := &cobra.Command{
		Use:   "tests",
		Short: "测试/构建跑批按周统计（哪一周开始红了）",
		Long: `把 events 里 tool_call 的 go test / npm test / pytest / cargo test / go build …
按 ISO 周聚合，退出码取自同一会话里紧随其后的 tool_result。

事件表没有 tool_call_id 列，配对是启发式（同会话 + 同 tool_name + turn_idx 之后第一条），
所以「有退出码」那列单独报：它不等于总条数。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rows, err := work.Tests(db, weeks)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(rows)
			}
			if len(rows) == 0 {
				fmt.Fprintln(out, "库里没有测试/构建跑批的记录")
				return nil
			}
			fmt.Fprintln(out, "周        跑批  红  有退出码")
			for _, w := range rows {
				fmt.Fprintf(out, "%s  %4d  %3d  %4d\n", w.Week, w.Runs, w.Failed, w.Known)
			}
			return nil
		},
	}
	c.Flags().IntVar(&weeks, "weeks", 12, "最近几周")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func sessionsWIPCmd(dbPath *string) *cobra.Command {
	var project, format string
	c := &cobra.Command{
		Use:   "wip",
		Short: "最近一个会话干到哪儿（接手前先看：他在追什么 / 改到哪 / 跑过什么）",
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			w, err := work.WIP(db, project)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if w == nil {
				fmt.Fprintln(out, "没有会话")
				return nil
			}
			if format == "json" {
				return json.NewEncoder(out).Encode(w)
			}
			fmt.Fprintf(out, "%s  %s  %s\n", shortID(w.SessionID), oneLine(w.Title, 60), projectName(w.Project))
			if len(w.UserTurns) > 0 {
				fmt.Fprintln(out, "\n最后在追：")
				for i := len(w.UserTurns) - 1; i >= 0; i-- {
					fmt.Fprintf(out, "  · %s\n", w.UserTurns[i])
				}
			}
			if len(w.Files) > 0 {
				fmt.Fprintln(out, "\n动过的文件：")
				for _, f := range w.Files {
					fmt.Fprintf(out, "  · %s\n", shortPath(f))
				}
			}
			if len(w.Commands) > 0 {
				fmt.Fprintln(out, "\n最后跑的命令：")
				for i := len(w.Commands) - 1; i >= 0; i-- {
					fmt.Fprintf(out, "  $ %s\n", w.Commands[i])
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&project, "project", "", "只看这个项目（空=全部）")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// shortPath 长路径只留尾部（终端一行放不下；基名在最后，那才是人认的那部分）。
func shortPath(p string) string {
	if len([]rune(p)) <= 70 {
		return p
	}
	r := []rune(p)
	return "…" + string(r[len(r)-69:])
}

var _ = context.Background

// sessionsFrictionCmd 反复踩的坑。
func sessionsFrictionCmd(dbPath *string) *cobra.Command {
	var days, limit int
	var format string
	c := &cobra.Command{
		Use:   "friction",
		Short: "反复出现的失败（失败的 tool_result 按错误指纹聚类，按「几个会话踩过」排序）",
		Long: `只统计**有退出码的失败**（exit_code≠0）：老会话很多没记退出码，
把文本里带 error 的正常输出也算进来时噪声远大于信号（实测）。

指纹会去掉路径/数字/哈希，把"看起来不同的同一件事"折到一起：
同一件事踩了 5 个会话，比同一个会话踩 20 次更值得修。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rows, err := work.Friction(db, days, limit)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(rows)
			}
			if len(rows) == 0 {
				fmt.Fprintln(out, "没有记录到失败的跑批（老会话常缺退出码；换 sessions trail / recall 找具体报错）")
				return nil
			}
			for _, f := range rows {
				fmt.Fprintf(out, "%d 会话 / %d 次  exit=%d  %s\n", f.Sessions, f.Hits, f.ExitCode, dateTextOrDash(f.LastTS))
				fmt.Fprintf(out, "  %s\n", f.Sample)
			}
			return nil
		},
	}
	c.Flags().IntVar(&days, "days", 0, "只看最近几天（0=全部）")
	c.Flags().IntVar(&limit, "limit", 15, "最多几组")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// sessionsHowCmd 某主题当时跑的命令。
func sessionsHowCmd(dbPath *string) *cobra.Command {
	var sessions, limit int
	var format string
	c := &cobra.Command{
		Use:   "how <主题>",
		Short: "某个主题当时到底跑的是什么命令（先召回会话，再统计这些会话里的 tool_call）",
		Long: `例：mnemo sessions how "给 Windows 端发版"

与 files 同一个套路：召回定范围、结构化列给答案。排序按"被几个会话跑过"，
所以"每次发版都跑的那条"排在最前面，不是最啰嗦的那条。`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rows, sids, err := work.How(cmd.Context(), db, joinArgs(args), sessions, limit)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(map[string]any{"query": joinArgs(args), "sessions": sids, "commands": rows})
			}
			if len(rows) == 0 {
				fmt.Fprintf(out, "「%s」相关的 %d 个会话里没有记录命令（查询词越少越灵，试试两三个关键词）\n", joinArgs(args), len(sids))
				return nil
			}
			fmt.Fprintf(out, "「%s」相关的 %d 个会话里跑过的命令：\n", joinArgs(args), len(sids))
			for _, r := range rows {
				fmt.Fprintf(out, "  %d 会话 / %d 次  $ %s\n", len(r.Sessions), r.Count, r.Command)
			}
			return nil
		},
	}
	c.Flags().IntVar(&sessions, "sessions", 5, "看前几个相关会话")
	c.Flags().IntVar(&limit, "limit", 12, "最多几条命令")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// sessionsHandoffCmd 交接包：现场 + 已落定的 + 没做完的。
func sessionsHandoffCmd(dbPath *string) *cobra.Command {
	var project, format string
	var noteDays int
	c := &cobra.Command{
		Use:   "handoff",
		Short: "交接包：现场（wip）+ 最近落定的笔记 + 最后一条回复里没做完的项",
		Long: `接手的 agent 只需要三样：改到哪、已经定了什么（别再翻案）、还差什么没做。
完整对话流归 mnemo sessions show，不进交接包。

「没做完」是**原句摘录**（下一步/待办/TODO/未做/还需要…），不改写 —— 它要能对着原文核对。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			h, err := work.Handoff(db, project, noteDays)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(h)
			}
			if h.WIP == nil {
				fmt.Fprintln(out, "没有会话")
				return nil
			}
			w := h.WIP
			fmt.Fprintf(out, "## 现场\n%s  %s  %s\n", shortID(w.SessionID), oneLine(w.Title, 60), projectName(w.Project))
			for i := len(w.UserTurns) - 1; i >= 0; i-- {
				fmt.Fprintf(out, "  · 在追：%s\n", w.UserTurns[i])
			}
			for _, f := range w.Files {
				fmt.Fprintf(out, "  · 动过：%s\n", shortPath(f))
			}
			for i := len(w.Commands) - 1; i >= 0; i-- {
				fmt.Fprintf(out, "  $ %s\n", w.Commands[i])
			}
			if len(h.Next) > 0 {
				fmt.Fprintln(out, "\n## 没做完（原句）")
				for _, s := range h.Next {
					fmt.Fprintf(out, "  · %s\n", s)
				}
			}
			if len(h.Notes) > 0 {
				fmt.Fprintln(out, "\n## 已定（别再翻案）")
				for _, n := range h.Notes {
					fmt.Fprintf(out, "  · [note:%d] %s\n", n.ID, n.Text)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&project, "project", "", "只看这个项目（空=全部）")
	c.Flags().IntVar(&noteDays, "note-days", 14, "最近几天的笔记算“已定”")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// dateTextOrDash 毫秒时间戳 → 日期（0 显示 -）。
func dateTextOrDash(ts int64) string {
	if ts == 0 {
		return "-"
	}
	return time.UnixMilli(ts).Format("2006-01-02")
}

// sessionsStatsCmd 库的总量 / 项目分布 / 周活动。
func sessionsStatsCmd(dbPath *string) *cobra.Command {
	var projects, weeks int
	var format string
	c := &cobra.Command{
		Use:   "stats",
		Short: "库的总量、项目分布与周活动（内容视角；运维视角看 mnemo status）",
		Long: `回答"这个库里到底有什么"：会话/事件/笔记/页/卡/提交各多少、前几个项目多大、
最近十几周每周新增多少会话。

与 mnemo status 的区别：status 报采集源、游标、最后一次索引（**运维**），
stats 报内容规模与分布（**内容**）—— 想知道"记忆长了多少"看这里。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			st, err := work.ComputeStats(db, projects, weeks)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(st)
			}
			fmt.Fprintf(out, "会话 %d · 事件 %d · 笔记 %d · 页 %d · 卡 %d · 提交 %d\n",
				st.Sessions, st.Events, st.Notes, st.Pages, st.Cards, st.Commits)
			if st.FirstTS > 0 {
				fmt.Fprintf(out, "时间跨度 %s → %s\n", dateTextOrDash(st.FirstTS), dateTextOrDash(st.LastTS))
			}
			if len(st.Projects) > 0 {
				fmt.Fprintln(out, "\n项目（按会话数）：")
				for _, p := range st.Projects {
					fmt.Fprintf(out, "  %-4d 会话 / %-6d 事件  %s\n", p.Sessions, p.Events, projectName(p.Project))
				}
			}
			if len(st.Weeks) > 0 {
				fmt.Fprintln(out, "\n周活动（会话数）：")
				max := 1
				for _, w := range st.Weeks {
					if w.Sessions > max {
						max = w.Sessions
					}
				}
				for _, w := range st.Weeks {
					fmt.Fprintf(out, "  %s %-4d %s\n", w.Week, w.Sessions, strings.Repeat("▏", w.Sessions*24/max+1))
				}
			}
			return nil
		},
	}
	c.Flags().IntVar(&projects, "projects", 8, "列前几个项目")
	c.Flags().IntVar(&weeks, "weeks", 12, "最近几周的周活动")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

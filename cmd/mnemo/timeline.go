package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/project"
)

// timelineCmd 按时间看"这段时间发生了什么"（笔记 / 会话 / 页）。
//
// 与 recall 的分工：recall 是"按查询找"（你得先想起关键词），
// timeline 是"按时间找"（人常常先想起时间：上周、那次重构前后）。
// 零模型、只读、一条 SQL 一层，不新增任何派生数据。
func timelineCmd() *cobra.Command {
	var (
		dbPath  string
		since   string
		until   string
		project string
		per     int
		asJSON  bool
	)
	c := &cobra.Command{
		Use:   "timeline",
		Short: "时间线：这段时间定下了什么、干了哪些活、聚出了哪些页",
		Long: `按时间列出笔记 / 会话 / 页（零模型，只读）。

默认最近 7 天。三种各取 --per 条，合并后按时间倒序 —— 目的是"一眼看出主线"，
不是全量归档（要全量就按时间筛 recall / sessions ls）。

示例：
  mnemo timeline                       # 最近 7 天
  mnemo timeline --since 30d           # 最近 30 天
  mnemo timeline --since 2026-11-20 --until 2026-11-24 --project mnemo
  mnemo timeline --json                # 给脚本/界面用`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sinceMs, untilMs, err := timelineRange(since, until, time.Now())
			if err != nil {
				return err
			}
			db, err := openRecallDB(dbPath)
			if err != nil {
				return err
			}
			if db == nil {
				return fmt.Errorf("还没有库：%s", dbPath)
			}
			defer db.Close()

			rows, err := db.Timeline(sinceMs, untilMs, project, per)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return json.NewEncoder(out).Encode(map[string]any{
					"since": sinceMs, "until": untilMs, "project": project, "rows": rows,
				})
			}
			if len(rows) == 0 {
				fmt.Fprintf(out, "这段时间（%s → %s）没有笔记/会话/页。\n",
					time.UnixMilli(sinceMs).Format("2006-01-02"), time.UnixMilli(untilMs).Format("2006-01-02"))
				return nil
			}
			label := map[string]string{"note": "笔记", "session": "会话", "page": "页  "}
			day := ""
			for _, r := range rows {
				d := time.UnixMilli(r.At).Format("2006-01-02")
				if d != day {
					if day != "" {
						fmt.Fprintln(out)
					}
					fmt.Fprintf(out, "%s\n", d)
					day = d
				}
				title := clipRunes(r.Title, timelineTitleMax)
				if title == "" {
					title = "（无标题）"
				}
				meta := r.Meta
				if r.Kind == "note" && meta != "" {
					meta = "[" + meta + "]"
				}
				if r.Kind == "session" {
					// 会话 id 前 8 位够认（全 id 太长，时间线上只用来对照 sessions show）
					id := r.ID
					if len(id) > 8 {
						id = id[:8]
					}
					meta = strings.TrimSpace(meta + " " + id)
				}
				line := fmt.Sprintf("  %s %s", label[r.Kind], title)
				if meta != "" {
					line += "  " + meta
				}
				// 项目名走同一份归一（internal/project）：库里存的是绝对 cwd，
				// 时间线上显示全路径会把每行挤爆，也让同一项目看起来像好几个
				if proj := projName(r.Project); proj != "" && proj != "*" {
					line += "  · " + proj
				}
				fmt.Fprintln(out, line)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&since, "since", "7d", "起点（7d / 30d / 2006-01-02 / RFC3339）")
	c.Flags().StringVar(&until, "until", "", "终点（默认现在）")
	c.Flags().StringVar(&project, "project", "", "只看着一个项目（子串匹配）")
	c.Flags().IntVar(&per, "per", 20, "每类最多几条（笔记/会话/页各算）")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

// timelineRange 解析时间范围（支持 `7d` / `30d` 这种相对写法）。
//
// 为什么不用现成的 parseSince：那个是评测口径（"只召回早于该时间"），
// 而这里的 `7d` 是"最近 7 天"——两种语义混在一处迟早写错方向。
func timelineRange(since, until string, now time.Time) (int64, int64, error) {
	sinceMs, err := timelinePoint(since, now, "since")
	if err != nil {
		return 0, 0, err
	}
	untilMs := now.UnixMilli()
	if strings.TrimSpace(until) != "" {
		untilMs, err = timelinePoint(until, now, "until")
		if err != nil {
			return 0, 0, err
		}
	}
	if sinceMs == 0 {
		sinceMs = now.AddDate(0, 0, -7).UnixMilli()
	}
	if untilMs < sinceMs {
		return 0, 0, fmt.Errorf("--until 早于 --since")
	}
	return sinceMs, untilMs, nil
}

// timelinePoint 单个时间点：`<N>d` 相对现在，或绝对日期。
func timelinePoint(s string, now time.Time, flag string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("看不懂 --%s 的 %q（相对写法形如 7d）", flag, s)
		}
		return now.AddDate(0, 0, -n).UnixMilli(), nil
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UnixMilli(), nil
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UnixMilli(), nil
	}
	return 0, fmt.Errorf("看不懂 --%s 的 %q（用 7d / 2006-01-02 / RFC3339）", flag, s)
}

// timelineTitleMax 时间线上一行标题的最大字符数（按 rune 算，中文不腰斩）。
const timelineTitleMax = 64

// clipRunes 截到 n 个字符（超了加省略号；中文/emoji 不会被切成半个字）。
func clipRunes(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// projName 项目名归一（内部包叫 project，与本地变量名撞，这里包一层取短名）。
func projName(p string) string { return project.Normalize(p) }

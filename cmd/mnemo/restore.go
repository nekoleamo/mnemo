package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/work"
)

// restoreCmd 把 agent 从某个文件里**替换掉的原文**还回来。
//
// 为什么需要它：编辑工具的调用参数（`edits[].oldText` / `old_string`）本来就随会话入库，
// 所以"改坏了要还原"不需要文件快照 —— 库里 1345 个文件、7743 次编辑都在
// （超 2 KB 的正文由 event_blobs 完整保留）。
//
// 语义是列"被替换的 span"（不是整文件快照）：
// 默认只列最新 30 条，`--span n` 打印一条的完整原文，`-o` 写出（已有文件不加 `--force` 不动）。
//
// 安全：这是**只读**命令，唯一会写盘的是 `-o`，而且默认拒绝覆盖已有文件。
func restoreCmd() *cobra.Command {
	var (
		dbPath  string
		spanN   int
		outPath string
		force   bool
		all     bool
		limit   int
		jsonOut bool
	)
	c := &cobra.Command{
		Use:   "restore <path>",
		Short: "还原被 agent 替换掉的原文（从编辑参数里取，不需要文件快照）",
		Long: `列出某个文件被替换过的原文片段（最新在前），--span 打印一条的完整原文，-o 写出。

path 可以写绝对路径，也可以写相对仓库根的路径（按 "/"+path 后缀匹配）。

例：
  mnemo restore cmd/mnemo/main.go            # 最近 30 条被替换的片段
  mnemo restore cmd/mnemo/main.go --span 2   # 打印第 2 条的完整原文
  mnemo restore src/server.go --span 1 -o server.go.old   # 写到文件（不覆盖已有文件）`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			// 列的时候按 --limit 截；取具体某一条时必须能看到全部，否则 --span 会指到不存在的序号
			n := limit
			if spanN > 0 || all {
				n = 0
			}
			spans, err := work.RestoreSpans(db, args[0], n)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(spans) == 0 {
				fmt.Fprintf(out, "没有找到 %s 的编辑记录（这个文件没被 agent 改过，或 path 写错了）\n", args[0])
				return nil
			}

			if spanN > 0 {
				if spanN > len(spans) {
					return fmt.Errorf("只有 %d 条被替换的片段（--span 从 1 数）", len(spans))
				}
				s := spans[spanN-1]
				if outPath == "" {
					if jsonOut {
						enc := json.NewEncoder(out)
						enc.SetIndent("", "  ")
						return enc.Encode(s)
					}
					fmt.Fprint(out, s.OldText)
					if !strings.HasSuffix(s.OldText, "\n") {
						fmt.Fprintln(out)
					}
					return nil
				}
				if _, err := os.Stat(outPath); err == nil && !force {
					return fmt.Errorf("%s 已存在（确认真要覆盖后用 --force）", outPath)
				}
				if err := os.WriteFile(outPath, []byte(s.OldText), 0o644); err != nil {
					return err
				}
				fmt.Fprintf(out, "已写出 %s（%d 字节，来自 %s %s）\n",
					outPath, len(s.OldText), shortSession(s.SessionID), timeText(s.TS))
				return nil
			}

			if jsonOut {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(spans)
			}
			fmt.Fprintf(out, "%s：%d 条被替换的片段（最新在前）\n", args[0], len(spans))
			for i, s := range spans {
				fmt.Fprintf(out, "%2d. %s  %s  %s  %d 行%s\n", i+1,
					timeText(s.TS), shortSession(s.SessionID), s.ToolName,
					strings.Count(s.OldText, "\n")+1, truncatedMark(s.Truncated))
				fmt.Fprintf(out, "    %s\n", firstLine(s.OldText, 110))
			}
			fmt.Fprintf(out, "\n看完整原文：mnemo restore %s --span <序号>\n", args[0])
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().IntVar(&spanN, "span", 0, "打印第几条的完整原文（从 1 数）")
	c.Flags().StringVarP(&outPath, "out", "o", "", "把 --span 的原文写到文件（默认不覆盖已有文件）")
	c.Flags().BoolVar(&force, "force", false, "允许覆盖已存在的 -o 文件")
	c.Flags().BoolVar(&all, "all", false, "列出全部（默认只列最新 30 条）")
	c.Flags().IntVar(&limit, "limit", 30, "最多列几条（--all 时忽略）")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出（给脚本/GUI 用）")
	return c
}

// timeText 毫秒时间戳 → 本地时间（秒级）。
func timeText(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04")
}

// firstLine 取首行并截断（列片段时只看一眼"改了哪儿"）。
func firstLine(s string, n int) string {
	line := strings.SplitN(strings.TrimSpace(s), "\n", 2)[0]
	if r := []rune(line); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return line
}

// truncatedMark 原文来自 event_blobs（超 2 KB 被外置）时标注一下。
func truncatedMark(t bool) string {
	if t {
		return "（外置正文）"
	}
	return ""
}

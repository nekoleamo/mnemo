package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// srcCmd 采集源管理：退役一个源（换 harness、不再导出）时用它，而不是删源、也不是手改库。
//
// 为什么需要（实测：2026-11-27）：某个采集源停更后（如归档导入的历史数据），
// doctor 每天报一条"源停更 25 小时"，而**没有任何命令能把它停掉** ——
// 删源行会被 sessions 的外键挡住（历史会话还指着它），手改 meta/库又不是个正经做法。
// doctor 本来就认 enabled=0（只说一句"已停用"），缺的只是一个入口。
func srcCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "src",
		Short: "采集源：列出 / 停用 / 启用（退役用「停用」，别删源）",
		Long: `采集源管理。

  mnemo src ls                  # id / 状态 / 根目录 / 会话数 / 上次成功
  mnemo src disable <源 id>         # 停用：数据留着，index/doctor 不再追它
  mnemo src enable <源 id>          # 反悔了就启用

为什么是"停用"不是"删"：sessions 表用外键指着源，删行会被挡住；
而停用之后 doctor 只说一句"已停用"，不会每天报"源停更"。`,
		Args: cobra.NoArgs,
	}
	c.PersistentFlags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")

	c.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "列出采集源与健康状态",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.OpenRead(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			srcs, err := db.SourceHealthAll()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(srcs) == 0 {
				fmt.Fprintln(out, "没有任何采集源（mnemo setup / mnemo index --source pi --root …）")
				return nil
			}
			fmt.Fprintf(out, "%-16s %-6s %-8s %-22s %s\n", "id", "状态", "会话", "上次成功", "根目录")
			for _, s := range srcs {
				state := "启用"
				if !s.Enabled {
					state = "停用"
				}
				last := "从未"
				if s.LastOKAt > 0 {
					last = agoText(s.LastOKAt)
				}
				// 根目录不在 SourceHealthAll 里，单读一次（源很少，几条 SELECT 无所谓）
				root := ""
				if all, err := db.SourcesAll(); err == nil {
					for _, a := range all {
						if a.ID == s.ID {
							root = a.Root
						}
					}
				}
				fmt.Fprintf(out, "%-16s %-6s %-8d %-22s %s\n", s.ID, state, s.Sessions, last, oneLine(root, 60))
			}
			return nil
		},
	})

	toggle := func(on bool) *cobra.Command {
		use, short := "disable <id>", "停用采集源（数据与游标都留着）"
		if on {
			use, short = "enable <id>", "重新启用采集源"
		}
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				id := strings.TrimSpace(args[0])
				db, err := store.Open(dbPath)
				if err != nil {
					return err
				}
				defer db.Close()
				ok, err := db.SetSourceEnabled(id, on)
				if err != nil {
					return err
				}
				if !ok {
					var ids []string
					if all, err := db.SourcesAll(); err == nil {
						for _, a := range all {
							ids = append(ids, a.ID)
						}
					}
					return fmt.Errorf("没有 id=%q 这个源（有：%s）", id, strings.Join(ids, ", "))
				}
				out := cmd.OutOrStdout()
				if on {
					fmt.Fprintf(out, "已启用源 %s：下次 mnemo index / maintain 会继续追它\n", id)
				} else {
					fmt.Fprintf(out, "已停用源 %s：历史数据与游标都留着，index/doctor 不再追它（mnemo src enable %s 可恢复）\n", id, id)
				}
				return nil
			},
		}
	}
	c.AddCommand(&cobra.Command{
		Use:   "check",
		Short: "采集覆盖自查：每个已知 harness 的目录/登记/会话数",
		Args:  cobra.NoArgs,
		RunE:  srcCheckCmd(&dbPath).RunE,
	}, toggle(false), toggle(true))
	return c
}

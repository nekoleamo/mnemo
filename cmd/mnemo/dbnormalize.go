package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// dbNormalizeProjectsCmd 把 facts/notes/cards 的 project 回填成规范形态（B0，v14 之后）。
//
// 为什么是独立命令而不是迁移的一部分（方案 §3.2 的关键修正）：
//   - 迁移是不可逆的门，回填是可重试的作业；混在一起会把"升级失败"和"数据看起来奇怪"变成同一种病；
//   - 回填要先按 session.cwd 把 `$HOME` 那一批找回来，这需要**读别的表**（迁移只该加结构）；
//   - 回滚手段不同：迁移靠快照，回填靠 `--revert`（从 project_raw 读回）。
func dbNormalizeProjectsCmd() *cobra.Command {
	var dbPath string
	var dry, apply, revert bool
	c := &cobra.Command{
		Use:   "normalize-projects",
		Short: "把 facts/notes/cards 的 project 回填成规范形态（先 --dry 看，再 --apply；--revert 撤销）",
		Long: `修的是**现存缺陷**：写路径以前没走 project.Normalize，库里存着裸路径
（` + "`/Users/…/mnemo`、`Users/<user>`、`/private/tmp`" + `），而比较侧是精确匹配 ——
于是 ` + "`--project mnemo`" + ` 匹配不到存着长路径的那批笔记/事实/卡片，"项目偏向"静默失效。

回填两件事：
  1. ` + "`$HOME`" + ` 那一批先按 ` + "`session.cwd`" + ` 找回项目，找不回才落 ` + "`*`" + `；
  2. 其余按 ` + "`project.Normalize`" + ` 归一（相对路径、拼写变体都归）。

原值存进 ` + "`project_raw`" + `，所以 ` + "`--revert`" + ` 能一条条读回去（这也是"回填可重试"的前提）。

  mnemo db normalize-projects --dry       # 只看会改什么（样本 20 条 + 各表条数）
  mnemo db normalize-projects --apply     # 真改（一个事务，失败全回滚）
  mnemo db normalize-projects --revert    # 撤回（project = project_raw，NULL 表示没回填过）`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !dry && !apply && !revert {
				return fmt.Errorf("要么 --dry 先看，要么 --apply 真改（--revert 撤销）")
			}
			if apply && revert {
				return fmt.Errorf("--apply 与 --revert 不能同时给")
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if revert {
				n, err := db.RevertProjects(dry)
				if err != nil {
					return err
				}
				verb := "已撤回"
				if dry {
					verb = "（dry-run）会撤回"
				}
				fmt.Fprintf(out, "%s %d 行的 project（从 project_raw 读回）\n", verb, n)
				return nil
			}
			rep, err := db.NormalizeProjects(dry)
			if err != nil {
				return err
			}
			tables := []string{"sessions", "facts", "notes", "cards"}
			var parts []string
			for _, t := range tables {
				parts = append(parts, fmt.Sprintf("%s %d", t, rep.ByTable[t]))
			}
			verb := "已回填"
			if dry {
				verb = "（dry-run）会回填"
			}
			fmt.Fprintf(out, "%s %d 行：%s\n", verb, rep.Total, strings.Join(parts, " / "))
			if dry && len(rep.Items) > 0 {
				fmt.Fprintln(out, "样本（表 #id：原值 → 新值  理由）：")
				for _, it := range rep.Items {
					fmt.Fprintf(out, "  %-8s #%-6s %-42s → %-12s %s\n", it.Table, it.ID, truncRunes(it.From, 40), it.To, it.Why)
				}
				if rep.Total > len(rep.Items) {
					fmt.Fprintf(out, "  …还有 %d 行\n", rep.Total-len(rep.Items))
				}
			}
			fmt.Fprintf(out, "可回退：%d 行（project_raw 非空）\n", rep.Revertable)
			if !dry {
				fmt.Fprintln(out, "核验：mnemo doctor 里「非规范 project」应为 0；不顺手反悔用 --revert")
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.BoolVar(&dry, "dry", false, "只看会改什么（含 20 条样本）")
	f.BoolVar(&apply, "apply", false, "真改（一个事务）")
	f.BoolVar(&revert, "revert", false, "从 project_raw 读回原值")
	return c
}

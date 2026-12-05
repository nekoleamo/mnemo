package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// noteVerifyCmd 结论层的机械核验：哪些 accepted 的笔记已经对不上现实。
//
// 这个命令存在的理由（2026-12-04）：写路径已经很保守（pending 默认 + 来源会话 + 人工 accept），
// 但**没有东西会在结论过期之后把它找出来** —— 错误的结论一直以"真值"形态参与召回，
// 模型照着它做事，新的错误又写回库里。核验能力必须先有，"更正记忆"这件事才有可能自动化。
//
// 只做机械可判的两类（见 store.AuditNotes）：来源会话没了、结论里写的路径没了。
// 判不了的不出现在这里 —— 报一堆"我猜有问题"比不报更坏。
func noteVerifyCmd() *cobra.Command {
	var dbPath, root string
	var limit int
	var jsonOut bool
	c := &cobra.Command{
		Use:   "verify",
		Short: "核验 accepted 笔迹还对不对得上现实（来源会话/路径），列出可疑清单",
		Long: `只读体检：不改库、不调模型。

  mnemo note verify                 # 人读的清单
  mnemo note verify --json          # 脚本/GUI 用
  mnemo note verify --limit 500     # 只看最近 500 条 accepted/provisional（默认 200）

两类机械可判的问题：

  orphan      来源会话不存在了（forget 软删/硬删，或从没索引成功）→ 结论无从核对
  stale-path  结论里写的文件路径在项目目录下已经不存在 → 这条结论的前提变了

判不了的（"这个决定还成立吗"）不进这张表：那是 ` + "`mnemo note review`" + ` 的抽样问题，不是机器能判的。
退出码：0 = 没有可疑项；1 = 有（方便脚本/CI 用）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if root == "" {
				if wd, err := os.Getwd(); err == nil {
					root = wd
				}
			}
			issues, err := db.AuditNotes(limit, root)
			if err != nil {
				return err
			}
			if jsonOut {
				if err := json.NewEncoder(out).Encode(map[string]any{
					"checked_limit": limit, "issues": issues, "n": len(issues),
				}); err != nil {
					return err
				}
			} else if len(issues) == 0 {
				fmt.Fprintf(out, "✓ 没有发现可疑结论（最近 %d 条 accepted/provisional）\n", limit)
			} else {
				fmt.Fprintf(out, "⚠ %d 条结论对不上现实（最近 %d 条里）：\n\n", len(issues), limit)
				for _, it := range issues {
					fmt.Fprintf(out, "  #%d [%s] %s · %s\n", it.NoteID, it.Code, it.Project, it.Kind)
					fmt.Fprintf(out, "      %s\n", oneLine(it.Text, 160))
					fmt.Fprintf(out, "      → %s\n", it.Detail)
					fmt.Fprintf(out, "      %s\n\n", it.Action)
				}
				fmt.Fprintln(out, "修完再跑一次；这些结论在修之前仍然会参与召回（它现在还是 accepted）。")
			}
			if len(issues) > 0 {
				return errStatus{len(issues)}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&root, "root", "", "路径类结论按哪个目录解析（默认当前目录；跨机结论还会对文档层索引查一次）")
	c.Flags().IntVar(&limit, "limit", 200, "只看最近多少条 accepted/provisional")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出（给 GUI / 脚本）")
	return c
}

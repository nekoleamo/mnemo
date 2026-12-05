package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// noteSupersedeCmd 显式"新结论取代旧结论"。
//
// 为什么单独一个动词（2026-12-04）：这件事现在要记两条命令之一 ——
// `note add --rel supersedes:12 --evidence …` 或 `note accept 37 --rel supersedes:12 --evidence …`，
// 而且"旧结论立刻退出召回"这件事藏在 `--rel` 的副作用里，文档里也只有一句提示。
// 结论演化是记忆层最常发生的一件事，它该有自己的动词：
//
//	mnemo note supersede 37 12 --evidence "note:12 说默认关；这次实测开了掉 hit@1"
//
// 一次做三件事：写 supersedes 边（带证据，store 强制）、旧笔记 state=superseded、
// 把"旧结论来源会话所在的页"标脏（页正文常常转述会话里的结论，结论变了它就该重看）。
func noteSupersedeCmd() *cobra.Command {
	var dbPath, evidence, why string
	c := &cobra.Command{
		Use:   "supersede <新 id> <旧 id>",
		Short: "新结论取代旧结论（写边 + 旧笔记退出召回 + 相关页标脏）",
		Long: `一次做完"换结论"该做的三件事：

  1. 写一条 declared 边 supersedes（**必须** --evidence：写结论时证据就在手里，给不出就说明是猜的）；
  2. 旧笔记 state=superseded（立刻退出召回，但仍然留档、能 ` + "`note rels`" + ` 溯源）；
  3. 旧笔记来源会话所在的页标 stale（不自动重建 —— 重建会把人工写的正文换成抽取式）。

  mnemo note supersede 37 12 --evidence "note:12 说默认关；这次实测开了掉 hit@1"
  mnemo note supersede 37 12 --evidence "…" --why "换模型后这条不再成立"

等价于 ` + "`mnemo note accept 37 --rel supersedes:12 --evidence …`" + `，但语义写在命令上、副作用写在帮助里。
证据会被记录，所以别写"看起来像"这种话：它是以后判断"当初凭什么这么定"的唯一线索。`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			newID, err := parseNoteID(args[0])
			if err != nil {
				return err
			}
			oldID, err := parseNoteID(args[1])
			if err != nil {
				return err
			}
			if newID == oldID {
				return fmt.Errorf("新结论和旧结论是同一条（#%d）", newID)
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			// 先看旧那条的来源会话（标脏要用；缺了也不影响取代本身）。
			old, err := db.NoteByID(oldID)
			if err != nil {
				return err
			}
			if _, err := db.DeclareNoteRel(store.NoteRel{
				Src: newID, Dst: oldID, Kind: "supersedes",
				Evidence: evidence, Why: why,
			}); err != nil {
				return err
			}
			fmt.Fprintf(out, "#%d 取代 #%d（旧结论已退出召回，留档可 `note rels %d` 溯源）\n", newID, oldID, oldID)

			if old.SourceSession != "" {
				if n, err := db.MarkPagesStaleBySession(old.SourceSession); err != nil {
					fmt.Fprintf(out, "提示：相关页标脏失败（%v）—— 手动看一眼 `mnemo page ls`\n", err)
				} else if n > 0 {
					fmt.Fprintf(out, "已把 %d 个相关页标为 stale（正文里可能还转述着旧结论）：`mnemo page build` 会重建选中页，人工页不会被覆盖\n", n)
				}
			}
			if old.State != "accepted" && old.State != "superseded" {
				fmt.Fprintf(out, "提示：旧的 #%d 原本是 %s（没进过召回），这次只留了取代关系\n", oldID, old.State)
			}
			return nil
		},
	}
	c.Flags().StringVar(&evidence, "evidence", "", "证据（必填）：这条取代凭什么成立 —— 写结论时证据就在手里")
	c.Flags().StringVar(&why, "why", "", "补充说明（可选；和 --evidence 的区别是它不要求可核对）")
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	_ = c.MarkFlagRequired("evidence")
	return c
}

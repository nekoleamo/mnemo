package main

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// forgetCmd "忘掉这条"：隐私是记忆产品的硬需求，不能只有"删库重来"。
//
// 两档（默认软删）：
//
//	软删  写 sessions.deleted_at / notes.state='rejected'，所有读路径立刻看不见它；
//	      行还在，可以人工回滚，也挡住了"下次索引又把它写回来"。
//	硬删  连正文一起删（events / event_blobs / 笔记正文），库文件里不再有这段文本。
//
// 为什么不给个 y/n 交互：这个命令是给脚本和"我现在就要它消失"的场景用的，
// 交互只会让它不可脚本化。破坏性由 --hard 这个显式开关承担。
func forgetCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "forget",
		Short: "忘掉一个会话 / 笔记 / 文档（默认软删，--hard 连正文一起删）",
		Long: `忘掉一条记忆。默认软删（读路径立刻不可见、行保留），--hard 连正文一起删。

  mnemo forget session 01a2…            # 软删：召回/注入立刻看不见它
  mnemo forget session 01a2… --hard     # 硬删：events 与 blob 正文从库里消失
  mnemo forget note 12 --hard           # 笔记：软删 = state='rejected'
  mnemo forget doc 34                   # 文档：只删索引行（源文件还在，下次 maintain 会重收）

⚠️ 软删不会让源会话文件消失：采集是游标驱动的，删行反而可能被下一次 index 写回来，
所以"行 + deleted_at"才是可靠的忘掉方式。真要断源，删源文件或从源里排除该目录。`,
	}
	c.AddCommand(forgetSessionCmd(), forgetNoteCmd(), forgetDocCmd())
	return c
}

// forgetFlags 三个子命令共用的开关。
func forgetFlags(c *cobra.Command, dbPath *string, hard, dry *bool) {
	c.Flags().StringVar(dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(hard, "hard", false, "连正文一起删（不可回滚）")
	c.Flags().BoolVar(dry, "dry", false, "只看会做什么，不写库")
}

func forgetSessionCmd() *cobra.Command {
	var dbPath string
	var hard, dry bool
	c := &cobra.Command{
		Use:   "session <id...>",
		Short: "忘掉会话（默认软删，--hard 连事件正文一起删）",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			for _, arg := range args {
				id, err := resolveSession(db, arg)
				if err != nil {
					return err
				}
				if dry {
					fmt.Fprintf(out, "（dry）会忘掉会话 %s（hard=%v）\n", id, hard)
					continue
				}
				rep, err := db.ForgetSession(id, hard)
				if err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						fmt.Fprintf(out, "%s：没找到（或已经忘过）\n", id)
						continue
					}
					return err
				}
				if !hard {
					fmt.Fprintf(out, "已忘掉会话 %s（软删：召回/注入不再返回它）\n", id)
					continue
				}
				// 硬删要看得见“到底清了什么”—— 少清一张表就等于骗用户。
				fmt.Fprintf(out, "已硬删会话 %s：事件 %d · 正文 blob %d · 会话卡 %d · 合成问 %d · 向量 %d 段\n",
					id, rep.Events, rep.Blobs, rep.Cards, rep.Queries, rep.Vectors)
				if rep.PageMembers > 0 || rep.PagesStale > 0 {
					fmt.Fprintf(out, "  派生页：成员行 %d · 整页删除 %d · 标过期 %d（历史版本删除 %d）\n",
						rep.PageMembers, rep.PagesDeleted, rep.PagesStale, rep.PageRevs)
				}
				if rep.InjectLogs > 0 {
					fmt.Fprintf(out, "  注入记账 %d 行已删\n", rep.InjectLogs)
				}
				if rep.NotesDeleted > 0 || rep.NotesPinned > 0 {
					fmt.Fprintf(out, "  派生笔记：删除 %d 条 · pinned 保留 %d 条（已断源并退回待定）\n",
						rep.NotesDeleted, rep.NotesPinned)
				}
				if rep.FactsDeleted > 0 {
					fmt.Fprintf(out, "  事实层：删除 %d 条（这个会话产出的事实随原文一起忘）\n", rep.FactsDeleted)
				}
				if rep.PagesStale > 0 {
					fmt.Fprintln(out, "  提示：还有成员的页会在下次维护时用剩下的会话重建（正文是摘录，重建前可能残留旧文字）")
				}
			}
			if !dry && !hard {
				fmt.Fprintln(out, "恢复（撤销软删）请直接改库：UPDATE sessions SET deleted_at = NULL WHERE id = '…'")
			}
			return nil
		},
	}
	forgetFlags(c, &dbPath, &hard, &dry)
	return c
}

func forgetNoteCmd() *cobra.Command {
	var dbPath string
	var hard, dry bool
	c := &cobra.Command{
		Use:   "note <id...>",
		Short: "忘掉笔记（默认 → rejected，--hard 删正文）",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			for _, arg := range args {
				id, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
				if err != nil {
					return fmt.Errorf("笔记 id 必须是数字，拿到 %q", arg)
				}
				if dry {
					fmt.Fprintf(out, "（dry）会忘掉笔记 #%d（hard=%v）\n", id, hard)
					continue
				}
				if err := db.ForgetNote(id, hard); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						fmt.Fprintf(out, "笔记 #%d：没找到（或已经是 rejected）\n", id)
						continue
					}
					return err
				}
				if hard {
					fmt.Fprintf(out, "已硬删笔记 #%d\n", id)
				} else {
					fmt.Fprintf(out, "已忘掉笔记 #%d（state=rejected，不再进召回）\n", id)
				}
			}
			return nil
		},
	}
	forgetFlags(c, &dbPath, &hard, &dry)
	return c
}

func forgetDocCmd() *cobra.Command {
	var dbPath string
	var hard, dry bool
	c := &cobra.Command{
		Use:   "doc <id>",
		Short: "忘掉文档索引（源文件还在盘上，下次 maintain 会重收）",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			for _, arg := range args {
				id, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
				if err != nil {
					return fmt.Errorf("文档 id 必须是数字（mnemo doc ls 可看），拿到 %q", arg)
				}
				if dry {
					fmt.Fprintf(out, "（dry）会删掉文档索引 #%d\n", id)
					continue
				}
				ok, err := db.ForgetDoc(id, hard)
				if err != nil {
					return err
				}
				if !ok {
					fmt.Fprintf(out, "文档 #%d：没找到\n", id)
					continue
				}
				fmt.Fprintf(out, "已删掉文档索引 #%d（源文件未动：删文件或摘根目录才是断源）\n", id)
			}
			return nil
		},
	}
	forgetFlags(c, &dbPath, &hard, &dry)
	return c
}

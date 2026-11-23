package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// noteRepoCmd 仓库内记忆（`.mnemo/memory.jsonl`）的查看与导入。
//
// 为什么需要这一族命令：`notes.scope` 这一列以前**没有任何代码消费**（能设不能用的死旋钮，
// 2026-11-26 查出来时库里 108 条全是 local）。这里把它接通成"仓库内共享记忆"：
// 项目级的结论随仓库走、换机器 clone 下来一条命令补进库。
func noteRepoCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "repo",
		Short: "仓库内记忆（.mnemo/memory.jsonl）：status / import",
		Long: `项目记忆跟着仓库走：写进仓库根的 ` + store.RepoDirName + `/` + store.RepoMemoryFile + `，可以提交、可以团队共享。

  mnemo note add --scope repo --kind decision -- "这条结论跟着仓库走"
  mnemo note repo status          # 文件里几条、库里还差几条
  mnemo note repo import --dry    # 看会导入什么
  mnemo note repo import          # 把仓库文件里库里还没有的补进来（新机器 clone 后跑一次）

写文件时顺带确保 .gitattributes 里有 ` + store.RepoDirName + `/` + store.RepoMemoryFile + ` merge=union ——
两个分支各自追加结论后合并才不会冲突（union 让两边都留下）。`,
	}
	c.AddCommand(noteRepoStatusCmd(), noteRepoImportCmd())
	return c
}

func noteRepoStatusCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "status",
		Short: "仓库记忆文件与库的差异",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, notes, db, err := loadRepoMemory(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			have, err := db.NoteTextSet()
			if err != nil {
				return err
			}
			missing := 0
			for _, n := range notes {
				if _, ok := have[n.Text]; !ok {
					missing++
				}
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "仓库：%s\n", root)
			fmt.Fprintf(out, "文件：%s（%d 条）\n", store.RepoMemoryPath(root), len(notes))
			fmt.Fprintf(out, "库里已有：%d 条 · 待导入：%d 条\n", len(notes)-missing, missing)
			if missing > 0 {
				fmt.Fprintf(out, "导入：mnemo note repo import（先看：--dry）\n")
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

func noteRepoImportCmd() *cobra.Command {
	var (
		dbPath string
		dry    bool
	)
	c := &cobra.Command{
		Use:   "import",
		Short: "把仓库记忆文件里库里还没有的笔记导进库",
		Long: `导入是**只增**的（按正文去重）：文件是分发渠道，库是本机的事实；
不会因为文件里删了一条就把库里的删掉（删要走 mnemo note rm）。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, notes, db, err := loadRepoMemory(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			have, err := db.NoteTextSet()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			added := 0
			for _, n := range notes {
				if _, ok := have[n.Text]; ok {
					continue
				}
				if dry {
					fmt.Fprintf(out, "会导入：#%s %s — %s\n", n.Hash[:8], n.Kind, oneLineText(n.Text, 90))
					added++
					continue
				}
				// project 用仓库根：召回按 project 过滤，这样"这个仓库的结论"只在这个仓库里被想到
				if _, err := db.AddNote(store.Note{
					Project: root, Scope: "repo", Kind: n.Kind, State: "accepted",
					Text: n.Text, Tags: strings.Join(n.Tags, ","),
				}); err != nil {
					return fmt.Errorf("导入 %s: %w", n.Hash[:8], err)
				}
				added++
			}
			if dry {
				fmt.Fprintf(out, "（dry）会导入 %d 条\n", added)
				return nil
			}
			fmt.Fprintf(out, "导入 %d 条（仓库 %s）\n", added, root)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&dry, "dry", false, "只打印会导入什么")
	return c
}

// loadRepoMemory 找仓库根 + 读文件 + 打开库（三条命令共用的前置）。
func loadRepoMemory(dbPath string) (string, []store.RepoNote, *store.DB, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", nil, nil, err
	}
	root := store.RepoRoot(wd)
	if root == "" {
		return "", nil, nil, fmt.Errorf("当前目录不在 git 仓库里（%s 向上找不到 .git）", wd)
	}
	notes, err := store.ReadRepoNotes(store.RepoMemoryPath(root))
	if err != nil {
		return "", nil, nil, err
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return "", nil, nil, err
	}
	return root, notes, db, nil
}

// oneLineText 单行化并截断（列笔记时只看一眼）。
func oneLineText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// splitComma 逗号分隔标签 → 切片（空串 = nil）。
func splitComma(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

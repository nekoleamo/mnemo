package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/work"
)

// 最后两问：某个 commit / 某段改动是哪个会话、哪条提问产生的（origin），
// 以及"动手之前先看看历史上这摊事定过什么"（review）。
//
// 底座是 `session_commits`（派生表，schema v7）：从 `git commit` 的输出里扫出
// `[main 8583195] 标题`，零模型、纯文本。没有这张表时，只能靠 sha 在 events 里做子串搜索——
// 慢且答不出"哪条用户提问推着它发生的"。
func sessionsOriginCmd(dbPath *string) *cobra.Command {
	var format, project string
	var rebuild bool
	var limit int
	c := &cobra.Command{
		Use:   "origin <commit>",
		Short: "这个提交是哪个会话、哪条提问产生的（不给参数 = 最近一次提交）",
		Long: `例：
  mnemo sessions origin 8583195        # 短 sha 前缀就行
  mnemo sessions origin                # 库里最近一次提交
  mnemo sessions origin --rebuild      # 先把提交表重扫一遍（默认只在 maintain 里增量扫）

回答三样：哪个会话 / 哪条用户提问推着它发生 / 同一会话里前后的提交。
**不做**"git 里这个 commit 改了什么"——那是 git show --stat 的活，别在这里二次实现。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if rebuild {
				n, err := db.ExtractCommits(0)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "重扫提交：+%d 条\n", n)
			}
			sha := strings.Join(args, " ")
			rows, err := db.CommitsBySHA(sha, limit)
			if err != nil {
				return err
			}
			if sha == "" {
				// 没给 sha：取库里最近一条
				if rows, err = recentCommit(db); err != nil {
					return err
				}
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				type payload struct {
					Commits []store.CommitRow `json:"commits"`
					Prompt  string            `json:"prompt,omitempty"`
					Sibling []store.CommitRow `json:"sibling_commits,omitempty"`
				}
				p := payload{Commits: rows}
				if len(rows) > 0 {
					p.Prompt, _, _ = db.PromptBefore(rows[0].SessionID, rows[0].TurnIdx)
					p.Sibling, _ = db.CommitsOfSession(rows[0].SessionID, 20)
				}
				return json.NewEncoder(out).Encode(p)
			}
			if len(rows) == 0 {
				fmt.Fprintf(out, "没有记录（先 `mnemo maintain` 或 `mnemo sessions origin --rebuild`；"+
					"只认 `git commit` 输出里的 `[分支 sha] 标题` 那一行）\n")
				return nil
			}
			for _, r := range rows {
				fmt.Fprintf(out, "%s  %s\n", r.SHA, oneLine(r.Subject, 70))
				fmt.Fprintf(out, "  会话 %s  %s  %s\n", shortID(r.SessionID), oneLine(r.Title, 50), projectName(r.Project))
				if p, turn, _ := db.PromptBefore(r.SessionID, r.TurnIdx); p != "" {
					fmt.Fprintf(out, "  提问（第 %d 轮）：%s\n", turn, oneLine(p, 110))
				}
			}
			// 同一会话里的其他提交：连贯的改动链（review 时最有用的一项）
			if sib, _ := db.CommitsOfSession(rows[0].SessionID, 20); len(sib) > 1 {
				fmt.Fprintf(out, "\n同一会话的提交链（%d 条）：\n", len(sib))
				for _, s := range sib {
					mark := " "
					if s.SHA == rows[0].SHA {
						mark = "→"
					}
					fmt.Fprintf(out, " %s %s  %s\n", mark, s.SHA, oneLine(s.Subject, 60))
				}
			}
			return nil
		},
	}
	c.Flags().BoolVar(&rebuild, "rebuild", false, "先全量重扫提交表")
	c.Flags().IntVar(&limit, "limit", 5, "同一个 sha 最多看几个会话")
	c.Flags().StringVar(&project, "project", "", "（预留）只看这个项目")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// recentCommit 库里最近抽出的一条提交。
func recentCommit(db *store.DB) ([]store.CommitRow, error) {
	var sha string
	err := db.R().QueryRow(`SELECT sha FROM session_commits ORDER BY ts DESC LIMIT 1`).Scan(&sha)
	if err != nil {
		return nil, nil
	}
	return db.CommitsBySHA(sha, 1)
}

// sessionsReviewCmd 动手之前先看"这摊事历史上定过什么"。
func sessionsReviewCmd(dbPath *string) *cobra.Command {
	var format, project string
	var files []string
	c := &cobra.Command{
		Use:   "review [提交|文件…]",
		Short: "动手之前：这段改动/这些文件的会话、提问与已定笔记",
		Long: `两种用法：
  mnemo sessions review 8583195          # 一个提交：它的来源会话 + 相关笔记
  mnemo sessions review internal/work/work.go docs/教程.md   # 一批文件：谁碰过、定过什么

它给你的是**历史**（会话、提问、落定的笔记），不是对当前 diff 的意见 ——
diff 本身看 git diff，这里只补 git 里没有的那半：当时为什么这么改。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			// 提交形态：`review <sha>`
			if len(args) == 1 && looksLikeSHA(args[0]) {
				rows, err := db.CommitsBySHA(args[0], 3)
				if err != nil {
					return err
				}
				if len(rows) == 0 {
					fmt.Fprintf(out, "%s 没有记录（`mnemo sessions origin --rebuild` 重扫一次）\n", args[0])
					return nil
				}
				r := rows[0]
				fmt.Fprintf(out, "## 这个提交是谁做的\n%s  %s\n  会话 %s  %s\n", r.SHA,
					oneLine(r.Subject, 70), shortID(r.SessionID), oneLine(r.Title, 50))
				if p, turn, _ := db.PromptBefore(r.SessionID, r.TurnIdx); p != "" {
					fmt.Fprintf(out, "  提问（第 %d 轮）：%s\n", turn, oneLine(p, 110))
				}
				return reviewNotes(db, out, project, nil, r.SessionID)
			}

			// 文件形态：`review <文件…>`（也接受 `--files a,b`）
			paths := append([]string{}, files...)
			paths = append(paths, args...)
			if len(paths) == 0 {
				fmt.Fprintln(out, "给一个提交 sha 或几个文件路径：mnemo sessions review <sha|文件…>")
				return nil
			}
			for _, p := range paths {
				rows, err := work.Trail(db, p, 3)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "## %s\n", p)
				if len(rows) == 0 {
					fmt.Fprintln(out, "  没有会话碰过它")
					continue
				}
				for _, t := range rows {
					fmt.Fprintf(out, "  %s  %s  %s\n", shortID(t.SessionID), oneLine(t.Title, 50), dateTextOrDash(t.LastTS))
				}
			}
			return reviewNotes(db, out, project, paths, "")
		},
	}
	c.Flags().StringSliceVar(&files, "files", nil, "文件列表（与位置参数等价，便于脚本）")
	c.Flags().StringVar(&project, "project", "", "只看这个项目的笔记")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// reviewNotes 打印与这些文件相关的已定笔记（没有文件过滤时只按项目取最近的）。
// sessionID 非空时只取"这个会话上落定的笔记"（commit 形态）—— 否则会把最近 8 条
// 与本提交无关的笔记全倒出来（实测第一版就是这样，噪声多于信号）。
func reviewNotes(db *store.DB, out interface {
	Write(p []byte) (int, error)
}, project string, paths []string, sessionID string) error {
	notes, err := db.ListNotes(project, "", "accepted", 200)
	if err != nil {
		return err
	}
	var picked []store.Note
	for _, n := range notes {
		if sessionID != "" && n.SourceSession != sessionID {
			continue
		}
		if len(paths) == 0 {
			picked = append(picked, n)
			if len(picked) >= 8 {
				break
			}
			continue
		}
		for _, p := range paths {
			base := p
			if i := strings.LastIndexAny(base, `/\`); i >= 0 && i+1 < len(base) {
				base = base[i+1:]
			}
			if strings.Contains(n.Text, p) || strings.Contains(n.Text, base) {
				picked = append(picked, n)
				break
			}
		}
		if len(picked) >= 8 {
			break
		}
	}
	if len(picked) == 0 {
		if sessionID != "" {
			fmt.Fprintf(out, "\n## 已定的（别再翻案）\n  这个会话上没有落定的笔记\n")
		}
		return nil
	}
	fmt.Fprintf(out, "\n## 已定的（别再翻案）\n")
	for _, n := range picked {
		fmt.Fprintf(out, "  · [note:%d] %s\n", n.ID, oneLine(n.Text, 160))
	}
	return nil
}

// looksLikeSHA 7~40 位十六进制（git 短/长 sha）。
func looksLikeSHA(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

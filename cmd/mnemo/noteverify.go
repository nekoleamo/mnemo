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
	var jsonOut, recheck, listSoft, batch, apply bool
	c := &cobra.Command{
		Use:   "verify",
		Short: "核验 accepted 笔迹还对不对得上现实（来源会话/路径），列出可疑清单",
		Long: `只读体检：不改库、不调模型。

  mnemo note verify                 # 人读的清单
  mnemo note verify --json          # 脚本/GUI 用
  mnemo note verify --limit 500     # 只看最近 500 条 accepted/provisional（默认 200）

两类机械可判的问题：

  orphan          来源会话不存在了（forget 软删/硬删，或从没索引成功）→ 结论无从核对
  stale-path      结论里写的文件路径在项目目录下已经不存在 → 这条结论的前提变了
  unverified      没核验过（没引文 / --force 接受 / v18 之前写的）
  quote-mismatch  引文在来源会话里找不到了 → 结论可能从别处抽歪，或来源被改过

--recheck 会把"引文逐字命中"的那些标成已核验（写 verified_at），其余照旧留清单里。

判不了的（"这个决定还成立吗"）不进这张表：那是 ` + "`mnemo note review`" + ` 的抽样问题，不是机器能判的。
退出码：0 = 没有可疑项；1 = 有（方便脚本/CI 用）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			// P4 批量入口：--batch 用 MNEMO_BATCH_LIMIT 限制条数；--recheck --batch 默认 dry-run（--apply 才写）。
			// 显式 --limit 不能绕过 MNEMO_BATCH_LIMIT（batchLimitFor 越界直接报错）。
			if batch {
				if limit, err = batchLimitFor(limit, cmd.Flags().Changed("limit")); err != nil {
					return err
				}
			}
			// 非 --batch 的 --limit < 1 也不能静默回落默认条数（否则 JSON 的 checked_limit 与实际扫描不符）
			if limit < 1 {
				return fmt.Errorf("--limit 必须 >= 1，拿到 %d", limit)
			}
			if recheck && batch && !apply {
				if jsonOut {
					return json.NewEncoder(out).Encode(map[string]any{
						"dry_run": true, "recheck": true, "checked_limit": limit,
					})
				}
				fmt.Fprintf(out, "批量预演：将重跑引文核验（上限 %d 条，dry-run，未写库）；确认后加 --apply\n", limit)
				return nil
			}
			rechecked := 0
			if recheck {
				// 只把"引文对得上"的标成已核验：不改正文、不改状态 —— 核验是记一笔，不是篡改结论。
				n, _, err := db.RecheckQuotes(limit)
				if err != nil {
					return err
				}
				rechecked = n
				if !jsonOut {
					fmt.Fprintf(out, "已核验 %d 条（引文在来源会话里逐字命中）；引文对不上的仍然留在清单里\n", n)
				}
				if n > 0 && !jsonOut {
					return nil // 只核验不列清单：没有新可疑项时不必再刷一遍
				}
			}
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
				// JSON 保持全量（GUI 自己分档）；issues 必须是 [] 而不是 null（空结果也是合法 JSON 文档）
				if issues == nil {
					issues = []store.NoteIssue{}
				}
				payload := map[string]any{"checked_limit": limit, "issues": issues, "n": len(issues)}
				if recheck {
					payload["rechecked"] = rechecked
				}
				if err := json.NewEncoder(out).Encode(payload); err != nil {
					return err
				}
				hard, _ := splitIssues(issues)
				if len(hard) > 0 {
					return errStatus{len(hard)}
				}
				return nil
			}
			hard, soft := splitIssues(issues)
			switch {
			case len(hard) == 0 && len(soft) == 0:
				fmt.Fprintf(out, "✓ 没有发现可疑结论（最近 %d 条 accepted/provisional）\n", limit)
			case len(hard) == 0:
				fmt.Fprintf(out, "✓ 没有对不上现实的结论（最近 %d 条里）\n", limit)
			default:
				fmt.Fprintf(out, "⚠ %d 条结论对不上现实（最近 %d 条里）：\n\n", len(hard), limit)
				for _, it := range hard {
					fmt.Fprintf(out, "  #%d [%s] %s · %s\n", it.NoteID, it.Code, it.Project, it.Kind)
					fmt.Fprintf(out, "      %s\n", oneLine(it.Text, 160))
					fmt.Fprintf(out, "      → %s\n", it.Detail)
					fmt.Fprintf(out, "      %s\n\n", it.Action)
				}
				fmt.Fprintln(out, "修完再跑一次；这些结论在修之前仍然会参与召回（它现在还是 accepted）。")
			}
			if !jsonOut && len(soft) > 0 {
				// 没核验过是"提示级"：v18 之前写的笔记全是这一类，全列出来会把真正的问题淹掉。
				fmt.Fprintf(out, "· 另有 %d 条没核验过（没有引文 / --force 接受）：mnemo note verify --unverified 列出，--recheck 能核的会标成已核验\n", len(soft))
				if listSoft {
					for _, it := range soft {
						fmt.Fprintf(out, "  #%d %s · %s\n", it.NoteID, it.Project, it.Kind)
						fmt.Fprintf(out, "      %s\n", oneLine(it.Text, 120))
						fmt.Fprintf(out, "      %s\n", it.Action)
					}
				}
			}
			// 退出码只看"对不上现实"那一档：否则 v18 之前的库永远 exit 1，脚本没法用。
			if len(hard) > 0 {
				return errStatus{len(hard)}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&root, "root", "", "路径类结论按哪个目录解析（默认当前目录；跨机结论还会对文档层索引查一次）")
	c.Flags().IntVar(&limit, "limit", 200, "只看最近多少条 accepted/provisional")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出（给 GUI / 脚本）")
	c.Flags().BoolVar(&listSoft, "unverified", false, "列出没核验过的笔记（提示级，不影响退出码）")
	c.Flags().BoolVar(&recheck, "recheck", false, "重跑引文核验并把通过的标成已核验（写 verified_at；不改正文与状态）")
	c.Flags().BoolVar(&batch, "batch", false, "批量模式：条数受 MNEMO_BATCH_LIMIT 限制；--recheck --batch 默认 dry-run（加 --apply 才写）")
	c.Flags().BoolVar(&apply, "apply", false, "配合 --batch --recheck 真的写 verified_at（默认只预演）")
	return c
}

// splitIssues 把清单分成"要人处理"与"提示级（没核验过）"两档。
func splitIssues(issues []store.NoteIssue) (hard, soft []store.NoteIssue) {
	for _, it := range issues {
		if it.Hard() {
			hard = append(hard, it)
		} else {
			soft = append(soft, it)
		}
	}
	return hard, soft
}

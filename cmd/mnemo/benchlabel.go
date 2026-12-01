package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// benchLabelCmd 给已摘出分母的 `label_issue` 条目补上 **reason**。
//
// 为什么必须补（2026-12-01，D4 工程债第一条）：needles/paraphrase/xling 三套集一共 328 条
// `label_issue: true`，**没有一条写着当初为什么标**。这件事的代价不是"文档不好看"，而是：
//   - 分不清"真值确实脏了"和"某次调参为了让数字好看而偷偷摘掉"——两者在文件里长得一模一样；
//   - 分母（needles 950→684、paraphrase 60→28、xling 69→39）从此没人能复核。
//
// 做法：**用现在库里的数据重新判一次**，按判据分类写回 `label_reason`
// （`dup:8` / `gone` / `noquery` / `contam` / `pseudo` / `stale`）。其中 `stale` 才是
// 真正要人看一眼的那一类：**复检完全通过**，说明当初的标记理由已经无法复现。
//
// 它不改分母、不改任何评测结果，只写 `label_reason` 一个字段（写前备份 .bak）。
func benchLabelCmd() *cobra.Command {
	var dbPath, setPath, excludeFile string
	var apply bool
	c := &cobra.Command{
		Use:   "label",
		Short: "给 label_issue 条目补 reason（复检现库后分类写回，不改分母）",
		Long: `读评测集里所有 label_issue 条目，用**当前库**重新判一次，把理由写进 label_reason。

分类（前缀可直接 group）：
  gone          真值会话已不在库里（删库/重建/改 id）
  noquery       真值会话里已经找不到这条查询的原文
  contam        复述/负例类（para*/en*/nohit）却仍出现在会话里 → 永久污染
  dup:N         真值不唯一：出现在 N 个会话里（排除出题会话后）
  pseudo        真值是笔记/页/文档（不按会话唯一性判定）
  stale         复检完全通过 —— 当初的标记理由已不可复现，**建议人工复核**

默认只报告分布；加 --apply 才写回文件（先备份 .bak）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cases, err := readNeedles(setPath)
			if err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			excludes := evalExcludes(excludeFile)

			out := cmd.OutOrStdout()
			dist := map[string]int{}
			missing, filled, stale := 0, 0, 0
			var staleQ []string
			for i := range cases {
				g := &cases[i]
				if !g.LabelIssue {
					continue
				}
				if g.LabelReason == "" {
					missing++
				}
				reason := deriveLabelReason(db, *g, excludes)
				dist[reasonClass(reason)]++
				if reasonClass(reason) == "stale" {
					stale++
					if len(staleQ) < 10 {
						staleQ = append(staleQ, g.Q)
					}
				}
				if g.LabelReason == "" {
					g.LabelReason = reason
					filled++
				}
			}
			fmt.Fprintf(out, "%s：label_issue %d 条（其中缺 reason %d 条）\n", setPath, countLabelIssue(cases), missing)
			keys := make([]string, 0, len(dist))
			for k := range dist {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(a, b int) bool { return dist[keys[a]] > dist[keys[b]] })
			fmt.Fprintln(out, "复检分类：")
			for _, k := range keys {
				fmt.Fprintf(out, "  %-8s %d 条\n", k, dist[k])
			}
			if stale > 0 {
				fmt.Fprintf(out, "\n⚠ %d 条复检完全通过（当初的标记理由已不可复现）——复核后再决定要不要摘掉 label_issue：\n", stale)
				for _, q := range staleQ {
					fmt.Fprintf(out, "  · %s\n", truncRunes(q, 70))
				}
			}
			if !apply {
				if filled > 0 {
					fmt.Fprintf(out, "\n（dry-run：加 --apply 写回 %d 条 label_reason，写前会备份 .bak）\n", filled)
				}
				return nil
			}
			if filled == 0 {
				fmt.Fprintln(out, "所有 label_issue 都已有 reason，无需写回")
				return nil
			}
			if err := writeNeedles(setPath, cases); err != nil {
				return err
			}
			fmt.Fprintf(out, "已写回 %d 条 label_reason（写前备份见同目录 .bak*）\n", filled)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&setPath, "set", "bench/golden/needles-950.jsonl", "评测集")
	c.Flags().StringVar(&excludeFile, "exclude-sessions", "bench/golden/exclude-sessions.txt", "出题会话排除表（数会话数时排除）")
	c.Flags().BoolVar(&apply, "apply", false, "写回文件（默认只报告）")
	return c
}

// labelIssueMissingReason 有多少条 label_issue 没写 reason（`bench verify` 用）。
func labelIssueMissingReason(cases []needle) int {
	n := 0
	for _, g := range cases {
		if g.LabelIssue && g.LabelReason == "" {
			n++
		}
	}
	return n
}

func countLabelIssue(cases []needle) int {
	n := 0
	for _, g := range cases {
		if g.LabelIssue {
			n++
		}
	}
	return n
}

// reasonClass 取分类前缀（`dup:8` → `dup`）。
func reasonClass(reason string) string {
	if i := strings.IndexAny(reason, ": "); i > 0 {
		return reason[:i]
	}
	return reason
}

// deriveLabelReason 用**当前库**重新判一次这条查询当初为什么被摘出分母。
//
// 判据顺序有意从"硬事实"到"软结论"：会话没了 > 查询原文没了 > 永久污染 > 不唯一 > 复检通过。
// 这样 `stale`（复检通过）就是唯一可疑的一类 —— 它意味着文件里的标记与库里的现实已经脱节。
func deriveLabelReason(db *store.DB, g needle, excludes []string) string {
	q := strings.ToLower(strings.TrimSpace(g.Q))
	if q == "" {
		return "unknown: 查询为空"
	}
	truth := g.truths()
	// 负例（nohit）本来就没有真值会话：判据是"一条都不该命中"，不是唯一性。
	if len(truth) == 0 {
		if strings.Contains(g.Kind, "nohit") {
			n, err := countSessionsWith(db, q, excludes)
			if err != nil {
				return "unknown: 查库失败"
			}
			if n > 0 {
				return fmt.Sprintf("contam: 负例应 0 命中，实际出现在 %d 个会话里（永久污染）", n)
			}
			return "stale: 复检通过（负例仍然 0 命中）——当初的标记理由已不可复现"
		}
		return "unknown: 没有真值会话"
	}
	if isPseudoSession(truth[0]) {
		return "pseudo: 真值不是会话（笔记/页/文档），不按会话唯一性判定"
	}

	// ① 真值会话还在不在
	present := 0
	for _, sid := range truth {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?1`, sid).Scan(&n); err != nil {
			return "unknown: 查库失败"
		}
		if n > 0 {
			present++
		}
	}
	if present == 0 {
		return "gone: 真值会话已不在库里（删库/重建/改 id）"
	}

	// ② 真值会话里还提不提这条查询的原文
	hitTruth := 0
	for _, sid := range truth {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ?1 AND instr(text_norm, ?2) > 0`,
			sid, q).Scan(&n); err != nil {
			return "unknown: 查库失败"
		}
		if n > 0 {
			hitTruth++
		}
	}
	if hitTruth == 0 {
		return "noquery: 真值会话里已经找不到这条查询的原文"
	}

	// ③ 数"这条查询出现在几个会话里"（与 bench verify 同一口径：排除出题会话）
	n, err := countSessionsWith(db, q, excludes)
	if err != nil {
		return "unknown: 查库失败"
	}

	wantZero := strings.Contains(g.Kind, "nohit") ||
		strings.HasPrefix(g.Kind, "para") || strings.HasPrefix(g.Kind, "en")
	if wantZero && n > 0 {
		return fmt.Sprintf("contam: %s 类应 0 命中，实际出现在 %d 个会话里（永久污染）", g.Kind, n)
	}
	if !wantZero && n != 1 {
		return fmt.Sprintf("dup:%d 真值不唯一：出现在 %d 个会话里（合法命中会被算成漏召回）", n, n)
	}
	return fmt.Sprintf("stale: 复检通过（出现在 %d 个会话里、真值会议里也有原文）——当初的标记理由已不可复现", n)
}

// countSessionsWith 这条查询原文出现在几个会话里（排除出题会话，与 bench verify 同口径）。
func countSessionsWith(db *store.DB, q string, excludes []string) (int, error) {
	rows, err := db.R().Query(`SELECT DISTINCT session_id FROM events WHERE instr(text_norm, ?1) > 0`, q)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return 0, err
		}
		if !excludedSession(sid, excludes) {
			n++
		}
	}
	return n, rows.Err()
}

// writeNeedles 整集写回（先备份 .bak）—— 评测集是唯一的真值来源，写坏了没法恢复。
func writeNeedles(path string, cases []needle) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	bak := path + ".bak"
	// 已有 .bak 就别覆盖：那是上一次"标记 label_issue"的原始集，覆盖了就没法回头对账。
	if _, err := os.Stat(bak); err == nil {
		bak = path + ".bak-" + time.Now().Format("20060102-150405")
	}
	if err := os.WriteFile(bak, raw, 0o644); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for _, g := range cases {
		if err := enc.Encode(g); err != nil {
			return err
		}
	}
	return w.Flush()
}

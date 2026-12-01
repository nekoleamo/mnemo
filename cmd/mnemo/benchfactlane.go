package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// benchFactlaneCmd 事实路（R1）的判据。
//
// 为什么不能直接用 `bench inject` 的"事实命中"：那是 **expect_facts 子串判定**，
// 而 facts 是模型抽取的改写句 —— 两者字面重合实测 **0%**（§136/§138）。用它看这条路，
// 只会看到恒等于 0 的"没有提升"，和"没生效"无法区分。
//
// 所以这里换成交警级判据：**注入命中的结论，来源会话是不是真值会话**。
// 它回答的是"这条路有没有把答案所在那次的结论捞出来"，而不是"字面像不像"。
func benchFactlaneCmd() *cobra.Command {
	var dbPath, setPath, excludeFile string
	var limit, snippet int
	var mode string
	c := &cobra.Command{
		Use:   "factlane",
		Short: "事实路判据：注入命中的结论是否来自真值会话（R1 唯一的度量）",
		Long: `跑一遍召回，检查"结论（fact）命中"的来源会话与真值是否一致。

为什么要这个命令：facts 是模型改写句，与评测集的 expect_facts 字面重合 **0%**，
` + "`bench inject`" + ` 的"事实命中"对它永远是 0 —— 分不清"没生效"和"没提升"。

  MNEMO_PRIOR_FACT=0.5 mnemo bench factlane --set bench/golden/en-facts-v2.jsonl
  MNEMO_PRIOR_FACT=0   mnemo bench factlane --set bench/golden/en-facts-v2.jsonl   # 基线

输出：结论来自真值会话 N / 会话命中 M / 结论字面含 expect_facts K（仅作对照）。`,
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
			rc := retrieve.New(db)
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			excl := evalExcludes(excludeFile)
			var n, hitSess, factTruth, factText, factAny int
			var misses []string
			for _, nd := range cases {
				if nd.LabelIssue {
					continue
				}
				truths := nd.truths()
				if len(truths) == 0 {
					continue
				}
				truth := map[string]bool{}
				for _, t := range truths {
					truth[t] = true
				}
				hits, _, err := rc.Recall(ctx, nd.Q, retrieve.Options{
					Limit: limit, Snippet: snippet, Mode: mode, Exclude: excl,
				})
				if err != nil {
					return fmt.Errorf("%s: %w", nd.Q, err)
				}
				n++
				sessHit := false
				var factIDs []int64
				for _, h := range hits {
					if strings.HasPrefix(h.SessionID, "fact:") {
						var id int64
						if _, err := fmt.Sscanf(strings.TrimPrefix(h.SessionID, "fact:"), "%d", &id); err == nil && id > 0 {
							factIDs = append(factIDs, id)
						}
						continue
					}
					if truth[h.SessionID] {
						sessHit = true
					}
				}
				if sessHit {
					hitSess++
				}
				fromTruth := false
				if len(factIDs) > 0 {
					factAny++
					facts, err := db.FactsByIDs(factIDs)
					if err != nil {
						return err
					}
					for _, f := range facts {
						if truth[f.SessionID] {
							fromTruth = true
						}
						for _, want := range nd.Facts {
							if want != "" && strings.Contains(f.Claim, want) {
								factText++
								break
							}
						}
					}
				}
				if fromTruth {
					factTruth++
				} else if len(misses) < 6 {
					misses = append(misses, fmt.Sprintf("%-46s 真值 %s", truncRunes(nd.Q, 44), shortID(truths[0])))
				}
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "%s：%d 条（mode=%s, limit=%d）\n", setPath, n, mode, limit)
			fmt.Fprintf(out, "  会话命中        %d/%d\n", hitSess, n)
			fmt.Fprintf(out, "  结论命中（出现）%d/%d\n", factAny, n)
			fmt.Fprintf(out, "  结论来自真值会话 %d/%d   ← 这条是 R1 的判据\n", factTruth, n)
			fmt.Fprintf(out, "  结论字面含 expect_facts %d（对照：改写句，正常为 0）\n", factText)
			if len(misses) > 0 {
				fmt.Fprintln(out, "  结论没落在真值上的样例：")
				sort.Strings(misses)
				for _, m := range misses {
					fmt.Fprintln(out, "    "+m)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&setPath, "set", "bench/golden/en-facts-v2.jsonl", "评测集（需 expect_session/expect_sessions）")
	c.Flags().StringVar(&excludeFile, "exclude-sessions", "bench/golden/exclude-sessions.txt", "出题会话排除表")
	c.Flags().IntVar(&limit, "limit", 8, "每次召回取几条候选")
	c.Flags().IntVar(&snippet, "snippet", 240, "切片字节数")
	c.Flags().StringVar(&mode, "mode", "inject", "用哪个 mode 召回")
	return c
}

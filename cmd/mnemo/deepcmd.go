package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/deep"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// deepCmd 深挖重排的运维面（第二屏命令：人不常敲，但排障与预计算要用）。
//
// 只做一件事：把**被反复问的查询**离线深挖一遍并存进缓存。
// 运行时（`recall --deep` / MCP `deep:true`）只读缓存，未命中才真跑。
func deepCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "deep",
		Short: "深挖重排：离线预计算高频查询的排名（缓存命中省一次模型往返）",
	}
	c.AddCommand(deepCacheCmd())
	return c
}

func deepCacheCmd() *cobra.Command {
	var dbPath string
	var minHits, limit, days, pruneDays int
	var dry, list, showQ bool
	c := &cobra.Command{
		Use:   "cache",
		Short: "把 query_log 里被反复问的查询离线深挖一遍，结果进 deep_cache",
		Long: `从 query_log 聚合出被反复问的查询，逐条跑 listwise 重排并存进 deep_cache。

为什么值得做：deep 实测 16 s/查询（docs/bench-tuning.md §43），而同一批查询会被反复问。
命中缓存时「recall --deep」与 MCP 的「deep:true」不再发模型请求 —— 交互里那 16 s 直接消失。

三道挡板（都为了不白烧模型）：
  · 形状门（rank.SkipDeep）：精确标识符 / 代码行查询不深挖（title-only listwise 在这类上是减分）；
  · 已有缓存（同查询 + 同候选集）跳过；
  · --dry 只列出"会深挖哪些"。

⚠️ 不挂进 maintain：这条会连续调模型（一条 ≈16 s），
挂上等于"用户在用就在花钱"，与 pro 档能力默认关的纪律冲突。手动或自己的 crontab 跑。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			if list {
				n, lastAt, err := db.DeepCacheStats()
				if err != nil {
					return err
				}
				if n == 0 {
					fmt.Fprintln(out, "deep_cache 是空的（mnemo deep cache 预计算一次）")
					return nil
				}
				fmt.Fprintf(out, "deep_cache %d 条 · 最近构建 %s\n", n, agoText(lastAt))
				return nil
			}
			if pruneDays > 0 {
				cutoff := time.Now().AddDate(0, 0, -pruneDays).UnixMilli()
				rm, err := db.PruneDeepCache(cutoff)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "已删 %d 条超过 %d 天的缓存\n", rm, pruneDays)
				return nil
			}

			since := time.Now().AddDate(0, 0, -days).UnixMilli()
			freqs, err := db.FrequentQueries(minHits, limit, since)
			if err != nil {
				return err
			}
			if len(freqs) == 0 {
				fmt.Fprintf(out, "最近 %d 天没有出现 ≥%d 次的查询（不用预计算）\n", days, minHits)
				return nil
			}

			if dry {
				fmt.Fprintf(out, "会深挖 %d 条（%d 天内出现 ≥%d 次）：\n", len(freqs), days, minHits)
				for _, f := range freqs {
					// 默认**不打印查询原文**：query_log 里躺着的就是用户真问过的话，
					// 而其中很可能有评测集的题面（打印进会话 = 永久污染，bench-tuning §80/§89.5）。
					// 要看原文得显式 --show-q，并在看完后把该会话加进 exclude-sessions.txt。
					q := "#" + deep.QHash(f.Q)[:6]
					if showQ {
						q = oneLine(f.Q, 40)
					}
					fmt.Fprintf(out, "  %2d 次  上次命中 %d 条  %s\n", f.N, f.ResultN, q)
				}
				if !showQ {
					fmt.Fprintln(out, "（用的是查询 hash；要看原文加 --show-q，看完记得把本会话加进 bench/golden/exclude-sessions.txt）")
				}
				return nil
			}

			tmpl, err := deep.Ready(db)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			rc := retrieve.New(db)
			var built, cached, gated, failed int
			for i, f := range freqs {
				hits, _, err := rc.Recall(ctx, f.Q, retrieve.Options{Limit: 20})
				if err != nil {
					failed++
					continue
				}
				if skip, why := deep.Gate(f.Q, hits); skip {
					gated++
					fmt.Fprintf(out, "[%d/%d] 跳过：%s\n", i+1, len(freqs), why)
					continue
				}
				if _, _, ok := deep.CacheGet(db, f.Q, hits); ok {
					cached++
					fmt.Fprintf(out, "[%d/%d] 已有缓存\n", i+1, len(freqs))
					continue
				}
				ranked, note := deep.Rerank(ctx, tmpl, f.Q, hits, 5*time.Minute)
				if strings.HasPrefix(note, "深挖重排跳过") {
					failed++
					fmt.Fprintf(out, "[%d/%d] %s\n", i+1, len(freqs), note)
					continue
				}
				deep.CachePut(db, f.Q, hits, ranked, tmpl)
				built++
				fmt.Fprintf(out, "[%d/%d] %s\n", i+1, len(freqs), note)
			}
			n, _, _ := db.DeepCacheStats()
			fmt.Fprintf(out, "完成：新建 %d · 已有 %d · 挡板跳过 %d · 失败 %d · 缓存共 %d 条\n",
				built, cached, gated, failed, n)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.IntVar(&minHits, "min-hits", 3, "只处理出现次数 ≥N 的查询")
	f.IntVar(&limit, "limit", 20, "本轮最多处理几条（每条 ≈16 s）")
	f.IntVar(&days, "days", 30, "只统计最近 N 天的 query_log")
	f.BoolVar(&dry, "dry", false, "只列出会深挖哪些查询")
	f.BoolVar(&showQ, "show-q", false, "（--dry）连查询原文一起打印 —— ⚠️ 可能是评测题面，打印后会污染该会话")
	f.BoolVar(&list, "ls", false, "看缓存现状（条数与最近构建时间）")
	f.IntVar(&pruneDays, "prune-days", 0, "删掉超过 N 天的缓存（0 = 不清）")
	return c
}

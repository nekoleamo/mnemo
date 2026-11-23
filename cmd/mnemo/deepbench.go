package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/deep"
	"github.com/nekoleamo/mnemo/internal/rank"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// benchDeepCmd 量"深挖重排"在**当前语料**上的收益（docs/bench-tuning.md §43 的口径）。
//
// 为什么必须能一条命令跑出来：§43 的 18→45 是**当时**那套语料/配置下的数，开源后
// 换域、语料长了两百个会话，这个杠杆还剩多少没人知道。能力可以被环境推翻，
// 所以先给一把可复现的尺子，再决定 `--deep` 值不值得开。
//
// 与 `bench eval` 的区别：eval 只跑召回（ms 级）；deep 要调模型（16 s/查询），
// 所以它**一次把所有题的候选塞进一个批处理**（免费通道的启动开销比推理还大），
// 并且默认只跑前 20 题（--limit 0 = 全跑）。
func benchDeepCmd() *cobra.Command {
	var (
		dbPath, setPath, outPath string
		cand, limit              int
		timeout                  time.Duration
		quiet, noGate            bool
	)
	c := &cobra.Command{
		Use:   "deep",
		Short: "量 listwise 重排的收益：候选召回 → 模型排序 → hit@k 前后对比",
		Long: `把评测集的每题候选（默认 20 条）交给 llm_cmd 做 listwise 排序，报重排前后的 hit@1/3/8。

前提与 --deep 完全一致：pro 档 + 能力 deep-rerank 开启 + 配了 llm_cmd。
答案不对时先看 --out 写的候选快照 —— 那是"模型看到的原文"。

  MNEMO_DEEP=1 mnemo bench deep --set bench/golden/paraphrase-60.jsonl --limit 60`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			set, err := readNeedles(setPath)
			if err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			tmpl, err := deep.Ready(db)
			if err != nil {
				return err
			}
			rc := retrieve.New(db)
			out := cmd.OutOrStdout()

			var items []deepItem
			for _, nd := range set {
				if nd.Expect == "" || nd.LabelIssue {
					continue
				}
				// NoLog：评测查询不进 query_log（否则零命中分析里全是评测集）
				hits, _, err := rc.Recall(context.Background(), nd.Q, retrieve.Options{Limit: cand, Snippet: 160, NoLog: true})
				if err != nil {
					return err
				}
				it := deepItem{q: nd.Q, expect: nd.Expect}
				for _, h := range hits {
					it.cands = append(it.cands, rank.Cand{SID: h.SessionID, Title: h.Title})
					it.sids = append(it.sids, h.SessionID)
				}
				items = append(items, it)
				if limit > 0 && len(items) >= limit {
					break
				}
			}
			if len(items) == 0 {
				return fmt.Errorf("评测集里没有带真值的条目")
			}

			base := scoreOf(items, nil)
			fmt.Fprintf(out, "候选 %d 条/题 · %d 题 · 基线 hit@1/3/8 = %d/%d/%d\n",
				cand, len(items), base[0], base[1], base[2])

			// 挡板（默认开）：shape / 代码行 / 不像人话 三类查询不送模型 —— 实测这些查询上 listwise 反而掉分
			// （docs/bench-tuning.md §55.5）。--no-gate 用来看"没有挡板时"的老口径。
			var payloads []string
			batchToItem := make([]int, 0, len(items))
			skipped := 0
			for i, it := range items {
				if !noGate {
					// 这里只用量查询的形状挡板（bench 的候选来自 rank.Cand，没有 retrieve.Hit）
					if skip, _ := rank.SkipDeep(it.q); skip {
						skipped++
						continue
					}
				}
				payloads = append(payloads, rank.Prompt(it.q, it.cands))
				batchToItem = append(batchToItem, i)
			}
			if skipped > 0 {
				fmt.Fprintf(out, "挡板跳过 %d 题（精确标识符型，不送模型；候选顺序保持原样）\n", skipped)
			}
			if len(payloads) == 0 {
				fmt.Fprintln(out, "全部被挡板跳过 → 结果与基线相同")
				return nil
			}
			fmt.Fprintf(out, "跑批处理（%d 条 payload，超时 %s）…\n", len(payloads), timeout)
			t0 := time.Now()
			raws, err := deep.RunLLMBatch(cmd.Context(), tmpl, payloads, timeout)
			if err != nil {
				return err
			}
			elapsed := time.Since(t0)

			orders := make([][]int, len(items))
			for bi, raw := range raws {
				if bi >= len(batchToItem) {
					break
				}
				i := batchToItem[bi]
				orders[i] = rank.ParseOrder(raw, len(items[i].cands))
			}
			deep := scoreOf(items, orders)
			fmt.Fprintf(out, "深挖 hit@1/3/8 = %d/%d/%d（%s，≈%s/题；分母含被挡板跳过的 %d 题）\n",
				deep[0], deep[1], deep[2], elapsed.Round(time.Second),
				(elapsed / time.Duration(len(payloads))).Round(time.Millisecond*100), skipped)
			fmt.Fprintf(out, "差值 @1 %+d · @3 %+d · @8 %+d\n", deep[0]-base[0], deep[1]-base[1], deep[2]-base[2])

			rawByItem := make(map[int]string, len(batchToItem))
			channelFail := 0
			for bi, i := range batchToItem {
				if bi < len(raws) {
					rawByItem[i] = raws[bi]
				}
				if strings.TrimSpace(rawByItem[i]) == "" {
					channelFail++ // 通道没给结果（429/超时）→ 这题按原序降级，等于没重排
				}
			}
			if channelFail > 0 {
				fmt.Fprintf(out, "⚠ %d/%d 题通道没返回结果（按原序降级，不影响正负号判断但会稀释收益）\n",
					channelFail, len(payloads))
			}
			if outPath != "" {
				f, err := os.Create(outPath)
				if err != nil {
					return err
				}
				defer f.Close()
				enc := json.NewEncoder(f)
				for i, it := range items {
					row := map[string]any{
						"q": it.q, "expect": it.expect, "raw": strings.TrimSpace(rawByItem[i]),
						"order": orders[i],
					}
					var cs []map[string]string
					for j, c := range it.cands {
						cs = append(cs, map[string]string{"sid": c.SID, "title": c.Title,
							"rank": fmt.Sprint(j + 1)})
					}
					row["cands"] = cs
					if err := enc.Encode(row); err != nil {
						return err
					}
				}
				if !quiet {
					fmt.Fprintf(out, "候选快照 → %s\n", outPath)
				}
			}
			// 一题都没被模型给出编号 = 批处理通了但格式不对，这是最常见的"看起来跑了其实没用"
			empty := 0
			for i, o := range orders {
				if len(o) == 0 && rawByItem[i] != "" {
					empty++
				}
			}
			if empty > 0 {
				fmt.Fprintf(out, "⚠ %d/%d 题的输出解析不出编号（看 --out 里的 raw 字段）\n", empty, len(items))
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&setPath, "set", "bench/golden/paraphrase-60.jsonl", "带真值的评测集")
	f.IntVar(&cand, "candidates", 20, "每题取多少条候选（§43 实测 20 是甜点）")
	f.IntVar(&limit, "limit", 20, "最多跑几题（0=全跑；免费通道每题 ≈16 s，先跑 20 题看方向）")
	f.DurationVar(&timeout, "timeout", 30*time.Minute, "整批超时（不是单题）")
	f.StringVar(&outPath, "out", "", "把每题候选与模型原始输出写成 JSONL（排障用）")
	f.BoolVar(&quiet, "quiet", false, "少打印")
	f.BoolVar(&noGate, "no-gate", false, "关掉形状挡板：精确标识符型查询也送模型（消融用）")
	return c
}

// deepItem 一题的候选快照。
type deepItem struct {
	q      string
	expect string
	cands  []rank.Cand
	sids   []string // 与 cands 同序（重排后按 id 找回来）
}

// scoreOf 按「重排前 / 重排后」算 hit@1/3/8。orders 为 nil 时就是基线。
func scoreOf(items []deepItem, orders [][]int) [3]int {
	var hit [3]int
	ks := []int{1, 3, 8}
	for i, it := range items {
		cands := it.cands
		if orders != nil {
			cands = rank.Reorder(it.cands, orders[i])
		}
		for k, kk := range ks {
			if rank.Score(cands, it.expect, kk) {
				hit[k]++
			}
		}
	}
	return hit
}

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/titlefit"
)

// titlefitSet 一题的可打分候选（召回原序）。
type titlefitSet struct {
	q       string
	expect  string
	set     string
	pairs   []titlefit.Pair
	sids    []string
	weights []float64 // 非 nil = listwise 软标签（与 pairs 同序）
}

// benchTitlefitCmd F9 的最小实验：**只用（查询, 标题）两段文本**给候选打分，能走多远？
//
// 与 bench distill 的区别（docs/bench-tuning.md §50 的教训）：
//   - distill 的特征是"召回已经算出来的 19 维"（RRF 分、哪一路命中…），学出来的规则是
//     "trgm + 标题重叠 = 相关"，复述类候选这些特征全 0 → 训练集内有效、留出集崩；
//   - titlefit 的特征逐候选计算（3-gram 余弦/覆盖、标识符与数字共享、长度关系…），
//     它会学到"什么样的标题在回答这种查询"。
//
// 标签两条来源：真值（默认，零成本）与 listwise 软标签（--deep-labels，要跑 bench deep）。
// 判决口径与 distill 一致：**只看留出集**，训练集内的提升不算数。
func benchTitlefitCmd() *cobra.Command {
	var (
		dbPath, trainSets, testSets, deepLabels, outPath string
		cand, epochs                                     int
		lr, l2                                           float64
		asJSON                                           bool
	)
	c := &cobra.Command{
		Use:   "titlefit",
		Short: "只用（查询, 标题）训练打分器并报留出集收益（零模型、毫秒级）",
		Long: `把「查询 × 标题」的字面关系训成一个线性打分器，在**留出集**上报 hit@1/3/8 前后对比。

  mnemo bench titlefit --train bench/golden/needles-950.jsonl \
                       --test bench/golden/paraphrase-60.jsonl,bench/golden/xling-69.jsonl

  # 用 bench deep 产出的 listwise 排序当软标签（更强，但要通道时间）
  mnemo bench deep --set /tmp/sub.jsonl --limit 200 --out /tmp/deep200.jsonl
  mnemo bench titlefit --deep-labels /tmp/deep200.jsonl --test bench/golden/paraphrase-60.jsonl

判据（F9 已定死，不到就停）：paraphrase-60 的 hit@1 从 15 提到 ≥30，且 needles 掉 ≤5 条、xling 不掉。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rc := retrieve.New(db)
			out := cmd.OutOrStdout()

			build := func(paths []string) ([]titlefitSet, error) {
				var all []titlefitSet
				for _, p := range paths {
					set, err := readNeedles(p)
					if err != nil {
						return nil, err
					}
					for _, nd := range set {
						if nd.Expect == "" || nd.LabelIssue {
							continue
						}
						hits, _, err := rc.Recall(context.Background(), nd.Q,
							retrieve.Options{Limit: cand, Snippet: 96, NoLog: true})
						if err != nil {
							return nil, err
						}
						ts := titlefitSet{q: nd.Q, expect: nd.Expect, set: filepath.Base(p)}
						for _, h := range hits {
							ts.pairs = append(ts.pairs, titlefit.Pair{X: titlefit.Featurize(nd.Q, h.Title)})
							ts.sids = append(ts.sids, h.SessionID)
						}
						if len(ts.pairs) > 0 {
							all = append(all, ts)
						}
					}
				}
				return all, nil
			}

			mode := "真值"
			var train []titlefitSet
			if deepLabels != "" {
				mode = "listwise 软标签"
				train, err = loadDeepLabels(deepLabels)
			} else {
				train, err = build(splitList(trainSets))
			}
			if err != nil {
				return err
			}
			if len(train) < 20 {
				return fmt.Errorf("训练集有效查询只有 %d 条（<20 学不出东西）", len(train))
			}

			var samples []titlefit.Sample
			for _, q := range train {
				for i := range q.pairs {
					label := 0.0
					switch {
					case q.weights != nil:
						label = q.weights[i]
					case strings.HasPrefix(q.sids[i], q.expect):
						label = 1
					}
					samples = append(samples, titlefit.Sample{X: q.pairs[i].X, Label: label, Weight: 1})
				}
			}
			model := titlefit.Train(samples, titlefit.TrainOptions{Epochs: epochs, LR: lr, L2: l2})

			base, fitted := scoreTitlefit(train, model)
			if !asJSON {
				fmt.Fprintf(out, "标签来源：%s · 候选 %d 条/题 · 训练 %d 条查询\n", mode, cand, len(train))
				fmt.Fprintf(out, "训练集（只看拟合，不算数）：hit@1/3/8  %d/%d/%d → %d/%d/%d\n",
					base[0], base[1], base[2], fitted[0], fitted[1], fitted[2])
			}

			type holdRow struct {
				Set     string `json:"set"`
				N       int    `json:"n"`
				Base    [3]int `json:"base"`
				New     [3]int `json:"new"`
				Delta   [3]int `json:"delta"`
				Verdict string `json:"verdict"`
			}
			var rows []holdRow
			for _, p := range splitList(testSets) {
				qs, err := build([]string{p})
				if err != nil {
					return err
				}
				if len(qs) == 0 {
					continue
				}
				b, n := scoreTitlefit(qs, model)
				rows = append(rows, holdRow{
					Set: filepath.Base(p), N: len(qs), Base: b, New: n,
					Delta:   [3]int{n[0] - b[0], n[1] - b[1], n[2] - b[2]},
					Verdict: verdictOf(b, n),
				})
			}

			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"labels":  mode,
					"train":   map[string]any{"n": len(train), "base": base, "new": fitted},
					"holdout": rows,
					"weights": model.WeightTable(),
					"model":   model,
				})
			}
			fmt.Fprintln(out, "\n留出集（唯一判决口径）：")
			for _, r := range rows {
				fmt.Fprintf(out, "  %-18s n=%-4d hit@1/3/8  %d/%d/%d → %d/%d/%d  (%s)\n",
					r.Set, r.N, r.Base[0], r.Base[1], r.Base[2], r.New[0], r.New[1], r.New[2], r.Verdict)
			}
			fmt.Fprintln(out, "\n权重（标准化后；正 = 越大越相关）：")
			for _, w := range model.WeightTable() {
				fmt.Fprintf(out, "  %-13s %+0.4f\n", w.Name, w.Weight)
			}
			if outPath != "" {
				b, err := json.MarshalIndent(model, "", "  ")
				if err != nil {
					return err
				}
				if err := os.WriteFile(outPath, b, 0o644); err != nil {
					return err
				}
				fmt.Fprintf(out, "模型已写 %s\n", outPath)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&trainSets, "train", "bench/golden/needles-950.jsonl", "训练集（真值标签；逗号分隔）")
	f.StringVar(&testSets, "test", "bench/golden/paraphrase-60.jsonl,bench/golden/xling-69.jsonl,bench/golden/notes-20.jsonl",
		"留出集（逗号分隔）")
	f.StringVar(&deepLabels, "deep-labels", "", "用 bench deep 的 --out 快照当 listwise 软标签（给了就忽略 --train）")
	f.IntVar(&cand, "candidates", 20, "每查询取多少候选（与 --deep 同口径）")
	f.IntVar(&epochs, "epochs", 400, "SGD 轮数")
	f.Float64Var(&lr, "lr", 0.15, "学习率")
	f.Float64Var(&l2, "l2", 1e-3, "L2 正则")
	f.StringVar(&outPath, "out", "", "把模型写成 JSON")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

// scoreTitlefit 算 hit@1/3/8：召回原序（基线）vs 标题打分重排。
func scoreTitlefit(qs []titlefitSet, m *titlefit.Model) (base, re [3]int) {
	for _, q := range qs {
		ranked := make([]string, 0, len(q.sids))
		for _, i := range m.Rank(q.pairs) {
			ranked = append(ranked, q.sids[i])
		}
		for k, kk := range []int{1, 3, 8} {
			if hitSIDs(q.sids, q.expect, kk) {
				base[k]++
			}
			if hitSIDs(ranked, q.expect, kk) {
				re[k]++
			}
		}
	}
	return
}

func hitSIDs(sids []string, expect string, k int) bool {
	if k > len(sids) {
		k = len(sids)
	}
	for _, s := range sids[:k] {
		if strings.HasPrefix(s, expect) {
			return true
		}
	}
	return false
}

// deepRow bench deep --out 的一行（只取打分需要的字段）。
type deepRow struct {
	Q      string `json:"q"`
	Expect string `json:"expect"`
	Order  []int  `json:"order"`
	Cands  []struct {
		SID   string `json:"sid"`
		Title string `json:"title"`
	} `json:"cands"`
}

// loadDeepLabels 把 listwise 排序转成软标签：模型排第 1 → 1.0，末位 → 0。
//
// 为什么用"位置分"而不是"只把第一条当正例"：listwise 的信息量在**中间段**，
// 只标第一会把"模型认为谁更可能对"的顺序丢掉一半。
func loadDeepLabels(path string) ([]titlefitSet, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []titlefitSet
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 32<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r deepRow
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			continue
		}
		if len(r.Cands) == 0 || len(r.Order) == 0 {
			continue // 模型没给出排序的那题直接丢（不假装有标签）
		}
		ts := titlefitSet{q: r.Q, expect: r.Expect, weights: make([]float64, len(r.Cands))}
		for _, c := range r.Cands {
			ts.pairs = append(ts.pairs, titlefit.Pair{X: titlefit.Featurize(r.Q, c.Title)})
			ts.sids = append(ts.sids, c.SID)
		}
		n := len(r.Cands)
		for pos, idx := range r.Order {
			if idx < 0 || idx >= n {
				continue
			}
			if pos == 0 {
				ts.weights[idx] = 1
				continue
			}
			ts.weights[idx] = 1 - float64(pos)/float64(maxIntCmd(1, n-1))
		}
		out = append(out, ts)
	}
	return out, sc.Err()
}

// maxIntCmd 局部求最大（cmd 包里已有一个 maxInt，避免重名）。
func maxIntCmd(a, b int) int {
	if a > b {
		return a
	}
	return b
}

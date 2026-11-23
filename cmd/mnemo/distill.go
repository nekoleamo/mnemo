package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/ranker"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// benchDistillCmd 离线蒸馏：把"会话级判断"压成一个零模型的线性打分器。
//
// 它回答的问题很具体（docs/bench-tuning.md §50）：
//
//	`--deep` 用 16.5 s 把 paraphrase-60 的 hit@1 从 15 拉到 43。
//	如果只用**召回已经算出来的特征**（RRF 分、每路命中、标题重叠、命中数、近因…）
//	训一个线性重排，能拿回多少？能拿回多少就值多少毫秒。
//
// 训练信号是**评测集真值**（不是模型偏好）：真值更干净，也不需要几小时免费通道。
// 评测严格分训练集/留出集 —— 只在训练集变好的东西不许上线。
func benchDistillCmd() *cobra.Command {
	var (
		dbPath, trainSets, testSets, outPath string
		topK, epochs                         int
		cand, seed                           int
		lr, l2                               float64
		asJSON                               bool
	)
	c := &cobra.Command{
		Use:   "distill",
		Short: "训练线性重排器并报收益（训练集拟合 → 留出集验证，零模型、毫秒级）",
		Long: `把手调的 RRF + 先验换成学出来的线性打分，并**在留出集上**报前后对比。

特征只用召回已经算出来的东西（18 维，全在 internal/ranker.Names 里），
所以"变好"只可能来自重排，不可能来自"偷偷加了新通道"。

  mnemo bench distill --train bench/golden/needles-950.jsonl \
                      --test bench/golden/paraphrase-60.jsonl,bench/golden/xling-69.jsonl

输出：训练集/各留出集的 hit@1/3/8（重排前 vs 重排后）+ 权重表 + 是否值得写库。
留出集变差 → 明确写"不要上线"（过拟合）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rc := retrieve.New(db)
			vf := newVecFiller(db)
			out := cmd.OutOrStdout()
			if vf != nil && !asJSON {
				fmt.Fprintln(out, "向量可用：特征里会带 vec_cos（pro 档口径）")
			}

			build := func(paths []string) ([]distillQuery, error) {
				var all []distillQuery
				for _, p := range paths {
					set, err := readNeedles(p)
					if err != nil {
						return nil, err
					}
					for _, nd := range set {
						if nd.Expect == "" || nd.LabelIssue {
							continue
						}
						q, err := featurizeQuery(db, rc, vf, nd.Q, nil, cand)
						if err != nil {
							return nil, err
						}
						q.Set, q.Expect = filepath.Base(p), nd.Expect
						all = append(all, q)
					}
				}
				return all, nil
			}
			train, err := build(splitList(trainSets))
			if err != nil {
				return err
			}
			holds := append([]string{}, splitList(testSets)...)
			if len(train) < 20 {
				return fmt.Errorf("训练集有效查询只有 %d 条（<20 学不出东西）", len(train))
			}

			// 训练：每查询的候选 20 条里，真值那条标 1
			var samples []ranker.Sample
			for _, q := range train {
				for _, f := range q.Feats {
					label := 0
					if strings.HasPrefix(f.SessionID, q.Expect) {
						label = 1
					}
					samples = append(samples, ranker.Sample{X: f, Label: label})
				}
			}
			model := ranker.Train(samples, ranker.TrainOptions{Epochs: epochs, LR: lr, L2: l2})

			// 训练集自身的"拟合水平"（不是泛化）
			trBase, trNew := scoreQueries(train, model)
			if !asJSON {
				fmt.Fprintf(out, "训练集 %d 条（%s）：hit@1/3/8  %d/%d/%d → %d/%d/%d\n",
					len(train), filepath.Base(trainSets), trBase[0], trBase[1], trBase[2], trNew[0], trNew[1], trNew[2])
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
			for _, p := range holds {
				q, err := build([]string{p})
				if err != nil {
					return err
				}
				if len(q) == 0 {
					continue
				}
				b, n := scoreQueries(q, model)
				rows = append(rows, holdRow{
					Set: filepath.Base(p), N: len(q), Base: b, New: n,
					Delta:   [3]int{n[0] - b[0], n[1] - b[1], n[2] - b[2]},
					Verdict: verdictOf(b, n),
				})
			}

			sort.SliceStable(rows, func(a, b int) bool { return rows[a].Set < rows[b].Set })
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"train": map[string]any{"set": filepath.Base(trainSets), "n": len(train),
						"base": trBase, "new": trNew},
					"holdout": rows,
					"weights": weightTable(model),
					"model":   model,
				})
			}
			fmt.Fprintln(out, "\n留出集（唯一的判决口径）：")
			ok := true
			for _, r := range rows {
				fmt.Fprintf(out, "  %-18s n=%-4d hit@1/3/8  %d/%d/%d → %d/%d/%d  (%s)\n",
					r.Set, r.N, r.Base[0], r.Base[1], r.Base[2], r.New[0], r.New[1], r.New[2], r.Verdict)
				if strings.HasPrefix(r.Verdict, "变差") {
					ok = false
				}
			}
			fmt.Fprintln(out, "\n权重（标准化后；正 = 越大越相关）：")
			for _, w := range weightTable(model) {
				fmt.Fprintf(out, "  %-15s %+0.4f\n", w.Name, w.Weight)
			}
			if ok {
				fmt.Fprintln(out, "\n判决：留出集没有变差 —— 值得接线（`--rerank`，默认仍关）。")
			} else {
				fmt.Fprintln(out, "\n判决：留出集变差 → **不要上线**（过拟合；RRF+先验在这份语料上很难被打败）。")
			}
			if outPath != "" {
				b, err := json.MarshalIndent(model, "", "  ")
				if err != nil {
					return err
				}
				if err := os.WriteFile(outPath, b, 0o644); err != nil {
					return err
				}
				fmt.Fprintf(out, "模型已写 %s（mnemo bench distill --apply 可写库，见 docs）\n", outPath)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&trainSets, "train", "bench/golden/needles-950.jsonl", "训练集（逗号分隔）")
	f.StringVar(&testSets, "test", "bench/golden/paraphrase-60.jsonl,bench/golden/xling-69.jsonl,bench/golden/notes-20.jsonl",
		"留出集（逗号分隔）")
	f.IntVar(&cand, "candidates", 20, "每查询取多少候选（与 --deep 同口径）")
	f.IntVar(&topK, "top-k", 8, "报告 hit@k 的最大 k（只影响打印，内部算 1/3/8）")
	f.IntVar(&epochs, "epochs", 200, "SGD 轮数")
	f.Float64Var(&lr, "lr", 0.15, "学习率")
	f.Float64Var(&l2, "l2", 1e-3, "L2 正则")
	f.IntVar(&seed, "seed", 1, "保留参数（训练现在是确定性的）")
	f.StringVar(&outPath, "out", "", "把模型写成 JSON")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	_ = topK
	_ = seed
	return c
}

// distillQuery 一条带特征的查询（候选按召回原序）。
type distillQuery struct {
	Q      string
	Expect string
	Set    string
	Feats  []ranker.Feature
}

// vecFiller 给候选补"查询向量与我会话向量的余弦"（pro 档才有；取不到就整列留 0）。
//
// 为什么这个特征值得单独拉出来：其余 18 维全是**词面/结构**信号，而复述类查询恰恰没有
// 词面重叠 —— 一个只由词面特征训练的线性重排，在复述集上必然瞎（实测 §50）。
// 余弦是唯一能跨过"同义不同词"的特征，所以它决定了蒸馏在天花板上能走多远。
type vecFiller struct {
	client *vector.Client
	set    *store.VectorSet
	err    error
}

func newVecFiller(db *store.DB) *vecFiller {
	cfg := retrieve.ResolveEmbed(db)
	if cfg.URL == "" || cfg.Model == "" {
		return nil
	}
	if cfg.Remote() && cfg.Key == "" {
		return nil
	}
	set, model, err := db.LoadVectors(0)
	if err != nil || set == nil || set.N() == 0 {
		return nil
	}
	// 向量是按模型建的：模型不一致时余弦没有意义（宁可不用这一列）
	if model != "" && model != cfg.Model {
		return nil
	}
	if !cfg.Configured() {
		return nil
	}
	return &vecFiller{client: vector.New(cfg.URL, cfg.Model, 30*time.Second).WithKey(cfg.Key), set: set}
}

// fill 给一条查询的候选补 vec_cos。
func (v *vecFiller) fill(ctx context.Context, q string, feats []ranker.Feature) {
	if v == nil || len(feats) == 0 || v.err != nil {
		return
	}
	vecs, err := v.client.Embed(ctx, []string{q})
	if err != nil || len(vecs) == 0 {
		v.err = err
		return
	}
	scored := v.set.TopSessions(vecs[0], 0, 200)
	cos := make(map[string]float64, len(scored))
	for _, s := range scored {
		cos[s.ID] = s.Score
	}
	for i := range feats {
		feats[i].VecCos = cos[feats[i].SessionID]
	}
}

// featurizeQuery 召回一次并算出每条候选的特征。
func featurizeQuery(db *store.DB, rc *retrieve.Recaller, vf *vecFiller, q string, excl []string, cand int) (distillQuery, error) {
	o := retrieve.Options{Limit: cand, Snippet: 160, NoLog: true, Exclude: excl}
	hits, _, err := rc.Recall(context.Background(), q, o)
	if err != nil {
		return distillQuery{}, err
	}
	qTokens := tokensOf(q)
	now := time.Now().UnixMilli()
	out := distillQuery{Q: q}
	for _, h := range hits {
		f := ranker.Feature{
			SessionID:    h.SessionID,
			LogScore:     math.Log1p(h.Score * 1000),
			Fts:          ranker.HasLane(h.Lanes, "fts"),
			Cjk:          ranker.HasLane(h.Lanes, "cjk"),
			Trgm:         ranker.HasLane(h.Lanes, "trgm"),
			Cnt:          ranker.HasLane(h.Lanes, "cnt"),
			Note:         ranker.HasLane(h.Lanes, "note"),
			Synth:        ranker.HasLane(h.Lanes, "synth"),
			Vector:       ranker.HasLane(h.Lanes, "vector"),
			Page:         ranker.HasLane(h.Lanes, "page"),
			Card:         ranker.HasLane(h.Lanes, "card"),
			Doc:          ranker.HasLane(h.Lanes, "doc"),
			LogMatches:   math.Log1p(float64(h.Matches)),
			TitleOverlap: ranker.TitleOverlap(qTokens, tokensOf(h.Title)),
			LogTitleLen:  math.Log1p(float64(len([]rune(h.Title)))),
			Recency:      recencyOf(h.StartedAt, now),
		}
		if f.TitleOverlap > 0 {
			f.ProjectMatch = 1
		}
		out.Feats = append(out.Feats, f)
	}
	// 事件数与工具片段：一次查库补齐（20 条 → 一条 SQL）
	fillSessionStats(db, out.Feats)
	// 余弦（pro 档才有；失败一次就整轮不用这一列，不逐题重试）
	vf.fill(context.Background(), q, out.Feats)
	return out, nil
}

func recencyOf(ts, now int64) float64 {
	if ts <= 0 {
		return 0
	}
	days := float64(now-ts) / (24 * 3600 * 1000)
	if days < 0 {
		days = 0
	}
	return math.Exp(-days / 30) // 半衰期 ≈ 21 天
}

// tokensOf 与召回侧同一套切词（bigram + unicode61 再切）。
func tokensOf(s string) []string {
	n := store.Normalize(s)
	if n == "" {
		return nil
	}
	return strings.Fields(store.Bigrams(n))
}

// fillSessionStats 补"会话事件数 / 代表事件是否工具片段"两个特征。
func fillSessionStats(db *store.DB, feats []ranker.Feature) {
	if len(feats) == 0 {
		return
	}
	sids := make([]string, 0, len(feats))
	idx := map[string]int{}
	for i, f := range feats {
		sids = append(sids, f.SessionID)
		idx[f.SessionID] = i
	}
	q := `SELECT s.id, COUNT(e.id) FROM sessions s LEFT JOIN events e ON e.session_id = s.id
		WHERE s.id IN (` + placeholders(len(sids)) + `) GROUP BY s.id`
	args := make([]any, len(sids))
	for i, s := range sids {
		args[i] = s
	}
	rows, err := db.R().Query(q, args...)
	if err == nil {
		for rows.Next() {
			var sid string
			var n int64
			if err := rows.Scan(&sid, &n); err == nil {
				if i, ok := idx[sid]; ok {
					feats[i].LogEvents = math.Log1p(float64(n))
				}
			}
		}
		rows.Close()
	}
	q2 := `SELECT session_id, role, kind FROM events WHERE id IN (
		SELECT MAX(id) FROM events WHERE session_id IN (` + placeholders(len(sids)) + `) GROUP BY session_id)`
	rows2, err := db.R().Query(q2, args...)
	if err == nil {
		for rows2.Next() {
			var sid, role, kind string
			if err := rows2.Scan(&sid, &role, &kind); err == nil {
				if i, ok := idx[sid]; ok {
					if kind == "tool_call" || kind == "tool_result" || role == "tool" {
						feats[i].Toolish = 1
					}
				}
			}
		}
		rows2.Close()
	}
}

// scoreQueries 算 hit@1/3/8：先按召回原序（基线），再按模型重排。
func scoreQueries(qs []distillQuery, m *ranker.Model) (base, re [3]int) {
	for _, q := range qs {
		ranked := m.Rank(q.Feats)
		for k, kk := range []int{1, 3, 8} {
			if hitAt(q.Feats, q.Expect, kk) {
				base[k]++
			}
			if hitAt(ranked, q.Expect, kk) {
				re[k]++
			}
		}
	}
	return base, re
}

func hitAt(feats []ranker.Feature, expect string, k int) bool {
	if k > len(feats) {
		k = len(feats)
	}
	for _, f := range feats[:k] {
		if strings.HasPrefix(f.SessionID, expect) {
			return true
		}
	}
	return false
}

func verdictOf(base, re [3]int) string {
	switch {
	case re[0] > base[0] && re[2] >= base[2]:
		return "变好"
	case re[0] < base[0] || re[2] < base[2]:
		return "变差（不许上线）"
	default:
		return "持平"
	}
}

// weightRow 权重表（打印用）。
type weightRow struct {
	Name   string  `json:"name"`
	Weight float64 `json:"weight"`
}

func weightTable(m *ranker.Model) []weightRow {
	out := make([]weightRow, 0, len(ranker.Names))
	for i, n := range ranker.Names {
		var w float64
		if i < len(m.Weights) {
			w = m.Weights[i]
		}
		out = append(out, weightRow{Name: n, Weight: w})
	}
	sort.SliceStable(out, func(a, b int) bool { return math.Abs(out[a].Weight) > math.Abs(out[b].Weight) })
	return out
}

// splitList 逗号分隔 → 切片（去空）。
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// placeholders 生成 "?,?,?"。
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

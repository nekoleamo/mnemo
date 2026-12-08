package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/docs"
	"github.com/nekoleamo/mnemo/internal/store"
)

// docCase 文档评测集的一条：真值 = 目标文件（`docs.rel` 逐字一致）+ 一条校验短语。
//
// 为什么真值不是"行号"而是"文件 + 短语"：切段规则一调（A1 就在这里改），行号会整体漂移，
// 而"答案在哪份文件里"在这个阶段是稳定的。短语只给 `scripts/verify-doc-golden.py` 防真值漂移，
// **不参与排名** —— 否则就变成"顺手考了切段质量"，两个变量混在一起谁也说不清是谁的收益。
type docCase struct {
	Q      string `json:"q"`      // 人话问句
	Kind   string `json:"kind"`   // 释义 | 跨语言 | 定位 | 精确串
	Rel    string `json:"rel"`    // 真值文件（与 docs.rel 逐字一致）
	Phrase string `json:"phrase"` // 答案短语（verify 用）
	// Also 可接受的其它答案文件。
	//
	// 为什么需要它：同一个标识符常常在两三份文档里都讲得清楚（`MNEMO_PRIOR_DOC` 在
	// 环境变量表与外部文档层里各有一节）。硬选一个当唯一真值，就是在考"作者先写哪份文档"——
	// `queries.jsonl` 就是因为 30 条里 27 条真值不唯一而退场的，不能再踩一次。
	// 但也不能无限放宽（全部文档都算对 = 测试失去意义），所以只允许列**同等回答了同一个问题**的那几份。
	Also []string `json:"also,omitempty"`
}

// docAgg 一类题的聚合。
type docAgg struct {
	n, h1, h3, h8 int
	rrSum         float64
	lats          []int
}

func (a *docAgg) mrr() float64 {
	if a.n == 0 {
		return 0
	}
	return a.rrSum / float64(a.n)
}

// docEval 跑一遍文档评测集：每条问句 → 纯文档检索 → 真值文件落在第几名。
//
// 抽成纯函数（不吃 cobra、不进库、不落 query_log）有两个原因：
//   - §6 的 `TestBenchDocReportsHitAt3` 要造 3 条假集断言指标算得对（fakeness 换真话）；
//   - 评测查询**不能**写进 query_log —— 那是"用户真的在问什么"的账本（与 bench eval 的 NoLog 同一条纪律）。
func docEval(cases []docCase, find func(q string, limit int) ([]docs.Hit, error)) (map[string]*docAgg, []string, error) {
	stats := map[string]*docAgg{}
	var misses []string
	for _, c := range cases {
		t0 := time.Now()
		hits, err := find(c.Q, 8)
		el := int(time.Since(t0).Milliseconds())
		if err != nil {
			return stats, misses, fmt.Errorf("%s: %w", c.Q, err)
		}
		a := stats[c.Kind]
		if a == nil {
			a = &docAgg{}
			stats[c.Kind] = a
		}
		a.n++
		a.lats = append(a.lats, el)
		rank := 0
		for i, h := range hits {
			if h.Rel == c.Rel || slicesContains(c.Also, h.Rel) {
				rank = i + 1
				break
			}
		}
		if rank == 1 {
			a.h1++
		}
		if rank > 0 && rank <= 3 {
			a.h3++
		}
		if rank > 0 && rank <= 8 {
			a.h8++
			a.rrSum += 1.0 / float64(rank)
		} else {
			got := "无命中"
			if len(hits) > 0 {
				got = hits[0].Rel
			}
			misses = append(misses, fmt.Sprintf("%-4s %-40s → %s（实际首条 %s）", c.Kind, truncRunes(c.Q, 38), c.Rel, truncRunes(got, 40)))
		}
	}
	return stats, misses, nil
}

// benchDocCmd 文档层评测（doc-30）：释义 / 跨语言 / 文件定位 / 精确串 四类。
//
// 为什么单独一个子命令而不是并进 `bench eval`：`bench eval` 评的是**会话召回**（真值是 session id），
// 这里的真值是**文件**、走的是 `doc find` 那一套 FTS。混在一起会把"召回变差"和"文档层变差"
// 记进同一行成绩单，而这轮（A 线）刚好要改文档层、不许碰召回。
func benchDocCmd() *cobra.Command {
	var (
		dbPath, setPath, outPath string
		save                     bool
		showMiss                 int
		weight                   float64
		rk                       float64
		opf                      int
	)
	c := &cobra.Command{
		Use:   "doc",
		Short: "文档层评测：doc-30 这类「哪份文件写过 X」的集（真值是文件不是会话）",
		Long: `在自带真值的文档评测集上跑 ` + "`doc find`" + `，报 hit@k / MRR / p50/p95。
套集格式（一行一条，jsonl）：
  {"q":"向量超时怎么配","kind":"释义","rel":"docs/环境变量.md","phrase":"MNEMO_VECTOR_TIMEOUT_MS"}
真值只有文件（rel）；phrase 交给 scripts/verify-doc-golden.py 防漂移，不参与排名。
评测查询**不写 query_log**（那是"用户真的在问什么"的账本）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cases, err := readDocSet(setPath)
			if err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			// 向量路权重：与 `doc find` 同一套解析（--w > 环境变量 > 默认 1.0，base 档永远关）。
			// 评测必须能拿同一份语料、同一个库扫不同权重 —— "改前跑一次/改后跑一次" 不算 A/B。
			w := weight
			if w < 0 {
				w = envFloatDefault("MNEMO_DOC_VECTOR_W", 2.0)
			}
			if envIntOr("MNEMO_DOC_VECTOR", 1) == 0 || !docVectorOn(db) {
				w = 0
			}
			stats, misses, err := docEval(cases, func(q string, limit int) ([]docs.Hit, error) {
				hits, _, err := docs.FindWith(db, q, limit, docs.VecOpt{Weight: w, K: rk, OutPerFile: opf})
				return hits, err
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			lines := []string{"| 类别 | n | hit@1 | hit@3 | hit@8 | MRR | p50/p95 ms |", "|---|---|---|---|---|---|---|"}
			var keys []string
			for k := range stats {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			tot := &docAgg{}
			for _, k := range keys {
				a := stats[k]
				tot.n += a.n
				tot.h1 += a.h1
				tot.h3 += a.h3
				tot.h8 += a.h8
				tot.rrSum += a.rrSum
				tot.lats = append(tot.lats, a.lats...)
				lines = append(lines, fmt.Sprintf("| %s | %d | %d | %d | %d | %.2f | %d/%d |", k, a.n,
					a.h1, a.h3, a.h8, a.mrr(), pct50(a.lats), pct95(a.lats)))
			}
			if tot.n > 0 {
				lines = append(lines, fmt.Sprintf("| **合计** | %d | %d | %d | %d | %.2f | %d/%d |", tot.n,
					tot.h1, tot.h3, tot.h8, tot.mrr(), pct50(tot.lats), pct95(tot.lats)))
			}
			text := strings.Join(lines, "\n")
			fmt.Fprintln(out, text)
			if save {
				rows := make([]store.BenchResult, 0, len(keys)+1)
				add := func(k string, a *docAgg) {
					rows = append(rows, store.BenchResult{
						Kind: k, N: a.n, Hit1: a.h1, Hit3: a.h3, Hit8: a.h8, MRR: a.mrr(),
						P50MS: pct50(a.lats), P95MS: pct95(a.lats),
					})
				}
				for _, k := range keys {
					add(k, stats[k])
				}
				// 合计行的 kind 故意叫 "doc" 而不是 "合计"：`benchScores`（doctor/趋势页）只认
				// kind='合计' 的行，这样文档层成绩不会混进"会话召回成绩是否过期"的判定里 ——
				// 两层的分数线不同，混在一起只会让人误读。
				if tot.n > 0 {
					add("doc", tot)
				}
				var sessionsAt int
				_ = db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessionsAt)
				effTier := effectiveTierOf(db)
				prov := benchProvenance(dbPath, effTier)
				if err := db.SaveBenchResults(absSetPath(setPath), effTier, "", rows, sessionsAt,
					prov); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "落库失败（不影响本次结果）：%v\n", err)
				} else {
					fmt.Fprintf(out, "已落库：%s（kind=doc，tier=%s）\n", setPath, effTier)
					tr := store.BenchTrend{
						At:       time.Now().Format("2006-01-02T15:04"),
						Set:      filepath.Base(setPath),
						Tier:     effTier,
						Score:    fmt.Sprintf("%d/%d/%d", tot.h1, tot.h3, tot.h8),
						N:        tot.n,
						MRR:      tot.mrr(),
						Sessions: sessionsAt,
						// v20：趋势行也带版本/快照，否则"这条火花线是不是同一批代码跑出来的"没答案
						Version:  version,
						Commit:   commit,
						Snapshot: prov.Snapshot,
						// v23：重排口径也进趋势，避免"开了但降级"被当成算法变差
						Rerank: prov.Rerank, RerankDegraded: prov.RerankDegraded,
					}
					if err := store.AppendBenchTrend(dataRoot(), tr); err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "趋势历史没写进去（不影响本次结果）：%v\n", err)
					}
				}
			}
			if len(misses) > 0 && showMiss > 0 {
				if len(misses) > showMiss {
					misses = misses[:showMiss]
				}
				fmt.Fprintln(out, "\n漏召回样例（真值不在前 8）：")
				for _, m := range misses {
					fmt.Fprintln(out, "  "+m)
				}
			}
			if outPath != "" {
				return os.WriteFile(outPath, []byte(text+"\n"), 0o644)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&setPath, "set", "bench/golden/doc-30.jsonl", "评测集")
	f.BoolVar(&save, "save", false, "把结果落库（kind=doc，含分类明细）")
	f.IntVar(&showMiss, "show-miss", 10, "打印多少条漏召回样例")
	f.StringVar(&outPath, "out", "", "把结果表写到文件")
	f.Float64Var(&weight, "w", -1, "向量路权重（0=纯 FTS；-1=按 MNEMO_DOC_VECTOR_W，默认 2.0）")
	f.Float64Var(&rk, "k", 0, "RRF 平滑常数（0=默认，见 docs.VecOpt.K）")
	f.IntVar(&opf, "out-per-file", 2, "输出里每份文件最多几条（0=不限；0 时按环境不设限）")
	return c
}

// slicesContains 报告 rel 是否在可接受答案里（不走 slices 包：这里只需要一个 5 行循环，
// 而 docCase 的量级是 30 条，没必要为它引依赖）。
func slicesContains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// readDocSet 读 doc 评测集（jsonl；空行与 # 注释跳过）。
func readDocSet(path string) ([]docCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []docCase
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	line := 0
	for sc.Scan() {
		line++
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		var c docCase
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, line, err)
		}
		if c.Q == "" || c.Rel == "" || c.Kind == "" {
			return nil, fmt.Errorf("%s:%d: 每条都要有 q / kind / rel（真值是文件，没有 rel 就没法判对错）", path, line)
		}
		out = append(out, c)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: 没有任何条目", path)
	}
	return out, nil
}

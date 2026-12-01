package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// benchInjectCmd 注入质量基线：**inject 输出的那 800 字节到底有没有用**。
//
// 为什么必须单独量：全项目有一堆召回质量的数字（needles / 复述 / 评委分），但
// inject 是唯一"用户真的会看到"的通路，也是每轮都付的成本（≈200 token）。
// 以前改注入渲染（卡摘要、笔记优先、零命中记账）全靠手感 —— 没有一条判据。
//
// 三个指标，都不需要模型：
//   - 命中率：期望会话是否出现在注入块里（按 8 位短 id 判）
//   - 事实命中率：注入文本里是否出现了期望的"关键事实"（评测集可选 `expect_facts`）
//   - 字节/条目：预算利用率（800 B 里用了多少、几条）
//
// 可选 `--judge`：把注入块交给 scores/judge 口径的评委（默认不做，见 docs）。
func benchInjectCmd() *cobra.Command {
	var (
		dbPath, setPath, outPath string
		budget, limit            int
		minScore                 float64
		asJSON, save             bool
		showFail, repeat         int
		exclFile                 string
	)
	c := &cobra.Command{
		Use:   "inject",
		Short: "量注入质量：期望会话/关键事实是否出现在 inject 的那一小段里（零模型）",
		Long: `对评测集里的每条查询跑一次 ` + "`inject`" + `，报四个数：

  · 会话命中率  期望会话出现在注入块里（按 8 位短 id）
  · 事实命中率  注入文本里出现了 expect_facts 里的任一条（评测集可选字段）
  · 平均字节    800 B 预算用了多少（预算利用率）
  · 平均条目    注入了几条（多不一定是好：挤掉密度更高的条目）

评测集用与 bench eval 同一种 JSONL；额外支持一个字段：

  {"q":"…","expect_session":"…","expect_facts":["sandbox.sh","HOME"]}

事实命中率是**唯一能防"注入了一堆正确但没用的话"**的指标 —— 只测会话命中率时，
把整段摘要塞进注入块也能满分。`,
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
			rc := retrieve.New(db)
			_ = rc
			out := cmd.OutOrStdout()

			type row struct {
				Q        string   `json:"q"`
				Expect   string   `json:"expect_session,omitempty"`
				Facts    []string `json:"expect_facts,omitempty"`
				Got      string   `json:"got"`
				Bytes    int      `json:"bytes"`
				Items    int      `json:"items"`
				HitSess  bool     `json:"hit_session"`
				HitFacts int      `json:"hit_facts"`
			}
			// runStats 一次完整测量（跑完整个评测集）的原始计数。
			type runStats struct {
				rows     []row
				fails    []string
				nSess    int
				hitSess  int
				nFacts   int
				hitFacts int
				bytes    int
				items    int
			}
			measure := func() (runStats, error) {
				var st runStats
				for _, nd := range set {
					if nd.LabelIssue {
						continue
					}
					got, err := injectText(cmd.Context(), dbPath, nd.Q, budget, limit, minScore, exclFile)
					if err != nil {
						return st, err
					}
					r := row{Q: nd.Q, Expect: nd.Expect, Facts: nd.Facts, Got: got, Bytes: len(got)}
					r.Items = countInjectedItems(got)
					if nd.Expect != "" {
						r.HitSess = strings.Contains(got, shortID(nd.Expect))
					}
					for _, f := range nd.Facts {
						if f != "" && strings.Contains(got, f) {
							r.HitFacts++
						}
					}
					st.rows = append(st.rows, r)
					st.bytes += r.Bytes
					st.items += r.Items
					if nd.Expect != "" {
						st.nSess++
						if r.HitSess {
							st.hitSess++
						}
					}
					if len(nd.Facts) > 0 {
						st.nFacts++
						if r.HitFacts > 0 {
							st.hitFacts++
						}
					}
					if r.Bytes == 0 || (nd.Expect != "" && !r.HitSess) {
						st.fails = append(st.fails, fmt.Sprintf("%s（%d B）← %s", oneLine(r.Q, 40), r.Bytes, shortID(nd.Expect)))
					}
				}
				return st, nil
			}

			// 重复跑取中位：注入这方面的度量本身会抖。pro 档走向量路，向量超时（默认 300 ms）
			// 会让个别查询静默降级 —— 实测同一份库同一份代码，干净跑是 43/60、抖动那次是 41/60。
			// 单次快照会把这个噪声写成"趋势下跌"，而趋势是这条基线唯一的存在理由。
			nRuns := repeat
			if nRuns < 1 {
				nRuns = 1
			}
			runs := make([]runStats, 0, nRuns)
			for i := 0; i < nRuns; i++ {
				st, err := measure()
				if err != nil {
					return err
				}
				if len(st.rows) == 0 {
					return fmt.Errorf("评测集里没有可用条目")
				}
				runs = append(runs, st)
			}
			med := func(pick func(runStats) int) int {
				vals := make([]int, len(runs))
				for i, st := range runs {
					vals[i] = pick(st)
				}
				sort.Ints(vals)
				return vals[len(vals)/2]
			}
			nSess := med(func(s runStats) int { return s.nSess })
			hitSess := med(func(s runStats) int { return s.hitSess })
			nFacts := med(func(s runStats) int { return s.nFacts })
			hitFacts := med(func(s runStats) int { return s.hitFacts })
			totalBytes := med(func(s runStats) int { return s.bytes })
			totalItems := med(func(s runStats) int { return s.items })
			// 明细（--show-fail / --out）取"会话命中正好是中位"的那一轮，保证看到的就是被统计的那次
			best := runs[0]
			for _, st := range runs {
				if st.hitSess == hitSess {
					best = st
					break
				}
			}
			rows, fails := best.rows, best.fails
			spread := 0
			for _, st := range runs {
				if d := st.hitSess - hitSess; d > spread || -d > spread {
					spread = absInt(st.hitSess - hitSess)
				}
			}
			pct := func(a, b int) string {
				if b == 0 {
					return "-"
				}
				return fmt.Sprintf("%d/%d（%.0f%%）", a, b, float64(a)/float64(b)*100)
			}
			summary := map[string]any{
				"n":            len(rows),
				"runs":         nRuns,
				"session_hit":  pct(hitSess, nSess),
				"fact_hit":     pct(hitFacts, nFacts),
				"avg_bytes":    totalBytes / len(rows),
				"avg_items":    fmt.Sprintf("%.1f", float64(totalItems)/float64(len(rows))),
				"budget":       budget,
				"empty_blocks": len(fails),
			}
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{"summary": summary, "rows": rows})
			}
			fmt.Fprintf(out, "注入基线：%d 条查询（预算 %d B）\n", len(rows), budget)
			fmt.Fprintf(out, "  会话命中 %s · 事实命中 %s · 平均 %d B / %.1f 条 · 空块或漏命中 %d 条\n",
				summary["session_hit"], summary["fact_hit"], summary["avg_bytes"], float64(totalItems)/float64(len(rows)), len(fails))
			if nRuns > 1 {
				fmt.Fprintf(out, "  （%d 次取中位；会话命中极差 ±%d 条 —— 这个带宽内的变化不是信号）\n", nRuns, spread)
			}
			if showFail > 0 && len(fails) > 0 {
				sort.Strings(fails)
				fmt.Fprintln(out, "\n漏的例子：")
				for i, f := range fails {
					if i >= showFail {
						break
					}
					fmt.Fprintln(out, "  "+f)
				}
			}
			if save {
				var sessionsAt int
				_ = db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessionsAt)
				rec := store.InjectRecord{
					Set: setPath, N: len(rows), Runs: nRuns, Tier: effectiveTierOf(db),
					SessionN: nSess, SessionHit: hitSess,
					FactN: nFacts, FactHit: hitFacts,
					AvgBytes: totalBytes / len(rows), AvgItems: float64(totalItems) / float64(len(rows)),
					Budget: budget, Empty: len(fails), SessionsAt: sessionsAt,
				}
				if err := db.SaveInjectRecord(rec); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "落库失败（不影响本次结果）：%v\n", err)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "已落库：注入基线（meta.inject_baseline，留最近 %d 次）——比上次好还是差看 mnemo doctor\n", store.InjectKeep())
				}
			}
			if outPath != "" {
				b, err := json.MarshalIndent(rows, "", "  ")
				if err != nil {
					return err
				}
				return os.WriteFile(outPath, b, 0o644)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&setPath, "set", "bench/golden/paraphrase-60.jsonl", "评测集（可选 expect_facts 字段）")
	f.IntVar(&budget, "budget", DefaultInjectBudget, "注入字节预算（与线上 inject 默认一致，同一个常量）")
	f.IntVar(&limit, "limit", 3, "最多几条会话（与线上默认一致）")
	f.Float64Var(&minScore, "min-score", 0.02, "注入的分数下限（与线上默认一致）")
	f.BoolVar(&save, "save", false, "把四个数落库（meta.inject_baseline，doctor 会报趋势）")
	f.IntVar(&repeat, "repeat", 1, "重复跑几次取中位（建议 3：pro 档向量超时会让单次快照抖 ±2）")
	f.IntVar(&showFail, "show-fail", 8, "打印几条漏命中样例")
	f.StringVar(&exclFile, "exclude-sessions", "bench/golden/exclude-sessions.txt",
		"要排除的出题会话（一行一个 id；与 bench eval 同一份。空串 = 不排除）")
	f.StringVar(&outPath, "out", "", "把逐条结果写成 JSON")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

// injectText 跑一次 inject（与 CLI 同一条路径：同预算、同条目数、同分数门）。
// 为什么走子进程而不是内部调函数：`inject` 的渲染、卡摘要、笔记优先、字节裁剪
// 全在命令层，内部调函数就等于测一个"看起来一样"的复制品。子进程只有一个代价
// （每题 ~50 ms 冷启动），换来"测的就是线上的那条路"。
func injectText(ctx context.Context, dbPath, q string, budget, limit int, minScore float64, exclFile string) (string, error) {
	cmd := rootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	args := []string{"inject", "--db", dbPath, "--budget", fmt.Sprint(budget),
		"--limit", fmt.Sprint(limit), "--min-score", fmt.Sprint(minScore)}
	if exclFile != "" {
		args = append(args, "--exclude-sessions", exclFile)
	}
	cmd.SetArgs(append(args, "--", q))
	// 反馈记账在这里没有意义（评测不是"用户真的在问"），关掉免得污染 feedback.jsonl。
	//
	// 维护**也必须**关掉（2026-12-01 真踩过）：inject 会 opportunistic spawn `maintain --force`，
	// 而 `--force` 绕过 Due() ⇒ 每条查询都拉一个维护子进程，几十个并发把 embedding 服务打满，
	// 于是向量路整批超时（召回静默降级成"只有词法"的数），连"会话命中 45/58"都会掉到 1/58，
	// 看起来像代码回归。评测期间绝不允许后台维护。
	//
	// 用"保存-恢复"而不是 `defer os.Unsetenv`：测试的 TestMain 会把这两个变量钉成 0，
	// 直接 Unset 会把别人的设置抹掉（TestTestMainDisablesMaintain 就是这么红起来的）。
	for k, v := range map[string]string{"MNEMO_FEEDBACK": "0", "MNEMO_MAINT": "0"} {
		prev, had := os.LookupEnv(k)
		os.Setenv(k, v)
		key := k
		if had {
			defer os.Setenv(key, prev)
		} else {
			defer os.Unsetenv(key)
		}
	}
	if err := cmd.ExecuteContext(ctx); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// countInjectedItems 注入块里的条目数（每条形如 "- 标题 · 项目 · 短id"）。
func countInjectedItems(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "- ") {
			n++
		}
	}
	return n
}

// absInt 绝对值（只在这里用：统计多次跑之间的极差）。
func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

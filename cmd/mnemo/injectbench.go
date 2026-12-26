package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/redact"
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
// 可选 `--judge-cmd`：把"这句意思在不在块里"交给一个外部批处理当判官（两段式，与 llm_cmd 同形状）。
//
// 为什么需要它（2026-12-07 实测）：`fact_hit` 是**逐字子串**判定，而卡摘要是改写句 ——
// 同一份注入块，字面命中 25/58（43%）、语义等价判官 37/58（64%）。字面口径会把
// "模型其实读到了"记成漏；判官口径才是这条通道真实的价值（判官自己对 25 条字面命中
// 全判 YES，没有假阴性）。两个数**同时报**，不互相替代。
func benchInjectCmd() *cobra.Command {
	var (
		dbPath, setPath, outPath string
		budget, limit            int
		minScore                 float64
		asJSON, save             bool
		showFail, repeat         int
		exclFile                 string
		judgeCmd                 string
		allowLive                bool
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
			if err := guardLiveDB(cmd, dbPath, allowLive); err != nil {
				return err
			}
			// 三条纪律的代码版（注入基线同样是"跑在快照上的数"）。
			// 拿锁的同时由调用方持有到评测结束：inject 没有子评测，不会把自己锁在门外。
			unlock, err := preflightGate(cmd, dbPath, allowLive, true, asJSON)
			if err != nil {
				return err
			}
			if unlock != nil {
				defer unlock()
			}
			// 只读打开：与线上 inject 同一种连接（不跑迁移、不抢写锁、query_log 记账退化为空操作）——
			// 评测查询不该进 query_log（它会被当成"用户真的在问"，污染 feedback 的零命中分析）。
			db, err := store.OpenRead(dbPath)
			if err != nil {
				return fmt.Errorf("打开库 %s: %w", dbPath, err)
			}
			defer db.Close()
			excl := evalExcludes(exclFile)
			out := cmd.OutOrStdout()

			// runStats 一次完整测量（跑完整个评测集）的原始计数。
			type runStats struct {
				rows     []injectRow
				fails    []string
				nSess    int
				hitSess  int
				nFacts   int
				hitFacts int
				bytes    int
				items    int
			}
			measure := func(budget, tokenBudget int) (runStats, error) {
				var st runStats
				for _, nd := range set {
					if nd.LabelIssue {
						continue
					}
					got, err := injectText(cmd.Context(), db, nd.Q, budget, limit, minScore, excl, tokenBudget)
					if err != nil {
						return st, err
					}
					r := injectRow{Q: nd.Q, Expect: nd.Expect, Facts: nd.Facts, Got: got, Bytes: len(got)}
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
				st, err := measure(budget, 0)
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
			// 语义判官（可选）：字面口径会把改写措辞记成漏，这两个数要一起看。
			var judgeYes, judgeN, judgeSkipped int
			if strings.TrimSpace(judgeCmd) != "" {
				var judgeSent int
				judgeYes, judgeN, judgeSkipped, judgeSent, err = judgeInjectRows(cmd.Context(), rows, judgeCmd)
				if err != nil {
					return err
				}
				// "送出去 0 条"与"送了但一条没回"必须分开（2026-12-08 审查）：
				// 集里没有 expect_facts 是合法输入（字段可选），以前 judgeN==0 一律报错，
				// 连字面口径的结果与 --save 落库一起被中断，报错还指向"检查判官输出格式"。
				switch {
				case judgeSent == 0:
					fmt.Fprintf(out, "本集没有 expect_facts：跳过语义判官（字面口径照常）\n")
				case judgeN == 0:
					// 一条有效结论都没有 = 判官其实没工作（文件存在但内容空/格式不认识）。
					// 静默会让"没跑"看起来像"跑完了"，正是 CHANGELOG 承诺的"失败不静默"（审查 D4）。
					return fmt.Errorf("判官没有给出任何有效结论（送出 %d 条，%d 条未回）：检查 --judge-cmd 的输出格式（应为每行 {\"i\",\"k\",\"out\":\"YES|NO\"}）", judgeSent, judgeSkipped)
				}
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
			if judgeN > 0 {
				summary["fact_hit_judged"] = pct(judgeYes, judgeN)
			}
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{"summary": summary, "rows": rows})
			}
			fmt.Fprintf(out, "注入基线：%d 条查询（预算 %d B）\n", len(rows), budget)
			fmt.Fprintf(out, "  会话命中 %s · 事实命中（字面）%s · 平均 %d B / %.1f 条 · 空块或漏命中 %d 条\n",
				summary["session_hit"], summary["fact_hit"], summary["avg_bytes"], float64(totalItems)/float64(len(rows)), len(fails))
			if judgeN > 0 {
				fmt.Fprintf(out, "  事实命中（语义判官）%s —— 字面口径会把改写措辞记成漏，两个数一起看\n",
					summary["fact_hit_judged"])
				if judgeSkipped > 0 {
					fmt.Fprintf(out, "  （判官有 %d 条没回，未计入分母）\n", judgeSkipped)
				}
			}
			if nRuns > 1 {
				fmt.Fprintf(out, "  （%d 次取中位；会话命中极差 ±%d 条 —— 这个带宽内的变化不是信号）\n", nRuns, spread)
			}
			if abMode := envIntDefault("MNEMO_INJECT_AB_MODE", 0) == 1; abMode {
				fmt.Fprintln(out, "\n注入预算 A/B（同一快照；会话命中 / 事实命中 / 平均字节）：")
				groups := []struct {
					name  string
					bytes int
					token int
				}{
					{"1200B", DefaultInjectBudget, 0},
					{"token=300", DefaultInjectBudget, 300},
					{"token=600", DefaultInjectBudget, 600},
				}
				for _, g := range groups {
					st, err := measure(g.bytes, g.token)
					if err != nil {
						return err
					}
					avgBytes := 0
					if len(st.rows) > 0 {
						avgBytes = st.bytes / len(st.rows)
					}
					fmt.Fprintf(out, "  %-10s 会话命中 %s · 事实命中 %s · 平均 %d B\n", g.name,
						pct(st.hitSess, st.nSess), pct(st.hitFacts, st.nFacts), avgBytes)
				}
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
				// 落库需要写连接：只为这一行元数据另开一条，渲染仍走只读（上面那条）。
				wdb, err := store.Open(dbPath)
				if err != nil {
					return fmt.Errorf("落库需要写连接：%w", err)
				}
				defer wdb.Close()
				rec := store.InjectRecord{
					Set: setPath, N: len(rows), Runs: nRuns, Tier: effectiveTierOf(wdb),
					SessionN: nSess, SessionHit: hitSess,
					FactN: nFacts, FactHit: hitFacts,
					JudgeN: judgeN, JudgeHit: judgeYes, JudgeSkipped: judgeSkipped, JudgeCmd: redactJudgeCmd(judgeCmd),
					AvgBytes: totalBytes / len(rows), AvgItems: float64(totalItems) / float64(len(rows)),
					Budget: budget, Empty: len(fails), SessionsAt: sessionsAt,
				}
				if err := wdb.SaveInjectRecord(rec); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "落库失败（不影响本次结果）：%v\n", err)
				} else {
					judged := ""
					if judgeN > 0 {
						judged = fmt.Sprintf("（含语义判官 %d/%d）", judgeYes, judgeN)
					}
					fmt.Fprintf(cmd.OutOrStdout(), "已落库：注入基线%s（meta.inject_baseline，留最近 %d 次）——比上次好还是差看 mnemo doctor\n", judged, store.InjectKeep())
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
	f.StringVar(&judgeCmd, "judge-cmd", "",
		"语义等价判官：一条能吃 {in}（每行 {i,payload}）并写出 {out}（每行 {i,out:YES|NO}）的批处理命令；跑过才报「事实命中（语义判官）」")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	f.BoolVar(&allowLive, "allow-live", false, "允许在活库上量（默认拦：活库的页/卡重建与当前会话会让注入命中抖 ±2）")
	return c
}

// injectText 跑一次注入（**进程内**，与 CLI 同一条主链：同预算、同条目数、同分数门）。
//
// 为什么不走 rootCmd()：那条路会把 opportunistic 的 `maintain --force` 一起拉起来，
// 几十条查询并发就把 embedding 服务打满，于是向量路 300 ms 超时静默降级 ——
// 实测会话命中 45/58 → 1/58，看起来像代码回归（2026-12-01）。渲染全在 runInjectQuery 里，
// 直接调它既没有子进程也没有维护，而结果与 CLI 逐字节一致（TestBenchInjectSameAsCLI 看着）。
// 反馈记账本来就不该有（评测不是"用户真的在问"），runInjectQuery 不碰它。
func injectText(ctx context.Context, db *store.DB, q string, budget, limit int, minScore float64, excl []string, tokenBudget int) (string, error) {
	r, err := runInjectQuery(ctx, db, injectOpts{
		Query: q, Budget: budget, Limit: limit, MinScore: minScore,
		LexicalOnly: true, Exclude: excl, TokenBudget: tokenBudget,
	})
	if err != nil {
		return "", err
	}
	return r.Text, nil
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

// injectRow 注入基线的一条明细（`--json` 的 rows[]，判官也吃这个形状）。
type injectRow struct {
	Q        string   `json:"q"`
	Expect   string   `json:"expect_session,omitempty"`
	Facts    []string `json:"expect_facts,omitempty"`
	Got      string   `json:"got"`
	Bytes    int      `json:"bytes"`
	Items    int      `json:"items"`
	HitSess  bool     `json:"hit_session"`
	HitFacts int      `json:"hit_facts"`
	// FactJudged 判官逐 fact 的结论（`--judge-cmd` 跑过才有）：白送诊断粒度 ——
	// 行口径只看"任一 fact 命中"，但排查时要知道是哪一句没被读到。
	FactJudged []factVerdict `json:"fact_judged,omitempty"`
}

// factVerdict 判官对一条 fact 的结论（"没回" 也记，便于看出是判官掉线还是真没命中）。
type factVerdict struct {
	Fact    string `json:"fact"`
	Verdict string `json:"verdict"` // yes | no | skipped
}

// redactJudgeCmd 落库前的判官命令：截断 + 过 redact（命令里可能带 key/口令）。
//
// 为什么不能直接存（2026-12-08 审查 D4）：`judge_cmd` 会写进 meta 并被 `doctor` 打印，
// 而用户可能把 token 拼在命令里（`--key sk-…`）。既进库又上屏，等于双重泄漏面。
func redactJudgeCmd(cmd string) string {
	// 顺序不能反（2026-12-08 审查）：先截断会把跨过边界的 key 切成残片，而 redact 的
	// sk-/ghp_/AKIA 模式都要求足够长度 —— 残片匹配不上就原样进库、被 doctor 打到屏上。
	// 打码是定长替换（sk-***），先打码再截断语义不变。
	red, _ := redact.Apply(strings.TrimSpace(cmd))
	if red == "" {
		return ""
	}
	return oneLine(red, 120)
}

// judgePrompt 判官看到的问法（固定模板，别让调用方自己编：不固定的提问等于每次换一把尺）。
//
// 判的是"意思在不在"，不是"字面像不像"：同义/换措辞都算有，只有相反或无关才算没有。
const judgePrompt = `待查句：%s

记忆块：
%s

问：上面这段记忆里，有没有表达「待查句」意思的内容（同义、换措辞都算有；相反或无关算没有）？

**第一行只写 YES 或 NO**，不要解释、不要加标点或前缀；要解释就另起一行。`

// judgeVerdict 把判官的回话解析成 YES/NO（ok=false 表示判官没说清，这条不计入分母）。
//
// 为什么要容错（2026-12-07）：提示词写"只回一个词"，强一点的模型仍然会写
// 「根据…**判官通道确实在跑**」或「**结论：不匹配（无关）**」。按"首词必须 YES"解析
// 会把这类答非所问记成 NO，等于把判官的啰嗦算成漏召。所以按三层退：
//  1. 第一行首词 YES/NO；
//  2. 全文里第一个独立的 YES/NO 标记；
//  3. 中文判断词（匹配/相关/有 为正，无关/不匹配/没有 为负）。
//
// 三层都对不上 = 没答，不计入分母（宁可少一条，也不把它算成 NO）。
func judgeVerdict(out string) (hit bool, ok bool) {
	clean := strings.ToUpper(strings.TrimSpace(out))
	if clean == "" {
		return false, false
	}
	firstLine := strings.SplitN(clean, "\n", 2)[0]
	for _, p := range []string{"YES", "NO"} {
		if strings.HasPrefix(strings.TrimLeft(firstLine, " \t*`:#"), p) {
			return p == "YES", true
		}
	}
	// 兜底扫描有**引用排除**（2026-12-08 审查 D4）：判官常把提示词与记忆块原文抄回来，
	// 块正文里的 "YES"（"记忆块里的 YES 只是示例，实际不匹配"）会把"没命中"判成命中。
	// 以前的实现是"跳过含标记的行"，块正文本身没有标记，照样留在里面 —— 等于没排除。
	// 现在只扫**第一个引用标记之前**的部分（判官的结论在块前面）。
	head := beforeQuoteEcho(clean)
	if len(head) > 200 {
		head = head[:200]
	}
	// 英文标记按**最早出现**取（以前先查 YES：同一段里更早的 NO 会被后面的 YES 覆盖）。
	iYes, iNo := reMark("YES").FindStringIndex(head), reMark("NO").FindStringIndex(head)
	switch {
	case iYes != nil && (iNo == nil || iYes[0] < iNo[0]):
		return true, true
	case iNo != nil:
		return false, true
	}
	// 中文判断词：同样只扫 head，并按最早出现的那个定正负。
	// 「不匹配」里含「匹配」，但它的起始位置更靠前，所以最早出现规则天然判成否定 ——
	// 不再需要"否定词整体优先"那种会把「匹配。块里没有相反说法」判成 NO 的写法。
	iPos := firstOfAny(head, []string{"匹配", "相关", "符合", "一致"})
	iNeg := firstOfAny(head, []string{"不匹配", "无关", "没有", "不符合", "不一致"})
	switch {
	case iPos >= 0 && (iNeg < 0 || iPos < iNeg):
		return true, true
	case iNeg >= 0:
		return false, true
	}
	return false, false
}

// beforeQuoteEcho 砍掉"提示词回显 + 记忆块正文"这一段。
//
// 只认**行首**是标记的行（`记忆块：` / `待查句：` / `原文：` / `引用：`）：判官常把模板抄
// 回来，块正文于是原样跟在后面；而"根据提供的记忆块，……"这类推理行不以标记开头，不该被砍。
func beforeQuoteEcho(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		t := strings.TrimLeft(strings.TrimSpace(ln), "*`:#>- \t")
		for _, m := range []string{"记忆块", "待查句", "原文", "引用"} {
			if strings.HasPrefix(t, m) {
				return strings.Join(lines[:i], "\n")
			}
		}
	}
	return s
}

// firstOfAny 这几个词里最早出现的那个的位置（-1 = 都没有）。
func firstOfAny(s string, words []string) int {
	best := -1
	for _, w := range words {
		if i := strings.Index(s, w); i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	return best
}

func reMark(p string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^A-Z])` + p + `([^A-Z]|$)`)
}

// judgeInjectRows 把注入块交给外部批处理判断"那条事实的意思在不在"。
//
// 两段式与 llm_cmd 同形状（{in}/{out} 占位，一条命令吃一整批）：判官可以是免费通道脚本，
// 也可以是更强的模型，仓库不绑死实现。判官命令失败就**报错**而不是静默记 0 —— 静默 0 会把
// "判官没跑"写成"语义命中率为 0"，那比不报还坏（2026-12-07 的教训）。
// 第四个返回值是**送进判官的条数**：集里没有 expect_facts 时它是 0（合法，跳过判官即可），
// 而"送了却零结论"才是判官坏了 —— 两者不能混成一个 judgeN==0 错误。
func judgeInjectRows(ctx context.Context, rows []injectRow, cmdTemplate string) (yes, n, failed, sent int, err error) {
	if len(rows) == 0 {
		return 0, 0, 0, 0, nil
	}
	dir, err := os.MkdirTemp("", "mnemo-judge-")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer os.RemoveAll(dir)
	inPath := filepath.Join(dir, "in.jsonl")
	outPath := filepath.Join(dir, "out.jsonl")
	f, err := os.Create(inPath)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	w := bufio.NewWriter(f)
	// 逐 (行, fact) 出一条：字面口径判的是"任一 fact 命中"，判官也必须判每一条 ——
	// 只判 Facts[0] 是两把尺（2026-12-08 审查 B5；inject-notes 一行 2 条、slices 一行 2 条）。
	for i, r := range rows {
		if len(r.Facts) == 0 {
			continue // 这条集没有 expect_facts：判官无事可做
		}
		for k, fact := range r.Facts {
			if strings.TrimSpace(fact) == "" {
				continue
			}
			payload := fmt.Sprintf(judgePrompt, fact, clipRunes(r.Got, 1400))
			line, _ := json.Marshal(map[string]any{"i": i, "k": k, "payload": payload})
			w.Write(line)
			w.WriteByte('\n')
			sent++
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return 0, 0, 0, sent, err
	}
	f.Close()
	if sent == 0 {
		return 0, 0, 0, 0, nil // 整批没有可判的条目：不 spawn 判官
	}

	bin, args := modelcfg.Run(cmdTemplate, inPath, outPath)
	if bin == "" {
		return 0, 0, 0, sent, fmt.Errorf("--judge-cmd 解析为空")
	}
	// 接调用方的 ctx（2026-12-08 审查）：以前固定 context.Background()，Ctrl-C / CI 超时后
	// 判官批处理还会跑满 20 分钟并继续消耗配额。
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = os.Environ()
	log, runErr := cmd.CombinedOutput()
	// 批处理有"部分条目 429/超时"是常态：只要它写出了结果文件就继续，
	// 没回的那些不计入分母（把"判官没答"记成 NO 会把语义命中率往下拽成假数）。
	of, err := os.Open(outPath)
	if err != nil {
		return 0, 0, 0, sent, fmt.Errorf("判官没写出结果（命令 %v，输出尾：%s）", runErr, lastLine(string(log)))
	}
	defer of.Close()
	sc := bufio.NewScanner(of)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	type ik struct{ i, k int }
	verdict := map[ik]bool{}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			I   *int   `json:"i"`
			K   *int   `json:"k"`
			Out string `json:"out"`
			OK  *bool  `json:"ok"`
		}
		if json.Unmarshal([]byte(line), &row) != nil || row.I == nil {
			continue
		}
		if row.OK != nil && !*row.OK {
			continue
		}
		k := 0
		if row.K != nil {
			k = *row.K
		}
		if v, ok := judgeVerdict(row.Out); ok {
			verdict[ik{*row.I, k}] = v
		}
	}
	if err := sc.Err(); err != nil {
		return 0, 0, 0, sent, err
	}
	for i := range rows {
		r := &rows[i]
		if len(r.Facts) == 0 {
			continue
		}
		rowYes, missing := false, false
		r.FactJudged = make([]factVerdict, 0, len(r.Facts))
		for k, fact := range r.Facts {
			if strings.TrimSpace(fact) == "" {
				continue
			}
			v, ok := verdict[ik{i, k}]
			switch {
			case !ok:
				missing = true
				r.FactJudged = append(r.FactJudged, factVerdict{Fact: fact, Verdict: "skipped"})
			case v:
				rowYes = true
				r.FactJudged = append(r.FactJudged, factVerdict{Fact: fact, Verdict: "yes"})
			default:
				r.FactJudged = append(r.FactJudged, factVerdict{Fact: fact, Verdict: "no"})
			}
		}
		// 任一条 fact 没回 → 整行算 skipped：行口径既然要求"任一命中"，
		// 缺一条就无法判定（把缺的当 NO 会把命中率往下拽成假数）。
		if missing {
			failed++
			continue
		}
		n++
		if rowYes {
			yes++
		}
	}
	return yes, n, failed, sent, nil
}

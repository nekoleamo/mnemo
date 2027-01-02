package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// feedbackCmd 看反馈闭环的产出：召回/注入的分布、零命中查询、被重复问的查询。
//
// 为什么这个命令值钱：记忆系统最容易"装了不知道有没有用"。反馈日志是唯一能回答
// "它到底被用了没有、哪些问题它答不上来"的数据源 —— 而且**不需要模型**。
//
// 三步闭环（本命令是第三步的入口）：
//
//	① inject/recall 追加 feedback.jsonl（无锁、微秒级）
//	② maintain 把日志批量落库（query_log / inject_log）
//	③ mnemo feedback 读回来：零命中 top / 重复问 top
func feedbackCmd() *cobra.Command {
	var dbPath string
	var days, top int
	var asJSON, drain bool
	c := &cobra.Command{
		Use:   "feedback",
		Short: "反馈摘要：零命中查询、被重复问的查询、注入量（无需模型）",
		Long: `读 query_log / inject_log，回答"记忆系统最近被用得怎么样、哪些问题它答不上来"。

  mnemo feedback                 # 近 7 天摘要
  mnemo feedback --days 1 --top 10
  mnemo feedback --json          # 给脚本/面板用
  mnemo feedback --drain         # 先把 feedback.jsonl 落库再汇总

零命中查询是"该补语料"或"该换说法"的直接证据；重复出现的同一查询说明上一轮
注入/召回没解决问题 —— 这两类名单比任何"命中率"都更适合决定下一步做什么。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if drain {
				n, err := db.DrainFeedback(store.FeedbackPath(dbPath))
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "已落库 %d 条反馈\n", n)
			}
			since := time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
			sum, err := db.FeedbackSummaryOf(since, top)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(sum)
			}
			if sum.Recalls+sum.Injects == 0 {
				fmt.Fprintln(out, sum.OneLine())
				fmt.Fprintln(out, "（提示：inject/recall 会追加 feedback.jsonl；mnemo maintain 或 feedback --drain 落库）")
				return nil
			}
			// 入口分布放在最前面：不先看"谁在问"，"模型不爱主动查"这个结论就是猜的。
			if len(sum.ByEntrance) > 0 {
				var parts []string
				for _, k := range []string{store.EntryCLI, store.EntryMCP, store.EntryHook, store.EntrySkill} {
					if n := sum.ByEntrance[k]; n > 0 {
						parts = append(parts, fmt.Sprintf("%s %d", k, n))
					}
				}
				if len(parts) > 0 {
					fmt.Fprintf(out, "按入口：%s\n", strings.Join(parts, " · "))
				}
			}
			fmt.Fprintf(out, "近 %d 天：召回 %d 次（零命中 %d）· 注入 %d 次 · %d KB\n",
				days, sum.Recalls, sum.ZeroHit, sum.Injects, sum.InjectedB/1024)
			// 探针预过滤（v24）单独一行：零命中里有多少根本不是问题，靠它对齐账。
			if sum.InjectSkip > 0 {
				fmt.Fprintf(out, "  探针预过滤 %d 条（未发查询，不计入上面的注入次数）：%s\n",
					sum.InjectSkip, joinCounts(sum.SkipReasons))
			}
			if len(sum.ZeroQueries) > 0 {
				fmt.Fprintln(out, "\n零命中最多（库里确实没有 / 说法差太远）：")
				for _, s := range sum.ZeroQueries {
					fmt.Fprintf(out, "  %2d 次  %s\n", s.Times, oneLine(s.Q, 70))
				}
			}
			if len(sum.Repeated) > 0 {
				fmt.Fprintln(out, "\n被反复问（上一轮注入/召回没解决）：")
				for _, s := range sum.Repeated {
					fmt.Fprintf(out, "  %2d 次（其中零命中 %d）  %s\n", s.Times, s.ZeroHits, oneLine(s.Q, 70))
				}
			}
			return nil
		},
	}
	f := c.Flags()
	// --db 放 persistent：子命令（purge-eval）也要用同一个库
	c.PersistentFlags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.IntVar(&days, "days", 7, "看最近几天")
	f.IntVar(&top, "top", 5, "每类列几条")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	f.BoolVar(&drain, "drain", false, "先把 feedback.jsonl 落库再汇总")
	c.AddCommand(feedbackPurgeEvalCmd(&dbPath), feedbackAdoptCmd(&dbPath), feedbackGapsCmd(&dbPath))
	return c
}

// feedbackPurgeEvalCmd 清掉"评测查询"混进 query_log 的历史行。
//
// 为什么需要（2026-11-27 实测）：库里 1406 行 query_log 有 1304 行（93%）是
// bench 集的问题 —— 因为 bench eval / calibrate / trio 三处调召回时没传 NoLog
// （已修）。污染的后果不只是统计难看：
//   - `mnemo feedback` 的「零命中 / 被反复问」几乎全是评测题；
//   - `store.NoteHits` 从 query_log.picked_ids 数笔记命中 → `promoteNotesByFeedback`
//     会把"评测时被捞到过 3 次"的临时笔记转正。
//
// 判据只用一条：**整串精确等于** bench 集里的 q。只要用户真的手打了同一整句，
// 那是他的自由；但那种重合基本不可能，而模糊匹配会误删真实查询。
func feedbackPurgeEvalCmd(dbPath *string) *cobra.Command {
	var setDir string
	var dry bool
	c := &cobra.Command{
		Use:   "purge-eval",
		Short: "清掉评测集问题混进 query_log 的历史行（按整套问题精确匹配）",
		Long: `清掉 bench 集问题混进 query_log 的历史行。

  mnemo feedback purge-eval --dry     # 只看会删多少条
  mnemo feedback purge-eval           # 真删

为什么要它：bench eval / calibrate / trio 曾经把评测查询当"用户在问"落库（已修），
历史行还在 —— 它们会污染零命中分析，还会让 NoteHits 把评测命中算成真实命中。
判据是**整串精确匹配** bench 集里的 q，不做模糊匹配（那会误删真实查询）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			qs, err := evalSetQueries(setDir)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(qs) == 0 {
				fmt.Fprintf(out, "%s 里没有可用的评测集（先 mnemo bench needles 等）\n", setDir)
				return nil
			}
			n, err := db.PurgeQueries(qs, dry)
			if err != nil {
				return err
			}
			if dry {
				fmt.Fprintf(out, "会删 %d 条（%d 个评测集问题，精确匹配）；真要删用 --dry=false\n", n, len(qs))
				return nil
			}
			fmt.Fprintf(out, "已删 %d 条评测查询（%d 个评测集问题）\n", n, len(qs))
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&setDir, "set-dir", "bench/golden", "评测集目录（只读里面的 *.jsonl 取 q）")
	f.BoolVar(&dry, "dry", true, "只看会删多少条（默认只看，真删要 --dry=false）")
	return c
}

// evalSetQueries 读出评测集里所有问题的整串（去重）。
//
// 只取 q 字段：评测集结构各处不同（needles 有 source/expect，en 集有 expect_facts），
// 唯一共同的是"要问的那句话"。
func evalSetQueries(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	var out []string
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue // 单个文件读不了不影响其它集
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var row struct {
				Q string `json:"q"`
			}
			if json.Unmarshal([]byte(line), &row) != nil || strings.TrimSpace(row.Q) == "" {
				continue
			}
			q := strings.TrimSpace(row.Q)
			if _, dup := seen[q]; dup {
				continue
			}
			seen[q] = struct{}{}
			out = append(out, q)
		}
		fh.Close()
	}
	return out, nil
}

// feedbackAdoptCmd 注入采纳率：注入了的内容，后来在同一个会话里被用上了吗。
//
// 为什么这个数最值钱（2026-12-01，路线图 §7-D1）：注入是**唯一每轮都跑的路径**
// （线上 637 次），但此前只有一个间接指标（"命中/空"）。没有这个数，
// 预算 / 阈值 / 取段 / 条数的每一次调整都是盲调；它也是对外讲"记忆层有效"的唯一硬证据。
//
//	① inject --session <id> 记账时写入会话 id 与判别片段（Keys）
//	② maintain 落库到 inject_log
//	③ 本命令：在同一会话的**后续 assistant 事件**里找那些片段
//
// 口径提醒：同一会话继续讨论同一主题时措辞天然会重复 ⇒ 这个数是**偏高**的估计；
// "注入后该会话没有任何新 assistant 事件"的行单独计数，它们结构上不可能被用到。
func feedbackAdoptCmd(dbPath *string) *cobra.Command {
	var days, detail int
	var adoptHook string
	var minAge time.Duration
	var asJSON, drain, reindex bool
	c := &cobra.Command{
		Use:   "adopt",
		Short: "注入采纳率：注入的内容后来在同一个会话里被复述了吗（零模型、可解释）",
		Long: `统计"注入 → 后续 assistant 事件复述"的比例，按来源（笔记/会话）分层。

  mnemo feedback adopt                # 近 14 天
  mnemo feedback adopt --days 30 --detail 10   # 看具体哪几条被用了、哪几条没被用
  mnemo feedback adopt --json         # 给脚本 / 面板用
  mnemo feedback adopt --reindex      # 先补一次增量采集再重判（专治「未索引」那一档）

口径：抓注入文本里的**判别片段**（标题 + 摘要开头，≤6 段），在**同一会话、注入之后**的
assistant 事件里做子串匹配。零模型、可解释、可复现；但同主题继续讨论会天然复述，
所以它是偏高估计（下界偏高的上限），看趋势与分层差异比看绝对值更有意义。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			// 先落库：注入是每轮追加 jsonl 的，不落库就永远看不到今天的记录（--drain 只为显式表达）。
			if n, err := db.DrainFeedback(store.FeedbackPath(*dbPath)); err == nil && n > 0 && !asJSON {
				fmt.Fprintf(out, "已落库 %d 条反馈\n\n", n)
				_ = drain
			}
			since := time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
			hook := ""
			if adoptHook != "" {
				hook = store.NormalizeHook(adoptHook)
			}
			// --reindex（阶段 2，2026-12-17）：先把采集源跑一遍增量，再重判。
			//
			// 为什么默认不开：adopt 是**统计命令**，在别人的机器上随手一动就写库（新会话/新事件）。
			// 只有显式传参才走采集，不传 = 零写操作（单测钉住这条）。
			var reindexRes adoptReindexResult
			if reindex {
				reindexRes = runAdoptReindex(db, out, asJSON, since, hook)
			}
			st, err := db.AdoptStatsOf(since, minAge.Milliseconds(), detail, hook)
			if err != nil {
				return err
			}
			now := time.Now().UnixMilli()
			st30, err := db.AdoptStatsOf(now-int64(30)*24*3600*1000, 0, 0, "")
			if err != nil {
				return err
			}
			summary30 := adoptSummary30(st30)
			usage, err := db.NoteUsageRows()
			if err != nil {
				return err
			}
			zeroOpen, err := db.ZeroOpenNotes(5)
			if err != nil {
				return err
			}
			nearRep, err := db.NearMissReportOf(since)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				// AdoptStats 字段原样展开；预索引的坏文件/失败/跳过各自显式成字段：
				// 未跑 --reindex 时它们为 null，跑过则至少是 []，机器消费方不会把
				// 「预索引失败」误读成「预索引成功且无坏文件」（不丢信号）。
				return enc.Encode(struct {
					store.AdoptStats
					Reindexed       bool                 `json:"reindexed"`
					BadFiles        []string             `json:"bad_files"`
					PreindexErrors  []string             `json:"preindex_errors"`
					PreindexSkipped []string             `json:"preindex_skipped"`
					Summary30       string               `json:"summary_30d"`
					Usage           []store.NoteUsageRow `json:"usage"`
					ZeroOpen        []int64              `json:"zero_open"`
					NearMiss        store.NearMissReport `json:"near_miss"`
					ShadowThreshold string               `json:"shadow_threshold"`
				}{st, reindex, reindexRes.BadFiles, reindexRes.Errors, reindexRes.Skipped,
					summary30, usage, zeroOpen, nearRep, store.ShadowThresholdLine})
			}
			fmt.Fprintln(out, summary30)
			fmt.Fprintln(out, store.ShadowThresholdLine)
			if st.Injects == 0 {
				fmt.Fprintf(out, "近 %d 天没有注入记录\n", days)
				// 零注入也要出这两节：docs 承诺它们，--json 也一直带（不能文本路径早退吞掉）。
				printNoteUsage(out, usage, zeroOpen)
				printNearMiss(out, nearRep)
				return nil
			}
			if hook != "" {
				fmt.Fprintf(out, "近 %d 天 · 注入时机 = %s\n\n", days, hook)
			}
			printAdoptFunnel(out, st, days)
			// 各时机对照：两种时机混算出来的采纳率没有行动含义（会话开头那次本来就不该马上被用）
			if hook == "" {
				printAdoptByHook(out, db, since, minAge.Milliseconds(), detail)
			}
			if len(st.ByKind) > 0 {
				fmt.Fprintln(out, "\n按来源（笔记 vs 会话）：")
				for _, k := range []string{"note", "session"} {
					if v, ok := st.ByKind[k]; ok && v[1] > 0 {
						fmt.Fprintf(out, "  %-8s 采纳 %d / %d = %.0f%%\n", k, v[0], v[1], 100*float64(v[0])/float64(v[1]))
					}
				}
			}
			if len(st.Rows) > 0 {
				fmt.Fprintln(out, "\n明细（最近几条）：")
				for _, r := range st.Rows {
					mark := "未采纳"
					if r.Adopted {
						mark = fmt.Sprintf("采纳(%d/%d 段命中)", r.MatchedKeys, len(r.Keys))
					}
					fmt.Fprintf(out, "  %s  %-22s 后续 %d 事件  %s  ← %s\n",
						time.UnixMilli(r.TS).Format("01-02 15:04"), mark, r.LaterEvents,
						oneLine(r.Q, 36), shortSession(r.Session))
				}
			}
			printNoteUsage(out, usage, zeroOpen)
			printNearMiss(out, nearRep)
			return nil
		},
	}
	f := c.Flags()
	f.IntVar(&days, "days", 14, "看最近几天")
	f.StringVar(&adoptHook, "hook", "", "只统计某个注入时机：session_start / per_turn / mcp / cli（默认全部，另附各时机对照）")
	f.IntVar(&detail, "detail", 0, "列出最近几条明细（0 = 不列）")
	f.DurationVar(&minAge, "min-age", 2*time.Minute, "跳过这么新的注入（同一轮的回复还没落盘）")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	f.BoolVar(&drain, "drain", false, "落库反馈日志（默认也会落，留这个开关只为显式表达）")
	f.BoolVar(&reindex, "reindex", false,
		"先对已登记的采集源跑一次增量采集再重判（消化「未索引」那一档；默认不开 = 纯统计零写）")
	return c
}

// runAdoptReindex adopt --reindex 的那一步：把库里登记的 jsonl 源各跑一次增量索引。
//
// 为什么不自己做"按会话 id 找 transcript"：采集源的登记就是唯一可信的真相（maintain 用的
// 也是它）。实测近 14 天 61 个未索引会话，两个已登记根目录里**一个都找不到**——
// 那说明缺的是采集时机（transcript 在采集前就被清了），不是缺一个补采按钮。
// 返回值把预索引的信号全部带出来：坏文件（bad_files）、失败（preindex_errors）、
// 停用跳过（preindex_skipped）。--json 时并入输出，人类文本走 out，非人类输出也不静默。
type adoptReindexResult struct {
	BadFiles []string
	Errors   []string
	Skipped  []string
}

func runAdoptReindex(db *store.DB, out io.Writer, asJSON bool, since int64, hook string) adoptReindexResult {
	// 跑过 --reindex 就返回非 nil 切片：JSON 里 []（跑过无信号）与 null（没跑）可区分。
	res := adoptReindexResult{BadFiles: []string{}, Errors: []string{}, Skipped: []string{}}
	before, err := db.NotIndexedSessions(since, hook)
	if err != nil {
		msg := fmt.Sprintf("预索引：读未索引会话失败（%v），跳过", err)
		res.Errors = append(res.Errors, msg)
		if !asJSON {
			fmt.Fprintf(out, "%s\n\n", msg)
		}
		return res
	}
	srcs, err := db.SourcesAll()
	if err != nil {
		msg := fmt.Sprintf("预索引：读采集源登记失败（%v），跳过", err)
		res.Errors = append(res.Errors, msg)
		if !asJSON {
			fmt.Fprintf(out, "%s\n\n", msg)
		}
		return res
	}
	var events, sessions int
	for _, s := range srcs {
		if s.Kind != "jsonl" {
			continue
		}
		if !s.Enabled {
			msg := fmt.Sprintf("源 %s 已停用，跳过", s.ID)
			res.Skipped = append(res.Skipped, msg)
			if !asJSON {
				fmt.Fprintf(out, "  %s\n", msg)
			}
			continue
		}
		st, err := runIndexSource(db, s.ID, s.Root)
		if err != nil {
			msg := fmt.Sprintf("源 %s 索引失败：%v（继续）", s.ID, err)
			res.Errors = append(res.Errors, msg)
			if !asJSON {
				fmt.Fprintf(out, "  %s\n", msg)
			}
			continue
		}
		events += st.Events
		sessions += st.Sessions
		if !asJSON {
			fmt.Fprintf(out, "  源 %s：文件 %d（跳过 %d）新增会话 %d 事件 %d\n",
				s.ID, st.Files, st.Skipped, st.Sessions, st.Events)
			printBadFiles(out, st)
		}
		res.BadFiles = append(res.BadFiles, badFileWarnings(s.ID, st)...)
	}
	after, err := db.NotIndexedSessions(since, hook)
	if err != nil {
		after = before
		msg := fmt.Sprintf("预索引：统计未索引会话失败（%v），「救回」数字不可信", err)
		res.Errors = append(res.Errors, msg)
		fmt.Fprintln(os.Stderr, msg)
	}
	if !asJSON {
		fmt.Fprintf(out, "预索引完成：新增会话 %d / 事件 %d · 未索引 %d → %d（救回 %d 个会话）\n",
			sessions, events, len(before), len(after), len(before)-len(after))
		fmt.Fprintln(out, "　　还留在「未索引」的那些，是 transcript 不在任何登记源根里（被清理、在别的机器上，或所在源已停用——启用后可救回）。")
	}
	return res
}

// printAdoptFunnel 六级漏斗：注入 → 带归属 → 已索引 → 带片段 → 有新事件 → 采纳。
//
// 为什么非要分级（2026-12-06）：以前只有一行 "注入 124 · 带归属 44 · 不可判定 4 · 采纳 0/4"，
// 读的人第一反应是"模型不用记忆"，而真因是**大部分注入结构上就判不了**（77% 的会话没进索引，
// 钩子 v4 之前连 session 都不传）。每级写明掉多少、为什么掉，缺口才是可执行的。
func printAdoptFunnel(out io.Writer, st store.AdoptStats, days int) {
	l1 := st.Injects
	l2 := st.WithSession
	l3 := st.WithSession - st.NotIndexed
	l4 := st.WithKeys
	l5 := st.WithKeys - st.NoLater
	l6 := st.Adopted
	drop := func(from, to int) string {
		if d := from - to; d > 0 {
			return fmt.Sprintf("−%d", d)
		}
		return "—"
	}
	row := func(step, name string, n int, dropped, why string) {
		fmt.Fprintf(out, "  %-2s %-12s %6d   %-6s %s\n", step, name, n, dropped, why)
	}
	fmt.Fprintf(out, "近 %d 天注入采纳漏斗（%d 行注入日志）：\n\n", days, l1)
	fmt.Fprintf(out, "  %-2s %-12s %6s   %-6s %s\n", "级", "环节", "次数", "掉多少", "为什么掉")
	row("1", "注入总数", l1, "—", "—")
	row("2", "带会话归属", l2, drop(l1, l2), "钩子 v4 之前的记录没有 session（无法判采纳）")
	row("3", "会话已索引", l3, drop(l2, l3), "会话事件不在库里（transcript 已被清理 / 在别的机器上；试 --reindex）")
	row("4", "带判别片段", l4, drop(l3, l4), "注入块没有 id 类片段（只能人工读）")
	row("5", "有新事件", l5, drop(l4, l5), "注入后该会话没有新的 assistant 事件")
	row("6", "采纳", l6, drop(l5, l6), "块里的判别片段没出现在后续回答里")
	fmt.Fprintln(out)
	// 覆盖率 KPI：单独一行。它不是"采纳率的分母"，但它是"为什么判不了"的主因。
	if l2 > 0 {
		fmt.Fprintf(out, "  KPI 覆盖率：带会话归属里 **未索引 %d/%d = %.0f%%**（这些会话的事件根本不在库里）\n",
			st.NotIndexed, l2, 100*float64(st.NotIndexed)/float64(l2))
		if st.NotIndexed > 0 {
			// 不提示就会被当成"采集漏了"：2026-12-17 实测 61 个未索引会话在两个登记源根里一个都没有，
			// 真因是 transcript 在采集前就被清了，--reindex 只能救"还能找到文件"的那部分。
			fmt.Fprintln(out, "  ⤷ 补采一次看能救回多少：`mnemo feedback adopt --reindex`（默认不开 = 零写）")
		}
	} else {
		fmt.Fprintf(out, "  KPI 覆盖率：带会话归属 0/%d —— 钩子没传 `--session`，这条链现在完全测不到\n", l1)
	}
	if l5 > 0 {
		fmt.Fprintf(out, "  **采纳率 %d / %d = %.0f%%**（分母=有判别片段且有新事件）\n", l6, l5, 100*float64(l6)/float64(l5))
	} else {
		fmt.Fprint(out, "  **采纳率 —**：可判定的注入是 0 次（上一级就掉光了，见上面的「为什么掉」）\n")
	}
	if l4 == 0 && l3 > 0 {
		fmt.Fprintln(out, "  ⤷ 有会话却一个判别片段都没有：注入块里没有 id/路径类内容，adopt 结构上判不了。")
	}
}

// printAdoptByHook 各注入时机的对照（只在不过滤时打印）。
//
// 会话开头那次注入天然难被"下次回答"命中（模型还没看任务），每轮注入才谈得上采纳 ——
// 混在一起的采纳率既不能说明模型不爱用记忆，也不能说明注入没用。
func printAdoptByHook(out io.Writer, db *store.DB, since, minAgeMS int64, detail int) {
	type line struct {
		hook              string
		injects, judged   int
		notIndexed, adopt int
	}
	var lines []line
	for _, h := range store.HookNames {
		st, err := db.AdoptStatsOf(since, minAgeMS, 0, h)
		if err != nil {
			return
		}
		if st.Injects == 0 {
			continue
		}
		lines = append(lines, line{h, st.Injects, st.WithKeys - st.NoLater, st.NotIndexed, st.Adopted})
	}
	if len(lines) < 2 {
		return
	}
	fmt.Fprintln(out, "\n按注入时机（`mnemo feedback adopt --hook <时机>` 可只看一个）：")
	for _, l := range lines {
		rate := "—"
		if l.judged > 0 {
			rate = fmt.Sprintf("%.0f%%", 100*float64(l.adopt)/float64(l.judged))
		}
		fmt.Fprintf(out, "  %-14s 注入 %5d · 可判定 %4d · 未索引 %4d · 采纳 %4d（%s）\n",
			l.hook, l.injects, l.judged, l.notIndexed, l.adopt, rate)
	}
}

// adoptSummary30 30 天摘要行：会话归属覆盖率 / 采纳数 / 回退率（对齐 /topics status 做法）。
func adoptSummary30(st store.AdoptStats) string {
	cov := 0.0
	if st.Injects > 0 {
		cov = 100 * float64(st.WithSession) / float64(st.Injects)
	}
	judged := st.WithKeys - st.NoLater
	fallback := 0.0
	if judged > 0 {
		fallback = 100 * float64(judged-st.Adopted) / float64(judged)
	}
	return fmt.Sprintf("30 天摘要：会话归属覆盖率 %.0f%%（%d/%d）· 采纳 %d 次 · 回退率 %.0f%%（未采纳/可判定）",
		cov, st.WithSession, st.Injects, st.Adopted, fallback)
}

// printNoteUsage 打印 per-note 使用表（usage）与 zero-open 清单（滚动 30 天）。
func printNoteUsage(out io.Writer, usage []store.NoteUsageRow, zeroOpen []int64) {
	fmt.Fprintln(out, "\n近 30 天 per-note 使用（usage，派生自 feedback.jsonl → inject_log/adopt）：")
	if len(usage) == 0 {
		fmt.Fprintln(out, "  （窗口内没有带 note:<id> 的注入记录）")
	} else {
		fmt.Fprintf(out, "  %-8s %-12s %-6s %-16s %s\n", "note_id", "usage(注入)", "采纳", "最后采纳", "zero-open")
		zeroSet := map[int64]bool{}
		for _, id := range zeroOpen {
			zeroSet[id] = true
		}
		const maxShow = 20
		show := usage
		if len(show) > maxShow {
			show = show[:maxShow]
		}
		for _, u := range show {
			last := "—"
			if u.LastAdoptedAt > 0 {
				last = time.UnixMilli(u.LastAdoptedAt).Format("01-02 15:04")
			}
			zo := ""
			if zeroSet[u.NoteID] {
				zo = "是"
			}
			fmt.Fprintf(out, "  %-8d %-12d %-6d %-16s %s\n", u.NoteID, u.Injected, u.Adopted, last, zo)
		}
		if len(usage) > maxShow {
			fmt.Fprintf(out, "  … 其余 %d 条见 --json（usage 按注入次数降序）\n", len(usage)-maxShow)
		}
	}
	if len(zeroOpen) == 0 {
		fmt.Fprintln(out, "zero-open 清单（30 天注入 ≥5 且采纳=0）：无")
		return
	}
	parts := make([]string, 0, len(zeroOpen))
	for _, id := range zeroOpen {
		parts = append(parts, fmt.Sprintf("note:%d", id))
	}
	fmt.Fprintf(out, "zero-open 清单（30 天注入 ≥5 且采纳=0）：%s\n", strings.Join(parts, " "))
}

// printNearMiss 打印 near-miss 直方图与自动调参建议行。
func printNearMiss(out io.Writer, rep store.NearMissReport) {
	fmt.Fprintf(out, "\nnear-miss 直方图（窗口内 %d 条；噪声带 0.013~0.016 已忽略 %d 条）：\n",
		rep.Total, rep.IgnoredNoise)
	for _, b := range rep.Buckets {
		fmt.Fprintf(out, "  %-14s %d\n", b.Range, b.Count)
	}
	fmt.Fprintln(out, rep.Suggestion)
}

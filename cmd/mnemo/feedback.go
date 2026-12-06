package main

import (
	"bufio"
	"encoding/json"
	"fmt"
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
			fmt.Fprintf(out, "近 %d 天：召回 %d 次（零命中 %d）· 注入 %d 次 · %d KB\n",
				days, sum.Recalls, sum.ZeroHit, sum.Injects, sum.InjectedB/1024)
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
	var minAge time.Duration
	var asJSON, drain bool
	c := &cobra.Command{
		Use:   "adopt",
		Short: "注入采纳率：注入的内容后来在同一个会话里被复述了吗（零模型、可解释）",
		Long: `统计"注入 → 后续 assistant 事件复述"的比例，按来源（笔记/会话）分层。

  mnemo feedback adopt                # 近 14 天
  mnemo feedback adopt --days 30 --detail 10   # 看具体哪几条被用了、哪几条没被用
  mnemo feedback adopt --json         # 给脚本 / 面板用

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
			st, err := db.AdoptStatsOf(since, minAge.Milliseconds(), detail)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(st)
			}
			if st.Injects == 0 {
				fmt.Fprintf(out, "近 %d 天没有注入记录\n", days)
				return nil
			}
			fmt.Fprintf(out, "近 %d 天注入 %d 次：带会话归属 %d 次 → 所在会话未进索引 %d 次（跳过）· 可判定 %d 次，其中带判别片段 %d 次\n",
				days, st.Injects, st.WithSession, st.NotIndexed, st.WithSession-st.NotIndexed, st.WithKeys)
			if st.NotIndexed > 0 {
				fmt.Fprintf(out, "  （未进索引多为 workflow 子会话：transcript 在 `~/.pi/agent/local/wf/sessions/`，不是登记源根 —— 不进分母）\n")
			}
			if st.WithKeys == 0 {
				fmt.Fprintln(out, "\n没有可判定的注入 —— 需要 harness 传 `mnemo inject --session <id>`（pi 扩展 v4 起会传），且那个会话得先被索引过。")
				return nil
			}
			judged := st.WithKeys - st.NoLater
			if judged > 0 {
				fmt.Fprintf(out, "可判定 %d 次（另 %d 次注入后该会话没有新的 assistant 事件）\n", judged, st.NoLater)
				fmt.Fprintf(out, "**采纳 %d / %d = %.0f%%**\n", st.Adopted, judged, 100*float64(st.Adopted)/float64(judged))
			} else {
				fmt.Fprintf(out, "可判定 0 次（%d 次注入后该会话都没有新 assistant 事件）\n", st.NoLater)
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
			return nil
		},
	}
	f := c.Flags()
	f.IntVar(&days, "days", 14, "看最近几天")
	f.IntVar(&detail, "detail", 0, "列出最近几条明细（0 = 不列）")
	f.DurationVar(&minAge, "min-age", 2*time.Minute, "跳过这么新的注入（同一轮的回复还没落盘）")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	f.BoolVar(&drain, "drain", false, "落库反馈日志（默认也会落，留这个开关只为显式表达）")
	return c
}

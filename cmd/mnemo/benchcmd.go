package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/domain"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// needle 一条自带真值的评测查询（真值由数据本身定义：某个路径只被一个会话碰过）。
type needle struct {
	Q      string `json:"q"`
	Kind   string `json:"kind"` // path | title | error | cmd | nohit | multi
	Expect string `json:"expect_session,omitempty"`
	// ExpectSessions 多证据集的**全部**真值会话（LoCoMo cat1 那类：一个问题的证据
	// 分布在好几个会话里）。与 Expect 二选一；两个都有时并成一组真值（去重）。
	// 有它时 bench eval 额外报 R@k（读到几个真值会话 / 应读几个）。
	ExpectSessions []string `json:"expect_sessions,omitempty"`
	// EvidenceTerms 多证据集的"证据词"（页关键词）：每个真值会话至少要命中其中一个。
	// `bench verify` 靠它在语料变化后复查（会话被删/改写到不再提这个主题 → 真值脏了）。
	EvidenceTerms []string `json:"evidence_terms,omitempty"`
	Source        string   `json:"source,omitempty"` // 出处（事件 id / 路径）
	Note          string   `json:"note,omitempty"`
	// LabelIssue 真值本身有问题（期望会话里没有查询词）→ 不进 hit@k 分母。
	LabelIssue bool `json:"label_issue,omitempty"`
	// LabelReason 为什么摘下它（`mnemo bench label --apply` 复检现库后写回）。
	// 没有这一列的后果：分不清"真值确实脏"和"为了让数字好看而偷偷摘掉"，两者在文件里一模一样。
	LabelReason string `json:"label_reason,omitempty"`
	// Project 这条查询的笔记偏置口径（默认取 --project；单条覆盖用）。
	// 用来衡量"同一句话在两个项目都有笔记时，排序该信谁"（notes-crossproj 集）。
	Project string `json:"project,omitempty"`
	// Facts 注入评测用：这段记忆里"必须能被说出来"的关键事实（零模型子串判）。
	// 只测会话命中率的话，"把整段摘要塞进 800 B"也能满分 —— 那不是我们要的注入。
	Facts []string `json:"expect_facts,omitempty"`
}

// truths 这条查询的全部真值会话（单真值集就是那一个）。
//
// 为什么真值是个**集合**：多证据集的真值本来就多于一个，hit@k 取“命中任意一个”，
// R@k 取“覆盖了几个” —— 两个指标共用同一份真值，不允许各算一套。
func (n needle) truths() []string {
	out := make([]string, 0, len(n.ExpectSessions)+1)
	seen := map[string]bool{}
	for _, s := range append([]string{n.Expect}, n.ExpectSessions...) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func benchCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "bench",
		Short: "离线评测：从历史数据造评测集 + 跑召回",
	}
	c.AddCommand(calibrateCmd(), benchVerifyCmd(), contaminateCmd(), benchNeedlesCmd(), benchEvalCmd(), benchMemoryCmd(), benchMemoryGenCmd(),
		benchDocCmd(), benchDeepCmd(), benchDistillCmd(), benchTitlefitCmd(), benchScheduleCmd(), benchSweepCmd(),
		benchInjectCmd(), benchRelSetCmd(), benchLabelCmd(), benchFactlaneCmd(), benchReflectCmd())
	return c
}

// ---- 造评测集 ----

func benchNeedlesCmd() *cobra.Command {
	var (
		dbPath, outPath string
		paths, titles   int
		errorsN, cmdsN  int
		noHitN          int
		seed            int64
		profile         string
		only            string
		multi           bool
	)
	c := &cobra.Command{
		Use:   "needles",
		Short: "从现有历史生成自带真值的评测集（模板来自域包 needles.templates）",
		Long: `从现有历史生成自带真值的评测集。

生成哪几类片段由**域包**决定（默认 zh-coding 的 path/title/error/cmd/nohit）：
  mnemo domain show zh-coding          # 看 needles.templates
  mnemo domain new mydomain            # 换域：复制包再改模板
  mnemo bench needles --only path,cmd  # 只造这几类

已实现的模板：` + strings.Join(templateNames(), " / ") + `

域包里写了本二进制不支持的模板名 → 直接报错（不静默跳过：那意味着这个域少了一类评测）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rnd := rand.New(rand.NewSource(seed))

			// 模板列表来自域包（数据驱动）；--only 用于临时收窄
			pack, err := domain.Load(domain.Resolve(profile, metaOr(db, "domain")))
			if err != nil {
				return err
			}
			tmpl := pack.Needles.Templates
			if len(tmpl) == 0 {
				tmpl = templateNames() // 包里没写 = 全上（向后兼容）
			}
			if only != "" {
				tmpl = nil
				for _, x := range strings.Split(only, ",") {
					tmpl = append(tmpl, strings.TrimSpace(x))
				}
			}
			counts := map[string]int{
				"path": paths, "title": titles, "error": errorsN, "cmd": cmdsN, "nohit": noHitN,
			}
			var set []needle
			if multi {
				// 多证据集走另一条生成路（素材是页，不是事件片段），与模板无关。
				got, err := genMultiNeedles(db)
				if err != nil {
					return fmt.Errorf("生成多证据集：%w", err)
				}
				if len(got) == 0 {
					return fmt.Errorf("库里的页没有可用的多证据素材（需要 2~6 个成员、且成员会话里出现该页关键词）")
				}
				set = got
				tmpl = nil
			}
			for _, name := range tmpl {
				t, ok := needleTemplates[name]
				if !ok {
					return fmt.Errorf("域包 %s 里的 needle 模板 %q 本二进制不支持（可用：%s）",
						pack.Name, name, strings.Join(templateNames(), ", "))
				}
				n := counts[name]
				if n <= 0 {
					continue
				}
				got, err := t.Gen(db, rnd, n)
				if err != nil {
					return fmt.Errorf("生成 %s 类：%w", name, err)
				}
				set = append(set, got...)
			}

			f, err := os.Create(outPath)
			if err != nil {
				return err
			}
			defer f.Close()
			w := bufio.NewWriter(f)
			enc := json.NewEncoder(w)
			for _, n := range set {
				if err := enc.Encode(n); err != nil {
					return err
				}
			}
			if err := w.Flush(); err != nil {
				return err
			}
			got := map[string]int{}
			for _, n := range set {
				got[n.Kind]++
			}
			fmt.Fprintf(cmd.OutOrStdout(), "域包：%s（模板 %s）\n", pack.Name, strings.Join(tmpl, "/"))
			fmt.Fprintf(cmd.OutOrStdout(), "生成 %d 条 → %s\n分类：%v\n", len(set), outPath, got)
			if multi {
				var n int
				sum := 0
				for _, x := range set {
					n++
					sum += len(x.ExpectSessions)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "多证据集：%d 条查询 · 平均 %.1f 个真值会话（R@8 的分母是覆盖率，不是命中率）\n",
					n, float64(sum)/float64(n))
				fmt.Fprintln(cmd.OutOrStdout(), "下一步：mnemo bench eval --set "+outPath+"（看表格里的 R@8 列）")
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), "下一步：mnemo bench verify --set "+outPath+"（污染检查：真值是否唯一）")
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&outPath, "out", "/tmp/mnemo-needles.jsonl", "输出文件")
	c.Flags().IntVar(&paths, "paths", 300, "路径类条数")
	c.Flags().IntVar(&titles, "titles", 300, "标题类条数")
	c.Flags().IntVar(&errorsN, "errors", 150, "报错类条数")
	c.Flags().IntVar(&cmdsN, "cmds", 150, "命令类条数")
	c.Flags().IntVar(&noHitN, "nohit", 50, "未命中负例条数")
	c.Flags().Int64Var(&seed, "seed", 1, "随机种子")
	c.Flags().StringVar(&profile, "domain", "", "用哪个域包的模板（默认取 meta.domain）")
	c.Flags().StringVar(&only, "only", "", "只造这几类（逗号分隔，覆盖域包的模板列表）")
	c.Flags().BoolVar(&multi, "multi", false,
		"造多证据集（真值分布在多个会话：expect_sessions），素材取 pages 的成员会话，每页一条")
	return c
}

// benchVerifyCmd 污染检查：每条查询"应该出现在几个会话里"由 kind 决定。
//
// 为什么是独立命令而不是生成时顺手跑：语料会变（新的开发会话会把出题文本带进来），
// 已经落盘的集合**也要能重新检查** —— 这正是 §40 那次假反转的直接原因。
// labelIssueCount 这套集里有多少条"真值不唯一"（sweep 用：只警告不改数据）。
//
// 读不出集/查不了库都返回 0：sweep 的主职是跑评测，不该因为体检失败而整体失败。
func labelIssueCount(db *store.DB, setPath string) (bad, total int) {
	cases, err := readNeedles(setPath)
	if err != nil || len(cases) == 0 {
		return 0, 0
	}
	res, err := VerifySet(db, cases, evalExcludes("bench/golden/exclude-sessions.txt"))
	if err != nil {
		return 0, 0
	}
	for _, r := range res {
		if !r.OK {
			bad++
		}
	}
	return bad, len(res)
}

func benchVerifyCmd() *cobra.Command {
	var dbPath, setPath string
	var asJSON, mark, appendExcl bool
	var excludeFile string
	c := &cobra.Command{
		Use:   "verify",
		Short: "污染检查：确认评测集里每条查询的真值仍然唯一（或应 0 命中）",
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
			res, err := VerifySet(db, cases, evalExcludes(excludeFile))
			if err != nil {
				return err
			}
			bad := 0
			for _, r := range res {
				if !r.OK {
					bad++
				}
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{"total": len(res), "bad": bad, "cases": res})
			}
			fmt.Fprintf(out, "%s：%d 条，问题 %d 条\n", setPath, len(res), bad)
			// 分母可信度：label_issue 的 reason 是"真值确实脏"与"被偷偷摘掉"的唯一区别。
			if miss := labelIssueMissingReason(cases); miss > 0 {
				fmt.Fprintf(out, "⚠ %d 条 label_issue 没有 reason（`mnemo bench label --set %s --apply` 可批量补）\n",
					miss, setPath)
			}
			shown := 0
			for _, r := range res {
				if r.OK {
					continue
				}
				if shown >= 20 {
					fmt.Fprintf(out, "…（还有 %d 条，用 --json 看全部）\n", bad-shown)
					break
				}
				fmt.Fprintf(out, "  ✗ [%s] %s\n      %s\n", r.Kind, truncRunes(r.Query, 60), r.Reason)
				shown++
			}
			if bad > 0 {
				// 最直接的修法：把"多出来的会话"加进排除表（不用改代码、不用重生成集）。
				// 2026-12-01 之前这里是纯人工：看数字不对 → 翻库找 id → 手编辑排除表。
				var cands []string
				seen := map[string]bool{}
				for _, r := range res {
					if r.OK {
						continue
					}
					for _, sid := range excludeCandidates(r) {
						if !seen[sid] {
							seen[sid] = true
							cands = append(cands, sid)
						}
					}
				}
				if len(cands) > 0 {
					fmt.Fprintf(out, "\n可加进排除表的多余会话 %d 个（新→旧；最新的一般就是刚写文档那个）：\n", len(cands))
					for _, line := range sessionBriefLines(db, cands) {
						fmt.Fprintln(out, "  "+line)
					}
					if appendExcl {
						added, err := appendExcludeFile(excludeFile, cands)
						if err != nil {
							return fmt.Errorf("写排除表 %s: %w", excludeFile, err)
						}
						fmt.Fprintf(out, "已追加 %d 个到 %s（备份 %s.bak），重跑 `mnemo bench verify --set %s` 复核\n",
							len(added), excludeFile, excludeFile, setPath)
						return nil
					}
					fmt.Fprintf(out, "  一条命令补：mnemo bench verify --set %s --append-excludes\n", setPath)
				}
			}
			if bad > 0 && mark {
				// 写回 label_issue：这些查询的真值本身不唯一（同一个路径被上百个会话提到），
				// 留着只会把"合法命中"算成漏召回 —— 先把它们从分母里摘掉，才能看清真实水平。
				// 先备份：golden 集是唯一的真值来源，写坏了没法恢复。
				raw, err := os.ReadFile(setPath)
				if err != nil {
					return err
				}
				if err := os.WriteFile(setPath+".bak", raw, 0o644); err != nil {
					return err
				}
				badQ := map[string]bool{}
				for _, r := range res {
					if !r.OK {
						badQ[r.Query] = true
					}
				}
				cases2, err := readNeedles(setPath)
				if err != nil {
					return err
				}
				f, err := os.Create(setPath)
				if err != nil {
					return err
				}
				w := bufio.NewWriter(f)
				enc := json.NewEncoder(w)
				marked := 0
				for _, cs := range cases2 {
					if badQ[cs.Q] {
						cs.LabelIssue = true
						marked++
					}
					if err := enc.Encode(cs); err != nil {
						f.Close()
						return err
					}
				}
				if err := w.Flush(); err != nil {
					f.Close()
					return err
				}
				f.Close()
				fmt.Fprintf(out, "已标记 %d 条为 label_issue（备份 %s.bak）\n", marked, setPath)
				fmt.Fprintln(out, "下一步：mnemo bench eval --set "+setPath+"（分母已修正）")
				return nil
			}
			if bad > 0 {
				return fmt.Errorf("%d 条查询的真值不唯一（加 --mark 标成 label_issue，从分母里摘掉）", bad)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&setPath, "set", "bench/golden/needles-950.jsonl", "评测集")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	c.Flags().BoolVar(&mark, "mark", false, "把问题条目写回 label_issue（先备份 .bak）")
	c.Flags().BoolVar(&appendExcl, "append-excludes", false,
		"把「多出来的会话」追加进排除表（先备份 .bak；与 --mark 二选一：前者补口径，后者摘分母）")
	c.Flags().StringVar(&excludeFile, "exclude-file", "bench/golden/exclude-sessions.txt",
		"排除的出题会话（一行一个 id；不算进污染计数）")
	return c
}

// pickSnippet 从原文里挑一段"像查询"的片段。
func pickSnippet(text, kind string) string {
	lines := strings.Split(text, "\n")
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if len(ln) < 24 || len(ln) > 160 {
			continue
		}
		if kind == "error" && !strings.ContainsAny(ln, ":") {
			continue
		}
		return ln
	}
	return ""
}

// ---- 跑评测 ----

func benchEvalCmd() *cobra.Command {
	var (
		dbPath, setPath string
		excludeSince    string
		evalExclFile    string
		showMiss        int
		diagnose        bool
		outPath         string
		mode            string
		project         string
		save            bool
		allowLive       bool
	)
	c := &cobra.Command{
		Use:   "eval",
		Short: "在自带真值的评测集上跑召回，报 hit@k / MRR / 假阳性",
		RunE: func(cmd *cobra.Command, _ []string) error {
			set, err := readNeedles(setPath)
			if err != nil {
				return err
			}
			if err := guardLiveDB(cmd, dbPath, allowLive); err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			since, err := parseSince(excludeSince)
			if err != nil {
				return err
			}
			// 出题/分析会话自己会把评测查询原样写进正文（写报告、贴清单都会），
			// 于是"哪个会话提到这句查询"的第一名永远是它们。排除表与 verify 同一份口径。
			excl := evalExcludes(evalExclFile)
			rc := retrieve.New(db)
			retrieve.ResetRerankDegraded()      // 每集从 0 数：跨集累计没法判断"这组数字可不可信"
			retrieve.ResetRerankRemoteBlocked() // 同上（外发闸被拦的次数也要逐集归零）

			type agg struct {
				n, h1, h3, h8, fp int
				rrSum             float64
				// R@8 多证据覆盖：nR8 是“带多个真值的条目数”，r8Sum 是逐条的覆盖比例之和。
				// 分母只算多真值条目 —— 单真值条目上它恒等于 hit@8，掺进平均数只会稀释信号。
				nR8, r8Sum  float64
				lats        []int
				diag        map[string]int // 漏召归因（--diagnose）
				diagSamples []string
			}
			// 归因三类：修法完全不同，所以必须分开数。
			//   beyond_k     —— 正确会话进了候选池，只是排在 k 之后（排序问题）
			//   dropped_gate —— 该会话实词覆盖 ≥50% 却连候选池都没进（闸门/候选深度/截断）
			//   semantic_gap —— 覆盖本身就 <50%（库里没这么说，词面手段到顶）
			diagNote := func(a *agg, cls, line string) {
				if a.diag == nil {
					a.diag = map[string]int{}
				}
				a.diag[cls]++
				if len(a.diagSamples) < 3 {
					a.diagSamples = append(a.diagSamples, fmt.Sprintf("    [%s] %s", cls, line))
				}
			}
			stats := map[string]*agg{}
			var misses []string
			var skipped, labelIssue int

			for _, nd := range set {
				truths := nd.truths()
				// 没有真值的条目（如 slices.jsonl 的事实型基线）不进 hit@k 统计，
				// 但也不能让 [:8] 直接 panic —— 缺真值的集合只能自己另算指标。
				// note_nohit 例外：它没有真值，但要比「笔记是否被误召」。
				if nd.Kind != "nohit" && nd.Kind != "note_nohit" && len(truths) == 0 {
					skipped++
					continue
				}
				if nd.LabelIssue {
					labelIssue++
					continue
				}
				a := stats[nd.Kind]
				if a == nil {
					a = &agg{}
					stats[nd.Kind] = a
				}
				// NoLog：评测查询不是"用户真的在问" —— 写进 query_log 会污染
				// `mnemo feedback` 的零命中分析，还会被 NoteHits/promoteNotesByFeedback
				// 当成"笔记被真实命中过"（2026-11-27 实测：库里 93% 的 query_log 是评测题）。
				// 单条的 project 覆盖全局 --project：跨项目易混集每题挂在自己的项目上，
				// 否则一次只能测一个项目。
				pj := project
				if nd.Project != "" {
					pj = nd.Project
				}
				hits, st, err := rc.Recall(cmd.Context(), nd.Q, retrieve.Options{
					Limit: 8, Snippet: 480, ExcludeSince: since, Mode: mode, Exclude: excl, NoLog: true,
					Project: pj})
				if err != nil {
					return err
				}
				a.n++
				a.lats = append(a.lats, st.LatencyMS)
				if nd.Kind == "note_nohit" {
					// 笔记集的假阳性口径不同：175k 事件的库里任何一句话都能命中事件，
					// 所以这里只数「不该被笔记接口（笔记路）抢先」的那一次。
					for _, h := range hits {
						if strings.HasPrefix(h.SessionID, "note:") {
							a.fp++
							break
						}
					}
					continue
				}
				if nd.Kind == "nohit" {
					if len(hits) > 0 {
						a.fp++
					}
					continue
				}
				rank := 0
				for i, h := range hits {
					if containsStr(truths, h.SessionID) {
						rank = i + 1
						break
					}
				}
				// 多证据覆盖：前 8 里读到了几个真值会话。
				gotIDs := make(map[string]bool, len(hits))
				for _, h := range hits {
					gotIDs[h.SessionID] = true
				}
				if len(truths) > 1 {
					got := 0
					for _, t := range truths {
						if gotIDs[t] {
							got++
						}
					}
					a.nR8++
					a.r8Sum += float64(got) / float64(len(truths))
				}
				// 归因**逐条真值**、且**不管头部有没有命中**：
				// 多证据集的缺口常常是"5 条真值里只进 2 条"，只在 rank==0 时归因就看不见那 3 条
				// （2026-12-01 实测：R@8 0.88 时漏 13 条，旧口径只归因出 8 条）。
				if diagnose {
					for _, truth := range truths {
						if gotIDs[truth] {
							continue
						}
						nd.Expect = truth
						cls, detail := diagnoseMiss(cmd.Context(), rc, nd, since, mode, excl)
						diagNote(a, cls, fmt.Sprintf("%-34s %s %s", truncRunes(nd.Q, 32), truncRunes(truth, 8), detail))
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
					if len(misses) < showMiss {
						// 期望会话可能是笔记的伪会话 ID（note:<id>，6~8 字符）：不能直接 nd.Expect[:8]
						// 多证据集只报共几条真值（逐条列出来会把终端塞满）
						tag := truncRunes(truths[0], 8)
						if len(truths) > 1 {
							tag = fmt.Sprintf("%s+%d", tag, len(truths)-1)
						}
						misses = append(misses, fmt.Sprintf("%-6s %-46s → %s", nd.Kind, truncRunes(nd.Q, 44), tag))
					}
				}
			}

			if skipped > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "跳过 %d 条没有 expect_session 的条目（hit@k 无从计算）\n", skipped)
			}
			if labelIssue > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "跳过 %d 条已标注 label_issue 的条目（真值本身有问题，不进分母）\n", labelIssue)
			}
			// 重排被"外发闸"拦下 = 本组数字同样等于"关重排"，但原因不同（地址指向远端且没开外发）。
			// 与"服务超时"分开报：一个改地址/开开关，一个去看服务。
			if b := retrieve.RerankRemoteBlocked(); b > 0 {
				fmt.Fprintf(cmd.OutOrStdout(),
					"⚠ 重排被拦 %d 次（MNEMO_RERANK_URL 指向非本机，且 MNEMO_RERANK_REMOTE≠1 → 一个包都没发）：本组数字等于“关重排”\n", b)
			}
			// 重排降级 = 这组数字是"关掉重排"的数，不是"重排没帮上忙"（纪律 #2 的量化版）。
			if d := retrieve.RerankDegraded(); d > 0 {
				fmt.Fprintf(cmd.OutOrStdout(),
					"⚠ 重排降级 %d 次（服务超时/不可用 → 放行原顺序）：本组数字等于“关重排”，先看 `bash ~/.pi/agent/local/reranker-ctl.sh status`\n", d)
			}
			lines := []string{"| 类别 | n | hit@1 | hit@3 | hit@8 | R@8 | MRR | 假阳性 | p50/p95 ms |", "|---|---|---|---|---|---|---|---|---|"}
			var keys []string
			for k := range stats {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			tot := &agg{}
			// r8frac 落库用的覆盖率（单真值集返回 0，靠 R8Set=false 区分）
			r8frac := func(a *agg) float64 {
				if a.nR8 == 0 {
					return 0
				}
				return a.r8Sum / a.nR8
			}
			// r8 多证据覆盖率；没有多真值条目时给 "-"（分母 0 不是 0 分）
			r8 := func(a *agg) string {
				if a.nR8 == 0 {
					return "-"
				}
				return fmt.Sprintf("%.2f", a.r8Sum/a.nR8)
			}
			for _, k := range keys {
				a := stats[k]
				tot.n += a.n
				tot.h1 += a.h1
				tot.h3 += a.h3
				tot.h8 += a.h8
				tot.fp += a.fp
				tot.rrSum += a.rrSum
				tot.nR8 += a.nR8
				tot.r8Sum += a.r8Sum
				tot.lats = append(tot.lats, a.lats...)
				mrr := 0.0
				if a.n > 0 {
					mrr = a.rrSum / float64(a.n)
				}
				lines = append(lines, fmt.Sprintf("| %s | %d | %d | %d | %d | %s | %.2f | %d/%d | %d/%d |", k, a.n,
					a.h1, a.h3, a.h8, r8(a), mrr, a.fp, a.n, pct50(a.lats), pct95(a.lats)))
			}
			if diagnose {
				out := cmd.OutOrStdout()
				fmt.Fprintln(out, "\n漏召归因（只统计没进前 8 的条目）：")
				// 合计先算：kind 行的 diag 只在有漏召时才建，不能拿 tot 直接判空。
				total := map[string]int{}
				for _, k := range keys {
					for cls, v := range stats[k].diag {
						total[cls] += v
					}
				}
				if len(total) == 0 {
					fmt.Fprintln(out, "  （没有漏召）")
				} else {
					fmt.Fprint(out, "  合计：")
					for _, cls := range []string{"beyond_k", "dropped_gate", "semantic_gap"} {
						if total[cls] > 0 {
							fmt.Fprintf(out, "%s=%d ", cls, total[cls])
						}
					}
					fmt.Fprintln(out)
				}
				for _, k := range keys {
					a := stats[k]
					if len(a.diag) == 0 {
						continue
					}
					fmt.Fprintf(out, "  %s：", k)
					for _, cls := range []string{"beyond_k", "dropped_gate", "semantic_gap"} {
						if a.diag[cls] > 0 {
							fmt.Fprintf(out, "%s=%d ", cls, a.diag[cls])
						}
					}
					fmt.Fprintln(out)
					for _, line := range a.diagSamples {
						fmt.Fprintln(out, line)
					}
				}
			}

			if tot.n > 0 {
				lines = append(lines, fmt.Sprintf("| **合计** | %d | %d | %d | %d | %s | %.2f | %d/%d | %d/%d |", tot.n,
					tot.h1, tot.h3, tot.h8, r8(tot), tot.rrSum/float64(tot.n), tot.fp, tot.n, pct50(tot.lats), pct95(tot.lats)))
			}
			text := strings.Join(lines, "\n")
			fmt.Fprintln(cmd.OutOrStdout(), text)
			if save {
				// 落库供 doctor 对照（成绩过期与否比"分数好不好看"更需要被看见）
				rowsToSave := make([]store.BenchResult, 0, len(keys)+1)
				add := func(k string, a *agg) {
					mrr := 0.0
					if a.n > 0 {
						mrr = a.rrSum / float64(a.n)
					}
					rowsToSave = append(rowsToSave, store.BenchResult{
						Kind: k, N: a.n, Hit1: a.h1, Hit3: a.h3, Hit8: a.h8, MRR: mrr,
						FP: a.fp, P50MS: pct50(a.lats), P95MS: pct95(a.lats),
						R8: r8frac(a), R8Set: a.nR8 > 0, Project: project,
					})
				}
				for _, k := range keys {
					add(k, stats[k])
				}
				if diagnose {
					out := cmd.OutOrStdout()
					fmt.Fprintln(out, "\n漏召归因（只统计没进前 8 的条目）：")
					for _, k := range append(keys, "合计") {
						a := stats[k]
						if k == "合计" {
							a = tot
						}
						if a == nil || len(a.diag) == 0 {
							continue
						}
						fmt.Fprintf(out, "  %s：", k)
						for _, cls := range []string{"beyond_k", "dropped_gate", "semantic_gap"} {
							if a.diag[cls] > 0 {
								fmt.Fprintf(out, "%s=%d ", cls, a.diag[cls])
							}
						}
						fmt.Fprintln(out)
						for _, line := range a.diagSamples {
							fmt.Fprintln(out, line)
						}
					}
				}

				if tot.n > 0 {
					add("合计", tot)
				}
				var sessionsAt int
				_ = db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessionsAt)
				// set_path 统一成绝对路径：历史记录就是这么存的（早期一直是绝对路径），
				// 混着存会让同一套集在 doctor / 趋势页里变成两行（同名、互为“旧成绩”）。
				absSet := setPath
				if p, aerr := filepath.Abs(setPath); aerr == nil {
					absSet = p
				}
				if err := db.SaveBenchResults(absSet, effectiveTierOf(db), mode, rowsToSave, sessionsAt); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "落库失败（不影响本次结果）：%v\n", err)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "已落库：%s（tier=%s）\n", setPath, effectiveTierOf(db))
					// 再追加一行历史（趋势页的火花线读它）。合计行不参与就不记。
					if diagnose {
						out := cmd.OutOrStdout()
						fmt.Fprintln(out, "\n漏召归因（只统计没进前 8 的条目）：")
						for _, k := range append(keys, "合计") {
							a := stats[k]
							if k == "合计" {
								a = tot
							}
							if a == nil || len(a.diag) == 0 {
								continue
							}
							fmt.Fprintf(out, "  %s：", k)
							for _, cls := range []string{"beyond_k", "dropped_gate", "semantic_gap"} {
								if a.diag[cls] > 0 {
									fmt.Fprintf(out, "%s=%d ", cls, a.diag[cls])
								}
							}
							fmt.Fprintln(out)
							for _, line := range a.diagSamples {
								fmt.Fprintln(out, line)
							}
						}
					}

					if tot.n > 0 {
						tr := store.BenchTrend{
							At:       time.Now().Format("2006-01-02T15:04"),
							Set:      filepath.Base(setPath),
							Tier:     effectiveTierOf(db),
							Mode:     mode,
							Score:    fmt.Sprintf("%d/%d/%d", tot.h1, tot.h3, tot.h8),
							N:        tot.n,
							MRR:      tot.rrSum / float64(tot.n),
							R8:       r8frac(tot),
							R8Set:    tot.nR8 > 0,
							Project:  project,
							Sessions: sessionsAt,
						}
						if err := store.AppendBenchTrend(dataRoot(), tr); err != nil {
							fmt.Fprintf(cmd.ErrOrStderr(), "趋势历史没写进去（不影响本次结果）：%v\n", err)
						}
					}
				}
			}
			if len(misses) > 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "\n漏召回样例：")
				for _, m := range misses {
					fmt.Fprintln(cmd.OutOrStdout(), "  "+m)
				}
			}
			if outPath != "" {
				return os.WriteFile(outPath, []byte(text+"\n"), 0o644)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&setPath, "set", "/tmp/mnemo-needles.jsonl", "评测集")
	c.Flags().StringVar(&excludeSince, "exclude-since", "", "只召回早于该时间的会话")
	c.Flags().StringVar(&evalExclFile, "exclude-file", "bench/golden/exclude-sessions.txt",
		"要排除的出题会话（一行一个 id；与 bench verify 同一份口径）")
	c.Flags().IntVar(&showMiss, "show-miss", 10, "打印多少条漏召回样例")
	c.Flags().BoolVar(&diagnose, "diagnose", false, "对每条漏召归因：名次靠后 / 覆盖够却没进池 / 词面不匹配（多跑一次 limit=40）")
	c.Flags().StringVar(&outPath, "out", "", "把结果表写到文件")
	c.Flags().StringVar(&mode, "mode", "", "按哪个 mode 评测（fix/orient 才会带上 pro 档向量路）")
	// 线上（CLI / MCP / inject）都用 currentProject(cwd)，而 bench 长期用 Project="" ——
	// 实测差异是真的：notes-20 hit@1 中性 9、project=mnemo 时 **7**（笔记偏置把别的笔记顶上来）。
	// 默认取线上同一口径；想复现旧口径传 `--project=""`。
	c.Flags().StringVar(&project, "project", currentProject(""),
		"笔记排序偏向的项目（默认与线上同源：cwd 的目录名；传空串 = 旧 bench 口径）")
	c.Flags().BoolVar(&save, "save", false, "把结果落库（doctor 会拿它和库里现状对照，判断成绩是否过期）")
	c.Flags().BoolVar(&allowLive, "allow-live", false, "允许在活库上量（默认拦：活库的页/卡重建与当前会话会让同一套集差 0.04）")
	return c
}

func readNeedles(path string) ([]needle, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []needle
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var n needle
		if err := json.Unmarshal([]byte(line), &n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, sc.Err()
}

func pct50(v []int) int { return percentile(v, 0.5) }
func pct95(v []int) int { return percentile(v, 0.95) }

func percentile(v []int, p float64) int {
	if len(v) == 0 {
		return 0
	}
	s := append([]int(nil), v...)
	sort.Ints(s)
	return s[min(len(s)-1, int(float64(len(s)-1)*p))]
}

var _ = time.Now
var _ = sql.ErrNoRows

// benchScheduleCmd 登记"定期评测"：由 maintain 顺带触发（每 N 天一次）。
//
// 为什么不装定时任务：本项目零常驻、零系统计划任务（见 docs/保鲜自动化.md）。
// 登记的是**意图**（哪套集、多久一次），执行挂在已有的保鲜入口上。
func benchScheduleCmd() *cobra.Command {
	var dbPath, setPath string
	var days int
	var off bool
	c := &cobra.Command{
		Use:   "schedule",
		Short: "登记定期评测：每 N 天由 maintain 顺手跑一次并落库（--off 取消）",
		Long: `登记之后，` + "`mnemo maintain`" + `（inject/mcp 会顺带触发）在到期时**后台**跑一次
` + "`bench eval --save`" + `，成绩落库；doctor 会拿它和库现状对照，判断"成绩是否过期"。

  mnemo bench schedule --set bench/golden/needles-950.jsonl   # 默认每 7 天
  mnemo bench schedule --set … --days 14
  mnemo bench schedule --off                                  # 取消

⚠ 路径要写**绝对路径或相对当前目录的路径**（维护进程的 cwd 不一定是你现在的目录）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if off {
				if err := db.MetaSet("eval_set", ""); err != nil {
					return err
				}
				fmt.Fprintln(out, "已取消定期评测")
				return nil
			}
			if setPath == "" {
				return fmt.Errorf("要 --set <评测集路径>（或 --off 取消）")
			}
			abs, err := filepath.Abs(setPath)
			if err != nil {
				return err
			}
			info, err := os.Stat(abs)
			if err != nil {
				return fmt.Errorf("评测集不存在：%s（用绝对路径，维护进程的 cwd 不一定和现在一样）", abs)
			}
			// 允许登记**目录**：weekly 一次跑完全量评测集（maintain 会用 bench sweep 展开）
			kind := "这一套"
			if info.IsDir() {
				files, err := sweepSets(abs)
				if err != nil || len(files) == 0 {
					return fmt.Errorf("%s 里没有 *.jsonl", abs)
				}
				kind = fmt.Sprintf("这 %d 套", len(files))
			}
			if err := db.MetaSet("eval_set", abs); err != nil {
				return err
			}
			if err := db.MetaSet("eval_days", fmt.Sprint(days)); err != nil {
				return err
			}
			if info.IsDir() {
				fmt.Fprintf(out, "已登记：每 %d 天跑一次目录 %s（%s，由 maintain 顺带触发）\n", days, abs, kind)
			} else {
				fmt.Fprintf(out, "已登记：每 %d 天跑一次 %s（由 maintain 顺带触发）\n", days, abs)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&setPath, "set", "", "评测集路径（建议绝对路径）")
	f.IntVar(&days, "days", 7, "间隔天数")
	f.BoolVar(&off, "off", false, "取消登记")
	return c
}

// benchSweepCmd 把一个目录里的评测集依次跑一遍（`bench schedule --set <目录>` 用）。
//
// 为什么需要它：替代判据要"每周看全量评测集有没有漂"，而一条 `bench eval` 只跑一套。
// 每周手跑一遍八套是"靠人记"的事（实测：11-24 / 11-26 各跑一次之后 trend 就断了），
// 所以让 maintain 到期自动跑整个目录。
//
// 为什么逐集起子命令而不是内部调一遍：与 injectbench 同一个理由 —— 测的必须是
// 用户/维护真正走的那条路（`bench eval` 的参数解析、--save、档位闸门都在里面）。
// 代价：每集多一次进程启动（几十毫秒），一周一次，可以忽略。
func benchSweepCmd() *cobra.Command {
	var dbPath, dir string
	var save bool
	var quiet bool
	c := &cobra.Command{
		Use:   "sweep",
		Short: "把一个目录里的评测集依次跑一遍（配合 bench schedule --set <目录>）",
		Long: `把一个目录里的评测集依次跑一遍。

  mnemo bench sweep --dir bench/golden --save     # 所有评测集全跑一遍并落库
  mnemo bench schedule --set "$PWD/bench/golden"  # 登记成"每周由 maintain 自动跑"

每集走的是 ` + "`bench eval --set <文件> --save`" + ` 同一条路，它不是"另一种评测"。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if dir == "" {
				return fmt.Errorf("要 --dir <目录>（里面放 *.jsonl）")
			}
			abs, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			files, err := sweepSets(abs)
			if err != nil {
				return err
			}
			if len(files) == 0 {
				return fmt.Errorf("%s 里没有 *.jsonl", abs)
			}
			out := cmd.OutOrStdout()
			// 先数一遍"真值不唯一"的条数：那种集的 hit@k 是坏的（分母里混着合法命中），
			// 看着像"这套集退步了"，其实是标注问题。2026-11-29 发现 queries.jsonl 27/27 条都这样。
			// 只警告不标：改评测集是人的决定，`bench verify --mark` 才是动手的那一步。
			var vdb *store.DB
			if opened, err := store.OpenRead(dbPath); err == nil {
				vdb = opened
				defer vdb.Close()
			}
			failed := 0
			for _, f := range files {
				if vdb != nil {
					if bad, total := labelIssueCount(vdb, f); bad > 0 {
						fmt.Fprintf(out, "%-24s ⚠ %d/%d 条真值不唯一（hit@k 不可信；mnemo bench verify --set %s --mark）\n",
							filepath.Base(f), bad, total, f)
					}
				}
				args := []string{"bench", "eval", "--db", dbPath, "--set", f}
				if save {
					args = append(args, "--save")
				}
				var buf strings.Builder
				sub := rootCmd()
				sub.SetOut(&buf)
				sub.SetErr(&buf)
				sub.SetArgs(args)
				if err := sub.ExecuteContext(cmd.Context()); err != nil {
					failed++
					fmt.Fprintf(out, "%-24s 失败：%v\n", filepath.Base(f), err)
					continue
				}
				line := sweepTotalLine(buf.String())
				if quiet {
					continue
				}
				if line == "" {
					fmt.Fprintf(out, "%-24s 跑完（没有合计行：这套集可能没有真值）\n", filepath.Base(f))
					continue
				}
				fmt.Fprintf(out, "%-24s %s\n", filepath.Base(f), line)
			}
			if failed > 0 {
				return fmt.Errorf("%d/%d 套集失败（看上面每集的原因）", failed, len(files))
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&dir, "dir", "", "评测集目录（绝对或相对当前目录）")
	f.BoolVar(&save, "save", false, "把每套结果落库（doctor 与 /trend 用它）")
	f.BoolVar(&quiet, "quiet", false, "只报错，不逐集打印合计")
	return c
}

// sweepSets 列出要跑哪些评测集。
//
// 优先读目录里的 `eval-sets.txt`（一行一个文件名）：bench/golden 里混着**别的子命令**用的集
// （`slices` 没有真值、`inject-notes` 是 bench inject 的守卫），全跑一遍只会往
// bench_results 里塞没有意义的行，还会让 /trend 多出两条不参与 hit@k 的"成绩"。
// 没有清单就退化成"目录下所有 *.jsonl"（别人克隆下来没这个文件也能跑）。
func sweepSets(dir string) ([]string, error) {
	manifest := filepath.Join(dir, "eval-sets.txt")
	if data, err := os.ReadFile(manifest); err == nil {
		var out []string
		for _, line := range strings.Split(string(data), "\n") {
			name := strings.TrimSpace(line)
			if name == "" || strings.HasPrefix(name, "#") {
				continue
			}
			f := filepath.Join(dir, name)
			if !strings.HasSuffix(name, ".jsonl") {
				f += ".jsonl"
			}
			if _, err := os.Stat(f); err != nil {
				continue // 清单里有、本机没有的集跳过（别人克隆下来常常缺真机集）
			}
			out = append(out, f)
		}
		return out, nil
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	return matches, nil
}

// sweepTotalLine 从 `bench eval` 的输出里取"合计"那一行（逐题输出一律不看：会污染语料）。
func sweepTotalLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "合计") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// diagnoseMiss 给一条漏召归因。三类（修法完全不同）：
//
//	beyond_k     正确会话进了候选池，只是排在 k 之后   → 排序问题
//	dropped_gate 实词覆盖 ≥50% 却连候选池都没进        → 闸门/候选深度/长事件截断
//	semantic_gap 覆盖本身就 <50%                        → 库里没这么说，词面手段到顶
//
// 判据用的是跟召回同一套口径（retrieve.ContentTerms / Recaller.Coverage），
// 否则归因和实际闸门会对不上：那比不给归因更糟。
func diagnoseMiss(ctx context.Context, rc *retrieve.Recaller, nd needle, since int64, mode string, excl []string) (string, string) {
	// 深查一次：把候选池放到 40 名，看正确会话到底在不在池里。
	deep, _, err := rc.Recall(ctx, nd.Q, retrieve.Options{
		Limit: 40, Snippet: 480, ExcludeSince: since, Mode: mode, Exclude: excl, NoLog: true})
	if err != nil {
		return "unknown", "深查失败: " + err.Error()
	}
	rank := 0
	for i, h := range deep {
		if h.SessionID == nd.Expect {
			rank = i + 1
			break
		}
	}
	if rank > 0 {
		return "beyond_k", fmt.Sprintf("rank@40=%d", rank)
	}
	// 伪会话（笔记/页/文档）没有 events 文本，覆盖度无从计算 → 直接按语义缺口记，
	// 并在详情里标明，避免把"笔记没进池"误读成"库里没这词"。
	if strings.Contains(nd.Expect, ":") {
		return "semantic_gap", "伪会话（笔记/页/文档）不在池里"
	}
	cov, err := rc.Coverage(ctx, store.Normalize(nd.Q), []string{nd.Expect})
	if err != nil {
		return "semantic_gap", "覆盖度算不出来: " + err.Error()
	}
	c := cov[nd.Expect]
	if c >= 0.5 {
		return "dropped_gate", fmt.Sprintf("覆盖 %.2f 却没进池", c)
	}
	return "semantic_gap", fmt.Sprintf("覆盖 %.2f", c)
}

// containsStr 字符串切片里有没有这一项（小集合，线性扫足够）。
func containsStr(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

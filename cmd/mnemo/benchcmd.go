package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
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
	"github.com/nekoleamo/mnemo/internal/tier"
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
		benchAutoCmd(),
		benchInjectCmd(), benchRelSetCmd(), benchLabelCmd(), benchFactlaneCmd(), benchReflectCmd(),
		benchBaselineCmd(), benchPreflightCmd())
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
func labelIssueCount(db *store.DB, setPath, excludeFile string) (bad, total int) {
	cases, err := readNeedles(setPath)
	if err != nil || len(cases) == 0 {
		return 0, 0
	}
	if excludeFile == "" {
		excludeFile = "bench/golden/exclude-sessions.txt" // 只在调用方没给表时回落（sweep 会传自己的 --exclude-file）
	}
	res, err := VerifySet(db, cases, evalExcludes(excludeFile))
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
	var asJSON, mark, appendExcl, archiveExcl, applyArch, forceArch, allowNoTruth bool
	var excludeFile, expectDir string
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
			if archiveExcl {
				return archiveExcludes(cmd.OutOrStdout(), db, excludeFile, applyArch, forceArch)
			}
			excl, xerr := loadExcludes(excludeFile)
			if xerr != nil {
				warnExcludeMissing(cmd.ErrOrStderr(), excludeFile, xerr)
			}
			res, err := VerifySet(db, cases, excl)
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
				// 真值保护（2026-12-10）：A 题的脏候选可以是 B 题的真值。以前只跳过滤化题
				// 自己的 Expect，于是 multi-pages 题 1/题 2 的 4 条真值被追进排除表，
				// 整套 R@8 上限被锁在 0.955（那 4 条永远拿不到分）。
				truth := expectSessionPrefixes(expectDir)
				if len(truth) == 0 {
					// 读不到真值时必须说话：零保护下的「真值拦截」是假的，下面追加的候选里就可能含
					// 其它题的真值。（2026-12-12 审查：脱离仓库根跑时 --expect-dir 落到不存在的
					// 相对路径，blocked 恒 0，全程无提示。）
					fmt.Fprintf(out, "\n⚠ 按 %s 核到 **0 个真值前缀** —— 本轮没有真值保护，下面追加的候选可能含其它题的真值（把 --expect-dir 指对目录再跑）\n", expectDir)
				} else {
					fmt.Fprintf(out, "\n· 真值保护：按 %s 核到 %d 个真值前缀\n", expectDir, len(truth))
				}
				blocked := 0
				for _, r := range res {
					if r.OK {
						continue
					}
					keep, n := excludeCandidates(r, truth)
					blocked += n
					for _, sid := range keep {
						if !seen[sid] {
							seen[sid] = true
							cands = append(cands, sid)
						}
					}
				}
				if blocked > 0 {
					fmt.Fprintf(out, "\n⚑ %d 个候选是**其它题的真值**（按 %s 核），已拦截不追加（加进去就是删真值）\n", blocked, expectDir)
				}
				if len(cands) > 0 {
					fmt.Fprintf(out, "\n可加进排除表的多余会话 %d 个（新→旧；最新的一般就是刚写文档那个）：\n", len(cands))
					for _, line := range sessionBriefLines(db, cands) {
						fmt.Fprintln(out, "  "+line)
					}
					if appendExcl {
						// 表读不到时追加 = 重建一张“看起来空”的表：宁可不写，否则刚离线跑出来的
						// 污染结论会把整张表换掉（2026-12-12 审查）。
						if xerr != nil {
							return fmt.Errorf("排除表 %s 读不到（%v）：不追加 —— 先确认表存在（追加会重建整张表）", excludeFile, xerr)
						}
						// 真值保护为空时不写盘（2026-12-12 审查）：零保护下追加的候选可能含其它题
						// 的真值，等于亲手删掉它们的上限。要零保护追加必须显式承认代价。
						if len(truth) == 0 && !allowNoTruth {
							return fmt.Errorf("按 %s 核到 0 个真值前缀：没有真值保护时追加排除会话可能拦掉其它题的真值 —— 先让 --expect-dir 指对目录；确要零保护追加就加 --allow-no-truth", expectDir)
						}
						added, err := appendExcludeFile(excludeFile, cands)
						if err != nil {
							return fmt.Errorf("写排除表 %s: %w", excludeFile, err)
						}
						fmt.Fprintf(out, "已追加 %d 个到 %s（备份 %s.bak-<日期-时分>），重跑 `mnemo bench verify --set %s` 复核\n",
							len(added), excludeFile, excludeFile, setPath)
						return nil
					}
					fmt.Fprintf(out, "  一条命令补：mnemo bench verify --set %s --append-excludes\n", setPath)
				}
			}
			if bad > 0 && mark {
				// 没有排除口径就不写回：排除表读不到时「真值不唯一」八成是污染（出题/分析会话
				// 占住 rank1），标成 label_issue 等于把污染从分母里洗掉。
				if xerr != nil {
					return fmt.Errorf("排除表 %s 读不到（%v）：不写回 label_issue —— 没有排除口径时「真值不唯一」不是标注问题", excludeFile, xerr)
				}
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
		"把「多出来的会话」追加进排除表（先备份 .bak-日期-时分；与 --mark 二选一：前者补口径，后者摘分母）")
	c.Flags().BoolVar(&allowNoTruth, "allow-no-truth", false,
		"配合 --append-excludes：真值读不到（0 个前缀）时也照常追加（零保护，可能拦掉其它题的真值）")
	c.Flags().StringVar(&excludeFile, "exclude-file", "bench/golden/exclude-sessions.txt",
		"排除的出题会话（一行一个 id；不算进污染计数）")
	c.Flags().StringVar(&expectDir, "expect-dir", "bench/golden",
		"从哪个目录读各套集的 expect_session（命中真值的候选一律不追加）")
	c.Flags().BoolVar(&archiveExcl, "archive-excludes", false,
		"把「查无此会话」的僵尸排除条目搬进 exclude-sessions.archive.txt（默认 dry-run，加 --apply 才写）")
	c.Flags().BoolVar(&applyArch, "apply", false, "配合 --archive-excludes：真的写盘（先备份）")
	c.Flags().BoolVar(&forceArch, "force", false, "配合 --archive-excludes：一条都匹配不到也照搬（确认这张表与本库无关）")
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
			// 三条纪律的代码版：库是快照 / 重排口径 / 机器忙不忙 / 有没有并发评测。
			// 硬项不过就不跑（跑出来的数不可归因），软项只警告。
			// 锁要持有到评测结束（defer），否则第二个评测会等第一个刚过闸就挤进来。
			unlock, err := preflightGate(cmd, dbPath, allowLive, true, false)
			if err != nil {
				return err
			}
			if unlock != nil {
				defer unlock()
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
			// 冻结口径是对照实验：落库必须用 mode=since-<…> 这一组（2026-12-12 审查）。
			// 只挡 mode='' 不够：给个非空 mode 仍可能与库里已有的真实组同名（例如 --mode fix），
			// 那样先删同组再插，实验值照样把真实成绩顶掉。
			if save && excludeSince != "" && !strings.HasPrefix(mode, "since-") {
				return fmt.Errorf("--save 配 --exclude-since 时 mode 必须是 since-<…> 开头（否则与真实组同名会被先删后插顶掉）：去掉 --save，或把 --mode 改成 since-<日期>")
			}
			// 出题/分析会话自己会把评测查询原样写进正文（写报告、贴清单都会），
			// 于是"哪个会话提到这句查询"的第一名永远是它们。排除表与 verify 同一份口径。
			excl, xerr := loadExcludes(evalExclFile)
			if xerr != nil {
				warnExcludeMissing(cmd.ErrOrStderr(), evalExclFile, xerr)
			}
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
				effTier := effectiveTierOf(db)
				prov := benchProvenance(dbPath, effTier)
				// set_path 统一成绝对路径：历史记录就是这么存的（早期一直是绝对路径），
				// 混着存会让同一套集在 doctor / 趋势页里变成两行（同名、互为“旧成绩”）。
				absSet := absSetPath(setPath)
				if err := db.SaveBenchResults(absSet, effTier, mode, rowsToSave, sessionsAt,
					prov); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "落库失败（不影响本次结果）：%v\n", err)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "已落库：%s（tier=%s）\n", setPath, effTier)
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
							Tier:     effTier,
							Mode:     mode,
							Score:    fmt.Sprintf("%d/%d/%d", tot.h1, tot.h3, tot.h8),
							N:        tot.n,
							MRR:      tot.rrSum / float64(tot.n),
							R8:       r8frac(tot),
							R8Set:    tot.nR8 > 0,
							Project:  project,
							Sessions: sessionsAt,
							Version:  version,
							Commit:   commit,
							Snapshot: prov.Snapshot,
							Rerank:   prov.Rerank, RerankDegraded: prov.RerankDegraded,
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
	c.Flags().StringVar(&excludeSince, "exclude-since", "", "只召回早于该时间的会话（对照实验；与 --save 同用时必须配 --mode 区分）")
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
		if line == "" || strings.HasPrefix(line, "#") { // `#` = 集顶部的说明块，不是数据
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
	var dbPath string
	var sets []string
	var allDir string
	var show bool
	var days int
	var off bool
	c := &cobra.Command{
		Use:   "schedule [--set A --set B | --all <目录>] [--show]",
		Short: "登记定期评测（可多套）：到期由 maintain 只补跑**过期的那几套**",
		Long: `登记之后，` + "`mnemo maintain`" + `（inject/mcp 会顺带触发）在到期时**后台**跑一次
` + "`bench eval --save`" + `，成绩落库；doctor 会拿它和库现状对照，判断"成绩是否过期"。

  mnemo bench schedule --all "$PWD/bench/golden"          # 一次登记整个目录（推荐）
  mnemo bench schedule --set A.jsonl --set B.jsonl        # 只登记几套
  mnemo bench schedule --show                             # 看登记了什么、各套多久没跑了
  mnemo bench schedule --off                              # 取消

为什么改成多套（2026-12-07）：以前登记只能放一套（或一个目录），于是"14 套里常年 2 套成绩过期
只告警不补跑" —— 它们压根没被登记进去。现在到期时**只补跑过期的那几套**（不是整个目录）：
刚跑过的重跑一遍既费时间，又会让趋势里多出同一天的重复点。

⚠ 路径要写**绝对路径或相对当前目录的路径**（维护进程的 cwd 不一定是你现在的目录）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if off {
				if err := db.MetaSet("eval_sets", ""); err != nil {
					return err
				}
				_ = db.MetaSet("eval_set", "") // 老键一起清，否则兼容读还会把它当登记
				fmt.Fprintln(out, "已取消定期评测")
				return nil
			}
			switch {
			case show:
				registered, metaDays := evalSchedule(db)
				if len(registered) == 0 {
					fmt.Fprintln(out, "没有登记定期评测（mnemo bench schedule --all <目录>）")
					return nil
				}
				fmt.Fprintf(out, "登记：每 %d 天跑一次（%d 条登记）\n", metaDays, len(registered))
				limit := int64(metaDays) * 24 * 3600 * 1000
				var files []string
				for _, r := range registered {
					if isDir(r) {
						fs, serr := sweepSets(r)
						if serr != nil {
							// 目录不可读/清单坏了不能打印成「展开 0 套」——那看起来一切正常。
							fmt.Fprintf(out, "  %s（目录，展开失败：%v）\n", r, serr)
							continue
						}
						fmt.Fprintf(out, "  %s（目录，展开 %d 套）\n", r, len(fs))
						files = append(files, fs...)
					} else {
						files = append(files, r)
					}
				}
				overdue := 0
				for _, f := range files {
					age, _ := db.BenchResultAge(f)
					state := "从未跑过"
					if age >= 0 {
						if age > limit {
							state = "过期"
						} else {
							state = "在期限内"
						}
						state += fmt.Sprintf("（%s前）", humanAge(time.Duration(age)*time.Millisecond))
					}
					if age < 0 || age > limit {
						overdue++
					}
					fmt.Fprintf(out, "  - %-24s %s\n", filepath.Base(f), state)
				}
				fmt.Fprintf(out, "到期 %d/%d 套（maintain 会只补跑这些）\n", overdue, len(files))
				return nil
			case allDir != "":
				abs, err := filepath.Abs(allDir)
				if err != nil {
					return err
				}
				fs, err := sweepSets(abs)
				if err != nil || len(fs) == 0 {
					return fmt.Errorf("%s 里没有 *.jsonl", abs)
				}
				sets = append(sets, fs...)
			}
			if len(sets) == 0 {
				return fmt.Errorf("要 --set <集>（可重复）、--all <目录> 或 --show / --off")
			}
			var abs []string
			for _, sp := range sets {
				a, err := filepath.Abs(strings.TrimSpace(sp))
				if err != nil {
					return err
				}
				if _, err := os.Stat(a); err != nil {
					return fmt.Errorf("评测集不存在：%s（用绝对路径，维护进程的 cwd 不一定和现在一样）", a)
				}
				abs = append(abs, a)
			}
			buf, err := json.Marshal(abs)
			if err != nil {
				return err
			}
			if err := db.MetaSet("eval_sets", string(buf)); err != nil {
				return err
			}
			if err := db.MetaSet("eval_days", fmt.Sprint(days)); err != nil {
				return err
			}
			_ = db.MetaSet("eval_set", "") // 老键清掉：否则兼容读会把旧的那套也算进登记
			fmt.Fprintf(out, "已登记：每 %d 天跑一次，共 %d 套（由 maintain 顺带触发，只补跑过期的）\n", days, len(abs))
			for _, a := range abs {
				fmt.Fprintf(out, "  - %s\n", filepath.Base(a))
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringArrayVar(&sets, "set", nil, "评测集路径（可重复；建议绝对路径）")
	f.StringVar(&allDir, "all", "", "一次登记目录下的所有评测集")
	f.BoolVar(&show, "show", false, "看当前登记与各套的时效")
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
	var dbPath, dir, filesCSV string
	var excludeFile, excludeSince string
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
			if dir == "" && filesCSV == "" {
				return fmt.Errorf("要 --dir <目录>（里面放 *.jsonl）或 --files <逗号分隔的集>")
			}
			var abs string
			var err error
			var files []string
			if filesCSV != "" {
				// maintain 只跑"过期的那几套"：把刚跑过的也重跑一遍既费时间，又会让趋势里出现同一天重复点。
				for _, f := range strings.Split(filesCSV, ",") {
					if f = strings.TrimSpace(f); f != "" {
						files = append(files, f)
					}
				}
			} else {
				if abs, err = filepath.Abs(dir); err != nil {
					return err
				}
				if files, err = sweepSets(abs); err != nil {
					return err
				}
			}
			if len(files) == 0 {
				if filesCSV != "" {
					return fmt.Errorf("--files 解析出 0 套集（原文 %q）", filesCSV)
				}
				return fmt.Errorf("%s 里没有 *.jsonl", abs)
			}
			// 前置校验（不拿并发锁：sweep 是串行跑子 eval，锁会让每个子评测把自己锁在门外）
			if _, err := preflightGate(cmd, dbPath, false, false, quiet); err != nil {
				return err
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
				// 按集格式分派（真值是文件 → bench doc；真值是会话 → bench eval）。
				// 为什么要在这里分而不是在 bench auto：--all 的清单最终都走 sweep，
				// 而人也会直接 `bench sweep --files doc-30.jsonl` —— 分派点必须只有一个。
				kind, kerr := benchSetKind(f)
				if kerr != nil {
					failed++
					fmt.Fprintf(out, "%-24s 失败：%v\n", filepath.Base(f), kerr)
					continue
				}
				// labelIssueCount 只适合会话集（它拿 expect_session 去核对污染）；文档集没有这一列。
				if vdb != nil && kind == benchSetSession {
					if bad, total := labelIssueCount(vdb, f, excludeFile); bad > 0 {
						fmt.Fprintf(out, "%-24s ⚠ %d/%d 条真值不唯一（hit@k 不可信；mnemo bench verify --set %s --mark）\n",
							filepath.Base(f), bad, total, f)
					}
				}
				var args []string
				if kind == benchSetDoc {
					args = []string{"bench", "doc", "--db", dbPath, "--set", f}
				} else {
					args = []string{"bench", "eval", "--db", dbPath, "--set", f}
				}
				if save {
					args = append(args, "--save")
				}
				// 排除表与时间窗往下透传：bench auto 把排除表解析成绝对路径后交给这里，
				// 否则子 eval 用相对默认值 —— 换个 cwd 就是 19 条排除全静默失效（a1）。
				// 冻结口径（--exclude-since）同理：只作对照实验用，成绩留快照，默认不搬回活库。
				if kind != benchSetDoc {
					if excludeFile != "" {
						args = append(args, "--exclude-file", excludeFile)
					}
					if excludeSince != "" {
						args = append(args, "--exclude-since", excludeSince)
						// 落库时给一组可区分的 mode：否则 eval 先删同组再插，实验值会把地板行顶掉。
						// 粒度到分钟：只到日期时，同一天两次不同时间窗的对照会互相覆盖。
						if save {
							if ms, perr := parseSince(excludeSince); perr == nil && ms > 0 {
								args = append(args, "--mode", "since-"+time.UnixMilli(ms).Format("20060102-1504"))
							}
						}
					}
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
				tag := ""
				if kind == benchSetDoc {
					tag = "[doc] " // 不进 tag 的话，两层的 hit@k 在人眼里是同一个指标
					line = docTotalLine(line)
				}
				fmt.Fprintf(out, "%-24s %s%s\n", filepath.Base(f), tag, line)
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
	f.StringVar(&filesCSV, "files", "", "只跑这几套（逗号分隔的完整路径；maintain 补跑过期集用）")
	f.StringVar(&excludeFile, "exclude-file", "", "排除的出题会话表（不传则用子 eval 的相对默认值）")
	f.StringVar(&excludeSince, "exclude-since", "", "只召回早于该时间的会话（冻结口径对照；落库时自动记成 mode=since-<日期-时分>）")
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

// docTotalLine 把 `bench doc` 的合计表格行（`| **合计** | … |`）
// 改写成与会话集同款的紧凑行（如 doc-30 2026-12-09 的 `11/18/25 MRR 0.52（n=30, 66/68 ms）`）。
//
// sweep 每集只打一行：两层的表格列不同，原样搬 markdown 行会让一屏里两种行长相并存。
func docTotalLine(row string) string {
	cells := strings.Split(strings.Trim(strings.TrimSpace(row), "|"), "|")
	if len(cells) < 7 {
		return row // 表头变了就原样回退，不猜
	}
	for i := range cells {
		cells[i] = strings.TrimSpace(strings.ReplaceAll(cells[i], "**", ""))
	}
	return fmt.Sprintf("%s/%s/%s MRR %s（n=%s, %s）", cells[2], cells[3], cells[4], cells[5], cells[1], cells[6])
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
		return classifyMiss(rank, true, false, 0)
	}
	// 伪会话（笔记/页/文档）没有 events 文本，覆盖度无从计算 → 直接按语义缺口记，
	// 并在详情里标明，避免把"笔记没进池"误读成"库里没这词"。
	if strings.Contains(nd.Expect, ":") {
		return classifyMiss(0, false, true, 0)
	}
	cov, err := rc.Coverage(ctx, store.Normalize(nd.Q), []string{nd.Expect})
	if err != nil {
		return "semantic_gap", "覆盖度算不出来: " + err.Error()
	}
	return classifyMiss(0, false, false, cov[nd.Expect])
}

// classifyMiss 三类归因的**纯函数**部分（inPool = 进了候选池；pseudo = 伪会话没给覆盖度）。
// 抽出来是为了能用表驱动测试把三条分支钉死：归因判据变了，测试会先红。
func classifyMiss(rank int, inPool, pseudo bool, cov float64) (string, string) {
	if inPool {
		return "beyond_k", fmt.Sprintf("rank@40=%d", rank)
	}
	if pseudo {
		return "semantic_gap", "伪会话（笔记/页/文档）不在池里"
	}
	if cov >= 0.5 {
		return "dropped_gate", fmt.Sprintf("覆盖 %.2f 却没进池", cov)
	}
	return "semantic_gap", fmt.Sprintf("覆盖 %.2f", cov)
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

// benchProvenance 这次评测"谁跑的、跑在哪、重排开没开"（v20 四列 + v23 重排口径）。
//
// 版本取构建 stamp（`scripts/ldflags.sh` 注入的 -X main.version），commit 同源；
// bin_path 取**当前进程**而不是安装位：要记的是"实际跑这次评测的那个二进制"。
// 库路径记绝对路径（活库也照记）—— 它回答"跑在哪"，读的人再去和快照名片对照。
func benchProvenance(dbPath, tierName string) store.BenchProvenance {
	p := store.BenchProvenance{
		Version: version, Commit: commit,
		Rerank: rerankStateOf(tierName), RerankDegraded: int(retrieve.RerankDegraded()),
	}
	if p.Version == "" {
		p.Version = "unknown"
	}
	if bin, err := os.Executable(); err == nil {
		p.BinPath = bin
	}
	if abs, err := filepath.Abs(dbPath); err == nil {
		p.Snapshot = abs
	} else {
		p.Snapshot = dbPath
	}
	return p
}

// rerankStateOf 本次评测的重排口径：off / on-local / on-remote。
//
// 必须同时看**档位**：base 档是零模型铁律（`tier.UsableIn(..., "rerank-local")` 为假，
// 与 vector-embed 同一条），即使环境里配了重排地址、`rerankOn()` 也不会发一个请求 ——
// 只看环境变量会把"从未重排"的 base 行标成 on-local，v23 这一列就白记了
// （2026-12-08 实测：真库里 8 套集 base 行全被记成 on-local）。
func rerankStateOf(tierName string) string {
	if !tier.UsableIn(tierName, "rerank-local") {
		return "off"
	}
	url := strings.TrimSpace(os.Getenv("MNEMO_RERANK_URL"))
	if url == "" {
		return "off"
	}
	if retrieve.RerankIsLocal(url) {
		return "on-local"
	}
	return "on-remote"
}

// benchEvalHint 评测命令的完整链条（快照上量）。
//
// 为什么不能写「跑一次 bench eval --save」：默认 --db 是活库，第一步就被 guardLiveDB 拒（
// 提示先 db backup），等于把人送进一条走不通的路（2026-12-08 审查）。
func benchEvalHint() string {
	return "先 `mnemo db backup --out <快照>`，再 `mnemo bench eval --db <快照> --set <集> --save`，然后 `mnemo bench baseline --promote <快照>`"
}

// benchDocHint 文档集的重跑链条（`doc-30` 这类真值是文件，不吃会话读取器）。
//
// 为什么单列（2026-12-09 审查）：doc 集已进 `benchScores`，过期提示以前无差别地给 `bench eval` ——
// 那会用会话读取器读一个文档集，得到 0 条并 exit 0，人在日志里看到的是一组“新成绩”。
// 另外先点名索引：`defaultExcludes` 只影响**新**索引，旧脏行（.pi / site 那类）不会自动消失，
// 脏索引上量的 doc-30 会比真值低两条（2026-12-09 实测 11/17/24 vs 11/19/26）。
func benchDocHint() string {
	return "先 `mnemo db backup --out <快照>`，再 `mnemo bench doc --db <快照> --set <集> --save`，然后 `mnemo bench baseline --promote <快照>`" +
		"（索引脏就先 `mnemo doc rm --all` → `doc index .` → `vector build --kind doc`）"
}

// absSetPath 把评测集路径统一成绝对路径（`bench eval` / `bench doc` 落库共用）。
//
// 同集混存相对与绝对路径，在 doctor 与趋势页里就是两行（同名、互为“旧成绩”）。
func absSetPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// benchBaselineCmd 看地板：库内同版本（mnemo_version == 当前二进制）最新一条 kind='合计' 行。
//
// 为什么要它（2026-12-06）：A/B 之前得先知道"跟什么比"。文档里的三元组是当时那次实验，
// 库里的行可能来自另一个二进制 —— 两边比出来的"进步"没有意义（实测：文档钉 688/633，
// 库里最新同批次是 684/629，因为一个是 12-06 的 dev 构建、一个是 v0.4.4 时代的行）。
// 地板口径固定三条：kind='合计' · 同版本 · 最新 created_at。没有版本标记的行只列出来，
// 标"不可归因"，不参与地板。
// benchGenerationLabel 一条成绩行的代次标签（键是 store.BenchResult.Generation()，
// 这里只负责给人看的短标签：快照 basename 或「未记」 + embedding 模型）。
//
// 空 db_snapshot 只出现在 v20 之前或 promote 搬运的不可归因行（benchProvenance 对活库也记
// 绝对路径），不能推断成「活库」——那是在凭空断言跑评测用的库（2026-12-29 审查）。
func benchGenerationLabel(r store.BenchResult) string {
	return benchGenerationLabelOf(r.Snapshot, r.EmbedModel)
}

// benchGenerationLabelOf 用「快照路径 + 已归并的 embedding 模型」拼代次标签。
func benchGenerationLabelOf(snapshot, model string) string {
	snap := "未记"
	if snapshot != "" {
		snap = filepath.Base(snapshot)
	}
	if model == "" {
		model = "未记"
	}
	return fmt.Sprintf("快照=%s · embed=%s", snap, model)
}

// benchGenerationGroup 一个代次的行数与标签。
type benchGenerationGroup struct {
	Key   string
	Label string
	Rows  int
}

// benchGenIndex 分代键的归一化器：先扫一遍成绩行，记下每个 db_snapshot 下出现过的非空 embed_model。
//
// 为什么不直接拿 store.BenchResult.Generation()：base 档不调模型，store.SaveBenchResults
// 一律写 embed_model=”，而 Generation() 把空串也算进代次键 —— 同一份快照的 base 行与 pro 行
// 就被切成两个代次，按文档流程 `bench auto --tiers base,pro` 跑过的库 doctor 与 bench baseline
// 天天误报「跨 2 个代次」（2026-12-29 审查，临时库实测复现）。空 embed_model 表示「这一行没调
// 模型 / 没记模型」，不是换了一个模型：同快照出现过非空模型时并入同一代次（多个模型时并入第一个，
// 代次数仍由模型数决定）；整个快照都没记模型才单独用空串（全是 base/旧行 = 同一代）。
type benchGenIndex map[string][]string

func newBenchGenIndex(rows []store.BenchResult) benchGenIndex {
	ix := benchGenIndex{}
	for _, r := range rows {
		if r.EmbedModel == "" {
			continue
		}
		ms := ix[r.Snapshot]
		if slicesContains(ms, r.EmbedModel) {
			continue
		}
		ix[r.Snapshot] = append(ms, r.EmbedModel)
	}
	return ix
}

// gen 一行的归一化代次键（与 store.BenchResult.Generation() 同形：snapshot\x00model）+ 人看的标签。
func (ix benchGenIndex) gen(r store.BenchResult) (key, label string) {
	model := r.EmbedModel
	if model == "" {
		if ms := ix[r.Snapshot]; len(ms) > 0 {
			model = ms[0]
		}
	}
	return r.Snapshot + "\x00" + model, benchGenerationLabelOf(r.Snapshot, model)
}

// benchGenerationGroups 按代次（db_snapshot + embed_model，经 benchGenIndex 归一化把
// base 档的空 embed_model 并进同快照代次）分组，保持首次出现的顺序。
func benchGenerationGroups(rows []store.BenchResult) []benchGenerationGroup {
	ix := newBenchGenIndex(rows)
	idx := map[string]int{}
	var out []benchGenerationGroup
	for _, r := range rows {
		k, label := ix.gen(r)
		i, seen := idx[k]
		if !seen {
			i = len(out)
			idx[k] = i
			out = append(out, benchGenerationGroup{Key: k, Label: label})
		}
		out[i].Rows++
	}
	return out
}

// benchGenerationNote 成绩跨代次时的提示句（只有一代或没行时返回空串，不占一行）。
//
// 为什么只提示、不互相比：db_snapshot（语料）或 embed_model（向量口径）任一变，
// 两批数字就不在同一把尺子上 —— 拿来比涨跌只会得出假回归（卡 20261228-2300 phase 3）。
func benchGenerationNote(rows []store.BenchResult) string {
	gs := benchGenerationGroups(rows)
	if len(gs) <= 1 {
		return ""
	}
	parts := make([]string, 0, len(gs))
	for _, g := range gs {
		parts = append(parts, fmt.Sprintf("%s（%d 行）", g.Label, g.Rows))
	}
	return fmt.Sprintf("库内成绩跨 %d 个代次（语料代次 = db_snapshot + embed_model；不跨代对比、只提示）：%s",
		len(gs), strings.Join(parts, " · "))
}

// benchGenerationCheck 体检里的「成绩跨了几个代次」提示行（只提示、不算问题、不抬退出码）。
func benchGenerationCheck(out io.Writer, db *store.DB) {
	all, err := db.LatestBenchResults()
	if err != nil {
		return
	}
	var rows []store.BenchResult
	for _, r := range all {
		if isTotalKind(r.Kind) && r.Mode == "" {
			rows = append(rows, r)
		}
	}
	if note := benchGenerationNote(rows); note != "" {
		fmt.Fprintf(out, "· %s\n", note)
	}
}

func benchBaselineCmd() *cobra.Command {
	var dbPath, setPath, writeDoc, promote string
	var asJSON, asMD bool
	c := &cobra.Command{
		Use:   "baseline",
		Short: "看 A/B 的地板：库内同版本的最新成绩",
		Long: `地板 = 库内 kind='合计' 行里 **同版本（mnemo_version == 当前二进制）** 最新的一条。
没有版本标记的旧行（v0.5.x 之前跑的）只列出来并标「不可归因」，不参与比较 ——
它们的分数可能来自另一个二进制、另一份语料，混进来只会让"提升"变成幻觉。

只读默认：列/--json/--md 不改写任何行（活库也能看，但它不是一次评测）；
--promote 会往目标库 DELETE+INSERT 成绩行，--write-doc 会重写文档标记区 ——
这两条不是只读操作，别当安全命令随手跑在任何库上。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if promote != "" {
				n, err := promoteBaseline(db, promote)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "已把 %s 里 %d 行带版本印记的成绩搬进 %s\n", promote, n, db.Path())
				return nil
			}
			all, err := db.LatestBenchResults()
			if err != nil {
				return err
			}
			// 每组 (集, 档位, mode) 只留最新的"合计"行；顺带记下没好版本的那几组
			// mode 也要入 key：不同 mode 的分母可以不同（同上，2026-12-07 审查 low）。
			type key struct{ set, tier, mode string }
			best := map[key]store.BenchResult{}
			order := []key{}
			for _, r := range all {
				if !isTotalKind(r.Kind) { // 文档集的合计行 kind='doc'，裸比 "合计" 会把它整行漏掉
					continue
				}
				if setPath != "" && filepath.Base(r.Set) != filepath.Base(setPath) && r.Set != setPath {
					continue
				}
				k := key{r.Set, r.Tier, r.Mode}
				cur, ok := best[k]
				if !ok {
					order = append(order, k)
				}
				if !ok || r.CreatedAt > cur.CreatedAt {
					best[k] = r
				}
			}
			// --md / --write-doc：文档里那段表（只认同版本行 —— 不能把别的二进制的数写进"唯一出处"）
			if asMD || writeDoc != "" {
				rows, usedVer := baselineRowsFor(all, version, commit, setPath)
				if setPath == "" {
					// 只写"还算数"的集：queries / queries-v2 已停用（2 字题面、真值不唯一），
					// 放进"数字口径的唯一出处"只会让人拿它们的分母算比例。
					rows = dropRetiredSets(rows)
				}
				if writeDoc != "" {
					// 两条拒写（2026-12-07 审查 medium；当天真踩过）：文档表是**全部在册集**的口径，
					// 单集或空表写进去，其它几套的数就从“唯一出处”里消失了，而命令还 exit 0。
					if setPath != "" {
						return fmt.Errorf("--write-doc 不接受 --set：文档表是全部在册评测集的口径，单集写进去会把其它几套从表里抹掉（只看单集用 --md --set）")
					}
					if len(rows) == 0 {
						return fmt.Errorf("库里没有版本 %s@%s 的成绩行，拒绝覆盖文档表：%s；或改用 --md 只看不写", version, commit, benchEvalHint())
					}
					// 第三条拒写（2026-12-08 审查）：一次只钉一档（`bench auto` 不给 --tiers）
					// 会让另半张表变成“—”，而这里只判 len(rows)==0 就 exit 0 冲掉唯一出处。
					hasBase, hasPro := false, false
					var oneSide []string
					for _, m := range rows {
						if m.base != nil {
							hasBase = true
						} else {
							oneSide = append(oneSide, filepath.Base(m.set)+" 缺 base")
						}
						if m.pro != nil {
							hasPro = true
						} else {
							oneSide = append(oneSide, filepath.Base(m.set)+" 缺 pro")
						}
					}
					if !hasBase || !hasPro {
						missing := "pro"
						switch {
						case !hasBase && !hasPro:
							missing = "base / pro"
						case !hasBase:
							missing = "base"
						}
						return fmt.Errorf("库里缺 %s 整档的成绩行，拒绝覆盖文档表（一次只钉一档会把另半张表抹成 —）：先按两档重跑 `mnemo bench auto --db <活库> --tiers base,pro --files <集…>`，或改用 --md 只看不写", missing)
					}
					if len(oneSide) > 0 {
						fmt.Fprintf(cmd.ErrOrStderr(), "⚠ %d 组只有单档成绩，文档表对应格会显示 —：%s\n",
							len(oneSide), strings.Join(oneSide, "、"))
					}
					// 第四条拒写（2026-12-08 审查）：在册集少了（某套集一条行都没有）时，
					// 文档表会把它**整行抹掉**而命令照样成功 —— "唯一出处"就这样少了一套集。
					if setPath == "" {
						if manifest, known := evalManifestSets(filepath.Dir(rows[0].set)); known {
							present := map[string]bool{}
							for _, m := range rows {
								present[setBaseName(m.set)] = true
							}
							var absent []string
							for n := range manifest {
								if !present[n] {
									absent = append(absent, n)
								}
							}
							sort.Strings(absent)
							if len(absent) > 0 {
								return fmt.Errorf("库里少了 %d 套在册集的成绩（%s），文档表会把它们整行抹掉，拒绝覆盖：先补跑 —— `mnemo bench auto --db <活库> --all --tiers base,pro`；不再跑的集请从 eval-sets.txt 删掉；或改用 --md 只看不写",
									len(absent), strings.Join(absent, "、"))
							}
						}
					}
				}
				block := baselineDocBlock(rows, time.Now().Format("2006-01-02 15:04"), usedVer, commit, len(all) > 0)
				if writeDoc == "" {
					fmt.Fprintln(cmd.OutOrStdout(), block)
					return nil
				}
				if err := writeBaselineDoc(writeDoc, block); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "已写入 %s 的标记区（版本 %s）\n", writeDoc, usedVer)
				return nil
			}
			if len(order) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "库里没有 kind='合计' 的成绩行：%s\n", benchEvalHint())
				return nil
			}
			if asJSON {
				out := make([]store.BenchResult, 0, len(order))
				for _, k := range order {
					out = append(out, best[k])
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
					"mnemo_version": version, "rows": out,
				})
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "地板口径：kind=合计 · mnemo_version == %s · build_commit == %s · 最新一条\n\n", version, commit)
			fmt.Fprintln(w, "| 集 | 档位 | 版本 | n | hit@1/3/8 | MRR | 重排 | 快照 | 跑于 |")
			fmt.Fprintln(w, "|---|---|---|---|---|---|---|---|---|")
			var unattributed int
			normalized := 0
			shown := make([]store.BenchResult, 0, len(order))
			for _, k := range order {
				r := best[k]
				shown = append(shown, r)
				ver := r.Version
				switch {
				case ver == "":
					ver = "不可归因"
					unattributed++
				case ver != version:
					ver += "（非本版本）"
				case !sameFloorIdentity(r, version, commit):
					// 同版本不同 commit：dev 构建的 version 恒为 0.0.1-dev，只按版本比会让
					// 别的构建冒充地板 —— 而 --md 用 baselineRows 已按「版本 + commit」过滤，
					// 两边口径必须一致（2026-12-08 审查：同一条命令两种地板）。
					ver += "（同版本不同构建）"
				}
				snap := "活库"
				if r.Snapshot != "" {
					// 非空路径不等于快照：活库也会被 benchProvenance 记下绝对路径。
					if m, ok := readSnapshotMarker(r.Snapshot); ok {
						snap = fmt.Sprintf("%s（%s 冻结）", filepath.Base(r.Snapshot), time.UnixMilli(m.At).Format("01-02 15:04"))
					} else {
						snap = filepath.Base(r.Snapshot) + "（活库/未冻结）"
					}
				}
				mrr := "—"
				if r.MRR > 0 {
					mrr = fmt.Sprintf("%.2f", r.MRR)
				}
				fmt.Fprintf(w, "| %s | %s | %s | %d | %d/%d/%d | %s | %s | %s | %s |\n",
					filepath.Base(r.Set), r.Tier, ver, r.N, r.Hit1, r.Hit3, r.Hit8, mrr, rerankCell(&r), snap,
					time.UnixMilli(r.CreatedAt).Format("01-02 15:04"))
				if r.RerankRaw != "" {
					normalized++
				}
			}
			if normalized > 0 {
				// 归一必须留痕：盘上值与档位矛盾时列表只显示 off，不说一句就成“静默改写”。
				fmt.Fprintf(w, "\n· %d 行的重排口径按档位归一（base 档零模型、重排恒 off）；盘上原值见 --json 的 rerank_state_raw\n",
					normalized)
			}
			if unattributed > 0 {
				fmt.Fprintf(w, "\n· %d 组没有版本标记（v20 之前跑的）：不可归因、不作地板 → %s\n",
					unattributed, benchEvalHint())
			}
			if note := benchGenerationNote(shown); note != "" {
				fmt.Fprintf(w, "\n· %s\n", note)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&setPath, "set", "", "只看某一套集（默认全部）")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出（脚本/文档生成用）")
	c.Flags().BoolVar(&asMD, "md", false, "打印可以贴进文档的 Markdown 块（带生成时间/版本/快照）")
	c.Flags().StringVar(&writeDoc, "write-doc", "", "把 Markdown 块写进文档的标记区（docs/实测与基线.md）")
	c.Flags().StringVar(&promote, "promote", "", "把**快照里带版本印记的成绩**搬进活库（周回归跑在快照上，活库看不到那些行）")
	return c
}

// baselineDocMarkers 文档里被生成器接管的那一段。
//
// 用标记而不是"整页生成"：这一页除了表还有口径说明、负结果、纪律，那些是人写的；
// 只有"这张表"必须与库逐格一致（不然又是一处"文档一套数、库内一套数"）。
const (
	baselineDocBegin = "<!-- mnemo:baseline:begin（由 mnemo bench baseline --write-doc 生成，别手改）-->"
	baselineDocEnd   = "<!-- mnemo:baseline:end -->"
)

// baselineMatrix 把 (集,档位) 的成绩折成文档表需要的形状：一行一套集，两列两档。
type baselineMatrix struct {
	set    string
	n      int
	base   *store.BenchResult
	pro    *store.BenchResult
	others []store.BenchResult
}

// sameFloorIdentity 地板身份 = 版本 + commit（v23 起 commit 参与判定）。
//
// 为什么不能只看版本（2026-12-08 审查）：没带 ldflags 的构建 version 恒为 0.0.1-dev、
// commit 恒为 none，而 release 重新构建也会换 commit —— 只按版本判，别的构建的行会被
// 当成"本版本地板"，默认列表与 `--md` 也就给了两种地板口径。
func sameFloorIdentity(r store.BenchResult, wantVersion, wantCommit string) bool {
	return r.Version == wantVersion && r.Commit == wantCommit
}

// baselineRows 取"本版本（版本 + commit）最新一条合计行"，按套集折叠成矩阵（顺序跟 set 名排序，文档 dif 才是人读得懂的）。
//
// 身份带 commit：dev 构建的 version 恒为 0.0.1-dev，只按版本判会让不同 commit 的 dev
// 构建互相冒充同版本地板（commit 记了却不参与判定，2026-12-08 审查 medium）。
func baselineRows(all []store.BenchResult, wantVersion, wantCommit, setFilter string) []baselineMatrix {
	// mode 也进去重 key（2026-12-07 审查 low）：`bench eval --mode orient --save` 与默认 mode
	// 的分母可以不同（库内 multi-pages/pro 就有 n=20 与 n=14 两行），只按 (集,档位) 去重
	// 会让它们互相顶掉。文档表只认默认 mode，其它 mode 进 others 备查。
	type key struct{ set, tier, mode string }
	best := map[key]store.BenchResult{}
	for _, r := range all {
		if !isTotalKind(r.Kind) || !sameFloorIdentity(r, wantVersion, wantCommit) {
			continue
		}
		if setFilter != "" && filepath.Base(r.Set) != filepath.Base(setFilter) && r.Set != setFilter {
			continue
		}
		k := key{r.Set, r.Tier, r.Mode}
		if cur, ok := best[k]; !ok || r.CreatedAt > cur.CreatedAt {
			best[k] = r
		}
	}
	bySet := map[string]*baselineMatrix{}
	var order []string
	for k, r := range best {
		m, ok := bySet[k.set]
		if !ok {
			m = &baselineMatrix{set: k.set}
			bySet[k.set] = m
			order = append(order, k.set)
		}
		rr := r
		if k.mode != "" {
			m.others = append(m.others, rr)
			continue
		}
		switch k.tier {
		case "base":
			m.base = &rr
		case "pro":
			m.pro = &rr
		default:
			m.others = append(m.others, rr)
		}
		if r.N > m.n {
			m.n = r.N
		}
	}
	sort.Slice(order, func(i, j int) bool { return filepath.Base(order[i]) < filepath.Base(order[j]) })
	out := make([]baselineMatrix, 0, len(order))
	for _, s := range order {
		out = append(out, *bySet[s])
	}
	return out
}

// baselineRowsFor 文档表用：开发构建（`v0.5.3-dirty`）没成绩时退化到去 `-dirty` 的版本核对。
//
// 与 checkBaselineDoc 同一口径 —— 否则 doctor 报「不一致 → 跑 --write-doc」，而 --write-doc
// 只认严格版本，同一二进制下必失败（2026-12-08 审查 medium）。第二个返回值是实际用的版本。
func baselineRowsFor(all []store.BenchResult, ver, cm, setFilter string) ([]baselineMatrix, string) {
	if rows := baselineRows(all, ver, cm, setFilter); len(rows) > 0 {
		return rows, ver
	}
	if base := strings.TrimSuffix(ver, "-dirty"); base != ver {
		if rows := baselineRows(all, base, cm, setFilter); len(rows) > 0 {
			return rows, base
		}
	}
	return nil, ver
}

// baselineCell 一格成绩：`633 / 638 / 640`，多证据集再带上 R@8。
func baselineCell(r *store.BenchResult) string {
	if r == nil {
		return "—"
	}
	s := fmt.Sprintf("%d / %d / %d", r.Hit1, r.Hit3, r.Hit8)
	if r.R8Set {
		s += fmt.Sprintf(" · R@8 %.2f", r.R8)
	}
	return s
}

// rerankCell 一格重排口径：空 = v23 之前的旧行（—）；降级>0 时附次数。
func rerankCell(r *store.BenchResult) string {
	if r == nil || r.Rerank == "" {
		return "—"
	}
	if r.RerankDegraded > 0 {
		return fmt.Sprintf("%s（降级 %d）", r.Rerank, r.RerankDegraded)
	}
	return r.Rerank
}

// baselineDocBlock 生成文档里那段 Markdown（含生成时间/版本/快照 —— 三者缺一个就不可归因）。
//
// hadAny：库里到底有没有任何成绩行（调用方传 `len(all) > 0`）。零行时两种原因必须分开说：
// “一条都没跑过”要指向评测命令，“有成绩但身份不匹配”才是换构建（2026-12-08 审查）。
func baselineDocBlock(rows []baselineMatrix, when, usedVersion, usedCommit string, hadAny bool) string {
	if len(rows) == 0 {
		if !hadAny {
			return "> 库里还没有任何成绩行：" + benchEvalHint()
		}
		return fmt.Sprintf("> 库里没有 %s@%s 的成绩行：地板身份是「版本 + commit」，换构建就会变。\n> → 先 `mnemo bench baseline` 看默认列表（哪些行是别的构建跑的），再把快照里的成绩搬进来：`mnemo bench baseline --promote <快照>`",
			usedVersion, usedCommit)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "> 生成于 %s · 二进制 `mnemo %s`（commit `%s`）· schema v%d", when, usedVersion, usedCommit, store.SchemaVersion)
	// 快照：所有行应当取自同一份；不一致就直说，别让读者以为是同一批。
	// 非空路径不等于快照：活库也会被 benchProvenance 记下绝对路径，必须看名片。
	var frozen, liveSnaps []string
	for _, m := range rows {
		for _, r := range []*store.BenchResult{m.base, m.pro} {
			if r == nil || r.Snapshot == "" {
				continue
			}
			name := filepath.Base(r.Snapshot)
			if _, ok := readSnapshotMarker(r.Snapshot); ok {
				if !slicesContains(frozen, name) {
					frozen = append(frozen, name)
				}
			} else if !slicesContains(liveSnaps, name) {
				liveSnaps = append(liveSnaps, name)
			}
		}
	}
	sort.Strings(frozen)
	sort.Strings(liveSnaps)
	switch {
	case len(frozen) == 1:
		fmt.Fprintf(&b, " · 快照 `%s`", frozen[0])
	case len(frozen) > 1:
		fmt.Fprintf(&b, " · 快照 %s（**不是同一份**，跨行比数要小心）", strings.Join(frozen, " / "))
	case len(liveSnaps) == 0:
		b.WriteString(" · 快照未记录（活库/旧行）")
	}
	if len(liveSnaps) > 0 {
		fmt.Fprintf(&b, " · %s（**活库/未冻结，不可归因**）", strings.Join(liveSnaps, " / "))
	}
	// 重排口径（纪律③）：它是纯重排器，只动 @1 不动 @8。**按档位分开看** ——
	// base 档是零模型铁律（`tier.UsableIn(..., "rerank-local")` 恒假）、重排永远是 off，
	// 与 pro 的 on-local 不是"口径不一致"；只有**同档位内**不一致才不可直接比。
	// 降级次数>0 说明服务忙过，这组数不可归因（2026-12-01 实测 paraphrase 23→20 就是这么来的）。
	type tierStates struct {
		states  map[string]bool
		missing bool
	}
	byTier := map[string]*tierStates{}
	degraded := 0
	addRow := func(t string, r *store.BenchResult) {
		if r == nil {
			return
		}
		ts := byTier[t]
		if ts == nil {
			ts = &tierStates{states: map[string]bool{}}
			byTier[t] = ts
		}
		if r.Rerank != "" {
			ts.states[r.Rerank] = true
		} else {
			ts.missing = true
		}
		if r.RerankDegraded > degraded {
			degraded = r.RerankDegraded
		}
	}
	for _, m := range rows {
		addRow("base", m.base)
		addRow("pro", m.pro)
	}
	var parts []string
	known := false
	for _, t := range []string{"base", "pro"} { // 固定顺序，文档 dif 才稳定
		ts := byTier[t]
		if ts == nil {
			continue
		}
		names := make([]string, 0, len(ts.states))
		for k := range ts.states {
			names = append(names, k)
		}
		sort.Strings(names)
		switch {
		case len(names) == 1:
			known = true
			s := t + "=" + names[0]
			if ts.missing {
				s += "（部分行未记录）"
			}
			parts = append(parts, s)
		case len(names) > 1:
			known = true
			parts = append(parts, fmt.Sprintf("%s 不一致（%s）**不可直接比**", t, strings.Join(names, " / ")))
		default:
			parts = append(parts, t+"=未记录")
		}
	}
	if !known {
		b.WriteString(" · 重排未记录（v23 之前的旧行）")
	} else {
		b.WriteString(" · 重排 " + strings.Join(parts, " · "))
	}
	if degraded > 0 {
		fmt.Fprintf(&b, "（降级 %d 次 → 这组数不可归因）", degraded)
	}
	b.WriteString("\n\n")
	b.WriteString("| 集 | n | base hit@1 / @3 / @8 | pro hit@1 / @3 / @8 |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, m := range rows {
		fmt.Fprintf(&b, "| %s | %d | %s | %s |\n",
			strings.TrimSuffix(filepath.Base(m.set), ".jsonl"), m.n, baselineCell(m.base), baselineCell(m.pro))
	}
	// doc 集的口径必须写在表后（表头只有 hit@1/@3/@8）：同一个词在两层里指的是两件不同的事，
	// 不注就会被拿去跟会话集的 hit@k 算比例。只在本表真的含 doc 集时加 —— 没这套集时不添噪音。
	hasDoc := false
	for _, m := range rows {
		for _, r := range []*store.BenchResult{m.base, m.pro} {
			if r != nil && r.Kind == benchSetDoc {
				hasDoc = true
			}
		}
	}
	if hasDoc {
		b.WriteString("\n> 口径：`doc` 那套是文档层集 —— hit@k 指**真值文件（`rel`）出现在前 k**，不是会话命中；")
		b.WriteString("它与上面几套的会话 hit@k **不可混比**。它由 `bench doc` 跑（`bench sweep` 按集格式自动分派）。\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// writeBaselineDoc 把生成的表写进文档的标记区（只替换标记之间的内容）。
//
// 为什么只换标记区而不是整页生成：这一页还有口径说明、负结果与纪律，那些是人写的；
// 越界重写会把它们冲掉。找不到标记就报错退出 —— 生成器不去猜"该往哪写"。
func writeBaselineDoc(path, block string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	body := string(raw)
	i := strings.Index(body, baselineDocBegin)
	j := strings.Index(body, baselineDocEnd)
	if i < 0 || j < i {
		return fmt.Errorf("%s 里找不到标记 %q / %q（先手工加一对，生成器不猜位置）", path, baselineDocBegin, baselineDocEnd)
	}
	next := body[:i+len(baselineDocBegin)] + "\n\n" + block + "\n\n" + body[j:]
	if next == body {
		return nil // 内容没变就不碰文件（避免 mtime 抖动与无意义的 diff）
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(next), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// baselineTableOnly 只留表格行：比对时忽略"生成于 …"那一行（时间必然不同）。
func baselineTableOnly(s string) string {
	var out []string
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); strings.HasPrefix(t, "|") {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

// baselineDocPath 找 docs/实测与基线.md（doctor 常在子目录里跑）。
func baselineDocPath() string {
	for _, p := range []string{"docs/实测与基线.md", "../docs/实测与基线.md", "../../docs/实测与基线.md"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// checkBaselineDoc 体检里的「文档里的基线表与库内同版本成绩是否逐格一致」。
//
// 为什么要它（2026-12-06）：docs/实测与基线.md 自称"数字口径的唯一出处"，而它钉的是
// 688/633，库里最新批次是 684/629 —— 两边零交集，谁也不知道该信哪个。现在表由
// `mnemo bench baseline --write-doc` 生成，doctor 负责在漂移时报出来（含修复命令）。
func checkBaselineDoc(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	// 排除表的两条体检挂在这里（2026-12-10）：doctor 只有这一个出口同时拿着 store.DB
	// 与「评测口径自检」这一节；两条都只报不写，误改排除表会让整套成绩不可归因。
	benchExcludeDoctorChecks(warn, ok, db)
	path := baselineDocPath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	body := string(raw)
	i := strings.Index(body, baselineDocBegin)
	j := strings.Index(body, baselineDocEnd)
	if i < 0 || j < i {
		return // 这段还没被生成器接管：不算问题（但也就没人为它的一致性负责）
	}
	all, err := db.LatestBenchResults()
	if err != nil {
		return
	}
	// 与 --write-doc 同一口径：停用的集（queries / queries-v2）不进文档表，比对也不能要求它们在场。
	// 开发构建（`v0.5.3-dirty`）跑 doctor 是常态：baselineRowsFor 与 --write-doc 共用同一处退化，
	// 否则会给出"跑 --write-doc"这条在同一二进制下必被拒的修法（2026-12-08 审查 medium）。
	rows, used := baselineRowsFor(all, version, commit, "")
	rows = dropRetiredSets(rows)
	if len(rows) == 0 {
		fmt.Fprintf(out, "· 基线文档：库里没有本版本（%s@%s）的成绩，%s 的表暂时无法核对 → %s\n",
			version, commit, path, benchEvalHint())
		return
	}
	got := baselineTableOnly(body[i+len(baselineDocBegin) : j])
	want := baselineTableOnly(baselineDocBlock(rows, time.Now().Format("2006-01-02 15:04"), used, commit, len(all) > 0))
	if got == want {
		note := ""
		if used != version {
			note = fmt.Sprintf("；本进程是 %s，按 %s 的成绩核对", version, used)
		}
		ok("基线文档 %s 与库内成绩逐格一致（%d 套集 · %s%s）", filepath.Base(path), len(rows), used, note)
		return
	}
	warn("基线文档 %s 与库内成绩不一致（文档是旧数，或库里有更新的一轮）：%s → mnemo bench baseline --write-doc %s",
		filepath.Base(path), firstDiffLine(got, want), path)
}

// firstDiffLine 第一处差异的短说明（把整张表糊进体检没有意义）。
func firstDiffLine(got, want string) string {
	g := strings.Split(got, "\n")
	w := strings.Split(want, "\n")
	for k := 0; k < len(g) || k < len(w); k++ {
		var a, b string
		if k < len(g) {
			a = g[k]
		}
		if k < len(w) {
			b = w[k]
		}
		if a != b {
			return fmt.Sprintf("第 %d 行 文档=%q 库内=%q", k+1, clipLine(a, 60), clipLine(b, 60))
		}
	}
	return "行数不同"
}

func clipLine(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// promoteBaseline 把快照里"签过字"的成绩行搬进活库（只读快照，不在活库上跑评测）。
//
// 为什么需要这一步（2026-12-06）：周回归的评测一律跑在快照上（活库会被 maintain 重建页/卡、
// 当前会话还在涨），而 `--save` 只写快照 —— 于是活库里永远看不到新成绩：doctor 对着一堆
// 「不可归因」的 12-05 旧行，文档表也没法生成。promote 是两者之间唯一的桥，
// 而且**只搬签字完整的行**（有版本、有快照路径）；活库自己不再跑评测。
func promoteBaseline(live *store.DB, snapPath string) (int, error) {
	// 源与目标同一个库：搬运只会把行重写一遍（以前还会把时间戳刷成 now），不是一次测量。
	if sfi, err := os.Stat(snapPath); err == nil {
		if lfi, err2 := os.Stat(live.Path()); err2 == nil && os.SameFile(sfi, lfi) {
			return 0, fmt.Errorf("--promote 的源与目标指向同一个库（%s）：搬运不会带来新成绩，拒绝执行", snapPath)
		}
	}
	snap, err := store.OpenRead(snapPath)
	if err != nil {
		return 0, err
	}
	defer snap.Close()
	rows, err := snap.LatestBenchResults()
	if err != nil {
		return 0, err
	}
	type group struct {
		set, tier, mode string
		prov            store.BenchProvenance
	}
	groups := map[group][]store.BenchResult{}
	var order []group
	for _, r := range rows {
		if r.Version == "" {
			continue // 没签字的不搬：搬过去只是换一堆"不可归因"
		}
		// 口径要用**盘上原值**（RerankRaw/RerankDegradedRaw）。读路径会把 base 行的错口径
		// 归一成 off/0；promote 是唯一跨库写通道，用归一后的值搬就等于“改写历史”并把
		// 不可归因的证据（原状态 + 降级次数）一起抹掉（2026-12-08 审查）。
		rerank, degraded := r.Rerank, r.RerankDegraded
		if r.RerankRaw != "" {
			rerank = r.RerankRaw
		}
		if r.RerankDegradedRaw > 0 {
			degraded = r.RerankDegradedRaw
		}
		g := group{r.Set, r.Tier, r.Mode, store.BenchProvenance{
			Version: r.Version, Commit: r.Commit, BinPath: r.BinPath, Snapshot: r.Snapshot,
			Rerank: rerank, RerankDegraded: degraded}}
		if _, ok := groups[g]; !ok {
			order = append(order, g)
		}
		groups[g] = append(groups[g], r)
	}
	var n int
	for _, g := range order {
		rs := groups[g]
		if err := live.SaveBenchResults(g.set, g.tier, g.mode, rs, rs[0].SessionsAt, g.prov); err != nil {
			return n, err
		}
		n += len(rs)
	}
	return n, nil
}

// dropRetiredSets 去掉不在 eval-sets.txt 白名单里的集。
//
// 白名单从行里的 set_path 同目录读（不依赖 cwd）：doctor 与文档生成走同一处判定，
// 否则"体检说这套不算数、文档表里却还在"。
func dropRetiredSets(rows []baselineMatrix) []baselineMatrix {
	if len(rows) == 0 {
		return rows
	}
	manifest, known := evalManifestSets(filepath.Dir(rows[0].set))
	if !known {
		return rows
	}
	out := rows[:0]
	for _, m := range rows {
		if manifest[setBaseName(m.set)] {
			out = append(out, m)
		}
	}
	return out
}

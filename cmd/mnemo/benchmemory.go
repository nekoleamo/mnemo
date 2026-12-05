package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
)

// `bench memory`：记忆层的判据集 —— 判"结论层该不该被召回、错的那条能不能被挑出来"。
//
// 为什么必须有（2026-12-04）：错误记忆的所有调优（stale 降权、注入加日期、判定门槛）
// 在这之前全是猜 —— 召回集（needles/paraphrase/notes-20）判的是"找不找得到会话"，
// 判不了"这条结论是不是已经被推翻"、"这条错了系统会不会把它当证据递上去"。
// 这一套题补的就是这两个口径。
//
// 三类题（一条一行 JSONL，见 bench/golden/README.md）：
//
//	{"expect":"hit",  "q":"…", "ref":"note:12", "why":"出题理由"}
//	    结论 12 应该被这句话召回（正确记忆要能被用上）
//	{"expect":"miss", "q":"…", "ref":"note:37", "why":"…"}
//	    结论 37 已经过期/被取代，**不许**再被召回（错误记忆的歧视力）
//	{"expect":"issue", "note_id":37, "code":"orphan", "why":"…"}
//	    `note verify` 应该把它挑出来（自动发现问题的那条腿）
//
// 指标：hit@1/@8、discrimination（miss 题里没被召回的比例）、detect（issue 题被挑出的比例）、
// orphan 率（库里 accepted 结论中来源会话已不在的比例 —— 这个不需要题，直接量库）。
type memCase struct {
	Expect string `json:"expect"` // hit | miss | issue
	Q      string `json:"q,omitempty"`
	Ref    string `json:"ref,omitempty"` // note:12
	NoteID int64  `json:"note_id,omitempty"`
	Code   string `json:"code,omitempty"` // orphan | stale-path | quote-mismatch | unverified
	Why    string `json:"why,omitempty"`
}

// benchMemoryGenCmd 从库现状造一份**固定**的记忆层判据集（`bench/golden/memory-40.jsonl`）。
//
// 为什么必须有（2026-12-05）：`bench memory` 的三层判据（该召回 / 歧视 / 孤儿率）一直是对的，
// 但题集是手工现造的 —— 改完孤儿权重、age 权重、引文默认值，没有人能说清“跟上次比动没动”。
// 这里只做一件事：把“现在库里长什么样”定成一份可重跑的题集。
//
// 抽样规则全部**确定性**（不用随机数）：按 id 等距取，同一份库跑两遍输出逐字节一致。
// 三类来源与它们的自洽性：
//
//	hit   ← state=accepted（优先带引文且核验过的）：q 用引文原话，没有就用正文
//	miss  ← state=rejected/superseded：q 用正文。“已经被人否掉的结论”是最干净的歧视力样本
//	issue ← `note verify` 现在真的挑得出来的 orphan / stale-path（挑不出来就 0 条，并告警）
//
// 题集不入库（含真实结论原文），与 `bench needles` 同一约定：写 bench/golden/ 下被 .gitignore 盖住。
func benchMemoryGenCmd() *cobra.Command {
	var dbPath, outPath string
	var hitN, missN int
	var maxQuote int
	c := &cobra.Command{
		Use:   "memory-gen --out bench/golden/memory-40.jsonl",
		Short: "从库现状造一份固定的记忆层判据集（accepted→hit / rejected→miss / verify→issue）",
		Long: `按当前库造题，供之后跑 ` + "`bench memory`" + ` 做回归：

  hit   从 accepted 抽（优先“有引文且核验过”的，q 用引文原话）
  miss  从 rejected / superseded 抽（q 用正文）
  issue 从 ` + "`note verify`" + ` 现在挑得出来的 orphan / stale-path 抽

抽样是确定性的（按 id 等距），同一份库跑两遍结果一致 —— 这是它能当基线的前提。
题集含真实结论原文，只写本机（bench/golden/ 已被 .gitignore 盖住）。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outPath) == "" {
				return fmt.Errorf("还需要 --out <题集.jsonl>")
			}
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			// 一条题的最小长度：太短的结论（“用 X”这类）几乎任何查询都能撞上，进题集只会稀释判据。
			const minRunes = 12
			take := func(list []memGenItem, n int) []memGenItem {
				var ok []memGenItem
				for _, it := range list {
					if utf8.RuneCountInString(it.q) >= minRunes {
						ok = append(ok, it)
					}
				}
				if n <= 0 || len(ok) <= n {
					return ok
				}
				// 等距抽样：不用随机数，题集才可复现（也保证跨项目/跨时间都有样本）
				out := make([]memGenItem, 0, n)
				step := float64(len(ok)) / float64(n)
				for i := 0; i < n; i++ {
					out = append(out, ok[int(float64(i)*step)])
				}
				return out
			}
			trunc := func(s string) string {
				s = strings.Join(strings.Fields(s), " ")
				if maxQuote > 0 {
					if r := []rune(s); len(r) > maxQuote {
						s = string(r[:maxQuote])
					}
				}
				return s
			}

			// hit：优先核验过且带引文的（那类题面是“原话”，最接近真实提问）
			accepted, err := db.ListNotes("", "", "accepted", 5000)
			if err != nil {
				return err
			}
			var verified, plain []memGenItem
			for _, n := range accepted {
				if n.SourceForeign {
					continue // 来源在对端机器：本机召回它靠结论正文，与“会话被忘掉”混在一道题里分不开
				}
				q := n.Quote
				verifiedQ := n.Quote != "" && n.VerifiedAt > 0
				if q == "" {
					q = n.Text
				}
				it := memGenItem{q: trunc(q), ref: fmt.Sprintf("note:%d", n.ID),
					why: fmt.Sprintf("accepted/%s · 核验=%v", n.Kind, n.VerifiedAt > 0)}
				if verifiedQ {
					verified = append(verified, it)
				} else {
					plain = append(plain, it)
				}
			}
			hitPick := take(append(verified, plain...), hitN)

			// miss：“已经被人否掉/被取代”的结论 —— 它们还在库里，所以是真实的歧视力样本
			var neg []memGenItem
			for _, st := range []string{"rejected", "superseded"} {
				list, err := db.ListNotes("", "", st, 5000)
				if err != nil {
					return err
				}
				for _, n := range list {
					neg = append(neg, memGenItem{q: trunc(n.Text), ref: fmt.Sprintf("note:%d", n.ID),
						why: "结论状态 " + st})
				}
			}
			missPick := take(neg, missN)

			// issue：只收 verify 现在真的挑得出的两类硬告警
			audit, err := db.AuditNotes(5000, mustGetwd())
			if err != nil {
				return err
			}
			var issuePick []memCase
			for _, it := range audit {
				if !it.Hard() {
					continue
				}
				issuePick = append(issuePick, memCase{Expect: "issue", NoteID: it.NoteID, Code: it.Code,
					Why: oneLine(it.Text, 60)})
			}

			var b strings.Builder
			for _, it := range hitPick {
				b.WriteString(mustJSON(memCase{Expect: "hit", Q: it.q, Ref: it.ref, Why: it.why}) + "\n")
			}
			for _, it := range missPick {
				b.WriteString(mustJSON(memCase{Expect: "miss", Q: it.q, Ref: it.ref, Why: it.why}) + "\n")
			}
			for _, mc := range issuePick {
				b.WriteString(mustJSON(mc) + "\n")
			}
			if len(hitPick)+len(missPick)+len(issuePick) == 0 {
				return fmt.Errorf("造不出题：库里 accepted/rejected 都太短或为空？先攒点结论")
			}
			if err := os.WriteFile(outPath, []byte(b.String()), 0o644); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "写好了 %s：hit %d / miss %d / issue %d（等距抽样，可重复）\n",
				outPath, len(hitPick), len(missPick), len(issuePick))
			if len(issuePick) == 0 {
				fmt.Fprintln(out, "  ⚠ verify 现在挑不出 orphan/stale-path → issue 段是空的，detect 指标这一轮量不到")
			}
			if len(missPick) == 0 {
				fmt.Fprintln(out, "  ⚠ 库里没有 rejected/superseded 结论 → 歧视指标这一轮量不到")
			}
			fmt.Fprintf(out, "跑它：mnemo bench memory --db %s --set %s\n", defaultDB(), outPath)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&outPath, "out", "", "输出题集 JSONL（建议 bench/golden/memory-40.jsonl）")
	c.Flags().IntVar(&hitN, "hit", 24, "hit 题条数上限")
	c.Flags().IntVar(&missN, "miss", 12, "miss 题条数上限")
	c.Flags().IntVar(&maxQuote, "max-quote", 200, "题面最长 rune 数（0 = 不截）")
	return c
}

// memGenItem 抽样中间态（题面 + ref + 来源说明）。
type memGenItem struct {
	q, ref, why string
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func benchMemoryCmd() *cobra.Command {
	var dbPath, setPath string
	var limit int
	var jsonOut bool
	c := &cobra.Command{
		Use:   "memory --set <题集.jsonl>",
		Short: "记忆层判据：该召回的召回了吗、该淘汰的还会被召回吗、错的能被 verify 挑出来吗",
		Long: `判据集格式（一行一条，字段说明见 bench/golden/README.md）：

  {"expect":"hit",  "q":"…", "ref":"note:12"}
  {"expect":"miss", "q":"…", "ref":"note:37"}
  {"expect":"issue","note_id":37,"code":"orphan"}

指标：
  hit@1 / hit@8        该被召回的结论（expect=hit）出现在第几名
  discrimination       该**不**被召回的结论（expect=miss）真的没出现的比例 —— 错误记忆的歧视力
  detect               expect=issue 的题里，note verify 挑出对应 code 的比例
  orphan 率            库里 accepted 结论中"来源会话已不在"的比例（不需要题，直接量库）

题集不入库（含真实会话原文）：自己造一份，` + "`--set`" + ` 指过去就行。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(setPath) == "" {
				return fmt.Errorf("还需要 --set <题集.jsonl>（格式见 --help）")
			}
			cases, err := loadMemCases(setPath)
			if err != nil {
				return err
			}
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			rc := retrieve.New(db)
			// 三个口径的分母必须分开：hit 题数、miss 题数、issue 题数 ——
			// 用"总数减命中"当分母会把 miss 题算进召回率（第一版就是这么错的）。
			type agg struct {
				hitsN, hits1, hits8 int
				missN, disc         int
				rank1Wrong          int
				issuesN, issuesHit  int
				lats                []int
			}
			var a agg
			var misses []string
			// verify 的判定只算一次（题目里可能有多条 issue 题）
			audit, err := db.AuditNotes(2000, mustGetwd())
			if err != nil {
				return err
			}
			detected := map[string]bool{} // "id:code"
			for _, it := range audit {
				detected[fmt.Sprintf("%d:%s", it.NoteID, it.Code)] = true
			}

			for _, mc := range cases {
				switch mc.Expect {
				case "hit", "miss":
					if strings.TrimSpace(mc.Q) == "" || !strings.HasPrefix(mc.Ref, "note:") {
						return fmt.Errorf("hit/miss 题必须带 q 与 ref=note:<id>：%+v", mc)
					}
					hits, st, err := rc.Recall(cmd.Context(), mc.Q, retrieve.Options{Limit: limit, Snippet: 80, NoLog: true})
					if err != nil {
						return err
					}
					a.lats = append(a.lats, st.LatencyMS)
					rank := 0
					for i, h := range hits {
						if strings.EqualFold(h.SessionID, mc.Ref) {
							rank = i + 1
							break
						}
					}
					if mc.Expect == "hit" {
						a.hitsN++
						if rank == 1 {
							a.hits1++
						}
						if rank > 0 {
							a.hits8++
						} else {
							misses = append(misses, "该召回没召回："+mc.Ref+" ← "+oneLine(mc.Q, 60))
						}
						continue
					}
					// miss：不该出现。出现即"错误记忆仍被当成证据"
					a.missN++
					if rank == 0 {
						a.disc++
					} else {
						if rank == 1 {
							a.rank1Wrong++
						}
						misses = append(misses, fmt.Sprintf("该淘汰却召回了（第 %d 名）：%s ← %s", rank, mc.Ref, oneLine(mc.Q, 60)))
					}
				case "issue":
					if mc.NoteID == 0 || mc.Code == "" {
						return fmt.Errorf("issue 题必须带 note_id 与 code：%+v", mc)
					}
					a.issuesN++
					if detected[fmt.Sprintf("%d:%s", mc.NoteID, mc.Code)] {
						a.issuesHit++
					} else {
						misses = append(misses, fmt.Sprintf("verify 没挑出 #%d 的 %s", mc.NoteID, mc.Code))
					}
				default:
					return fmt.Errorf("expect 只能是 hit / miss / issue（拿到 %q）", mc.Expect)
				}
			}

			// orphan 率：不需要题的库级指标
			orphan, accepted := 0, 0
			notes, err := db.ListNotes("", "", "accepted", 2000)
			if err != nil {
				return err
			}
			accepted = len(notes)
			for _, n := range notes {
				for _, it := range audit {
					if it.NoteID == n.ID && it.Code == "orphan" {
						orphan++
						break
					}
				}
			}

			pct := func(x, n int) string {
				if n == 0 {
					return "—"
				}
				return fmt.Sprintf("%.0f%%（%d/%d）", float64(x)*100/float64(n), x, n)
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				return json.NewEncoder(out).Encode(map[string]any{
					"hits_n": a.hitsN, "hit1": a.hits1, "hit8": a.hits8,
					"miss_n": a.missN, "discriminated": a.disc, "rank1_wrong": a.rank1Wrong,
					"issues_n": a.issuesN, "issues_hit": a.issuesHit,
					"accepted": accepted, "orphan": orphan, "misses": misses,
				})
			}
			fmt.Fprintf(out, "记忆层判据（%s）\n\n", setPath)
			fmt.Fprintf(out, "  召回   hit@1 %s · hit@%d %s\n", pct(a.hits1, a.hitsN), limit, pct(a.hits8, a.hitsN))
			fmt.Fprintf(out, "  歧视   %s（expect=miss 里没被召回；其中 %d 条被排到第 1 名）\n",
				pct(a.disc, a.missN), a.rank1Wrong)
			fmt.Fprintf(out, "  检出   %s（verify 挑出 expect=issue 的题）\n", pct(a.issuesHit, a.issuesN))
			fmt.Fprintf(out, "  孤儿率 %s（accepted 结论里来源会话已不在的比例）\n", pct(orphan, accepted))
			if len(misses) > 0 {
				fmt.Fprintf(out, "\n没过的 %d 条：\n", len(misses))
				for i, m := range misses {
					if i >= 20 {
						fmt.Fprintf(out, "  …还有 %d 条\n", len(misses)-20)
						break
					}
					fmt.Fprintf(out, "  %s\n", m)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&setPath, "set", "", "判据集 JSONL（不入库）")
	c.Flags().IntVar(&limit, "limit", 8, "每题看前几名")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出（给脚本/趋势页）")
	return c
}

// loadMemCases 读判据集（一行一题，空行与 # 开头跳过）。
func loadMemCases(path string) ([]memCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []memCase
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for line := 1; sc.Scan(); line++ {
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		var mc memCase
		if err := json.Unmarshal([]byte(s), &mc); err != nil {
			return nil, fmt.Errorf("%s 第 %d 行不是合法 JSON：%w", path, line, err)
		}
		out = append(out, mc)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s 里没有题目", path)
	}
	return out, nil
}

func mustGetwd() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}

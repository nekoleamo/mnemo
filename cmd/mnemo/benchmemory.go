package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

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

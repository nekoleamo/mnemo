package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// bench relset：从**声明边**生成关系问题集（M4 的评测件，方案 §8.6）。
//
// 为什么需要它：关系通道的判据是"hit@3 +≥6"（+3 在统计上不显著，见方案 §9.3），
// 而这个数字只能靠一套"答案是关系对端"的问题来量 —— 现成的八套集里没有这类题。
//
// 造题的硬规则是**只留词面不相似的对**（jac < 0.12）：
//   - 词面相似的对照样，词法通道本来就能连上，考它们说明不了关系通道有用；
//   - 词面不相似的两条，关系（人写下的断言）是唯一线索 —— 那才是这条通道的战场。
//
// 必须诚实标注：查询由**源笔记标题**生成，不是真实提问；所以判据只看"开/关关系通道的差"，
// 不看绝对分（绝对分天然偏低，因为词面不重叠）。
func benchRelSetCmd() *cobra.Command {
	var (
		dbPath string
		out    string
		maxJac float64
		kinds  string
	)
	c := &cobra.Command{
		Use:   "relset",
		Short: "从声明边生成关系问题集（M4 用：只留词面不相似的对，双向出题）",
		Long: `从笔记的**声明关系**生成评测集（两题一对：A→B 与 B→A）。

每条形如：
  {"q": "<A 的标题>", "kind": "rel", "expect_session": "note:<B>", "rel": "depends_on", "jac": 0.08}

只用词面不相似的对（--max-jac，默认 0.12）：词面相似的那些，词法通道本来就能连上，
考它们说明不了关系通道有没有用。区间与"关系通道只在词法饿着时才开"的口径是同一条道理。

⚠ 这是**合成题**（查询由源笔记标题生成，不是真实提问）：判据只看开/关两次的差，
不看绝对分。判据门槛见方案 §9.3（40 题 +6 才算显著）。

  mnemo bench relset --out bench/golden/rel-set.jsonl
  mnemo bench eval --db X --set bench/golden/rel-set.jsonl            # 基线
  MNEMO_NOTE_REL_W=0.3 mnemo bench eval --db X --set bench/golden/rel-set.jsonl   # 开了关系通道`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			allowed := map[string]bool{}
			for _, k := range strings.Split(kinds, ",") {
				if k = strings.TrimSpace(k); k != "" {
					allowed[k] = true
				}
			}
			pairs, err := db.NoteDeclaredPairs()
			if err != nil {
				return err
			}

			var rows []needle
			var kept, skippedJac, skippedKind int
			for _, p := range pairs {
				if len(allowed) > 0 && !allowed[p.Kind] {
					skippedKind++
					continue
				}
				if p.Jac >= maxJac {
					skippedJac++
					continue
				}
				kept++
				// 双向各一题：从 A 问 B，从 B 问 A。两个方向的词面线索不同，
				// 只出一题会漏掉"其中一端更容易被词法命中"的那种偏差。
				rows = append(rows,
					// note 里带 src：判"关系通道能不能救"时要知道**源侧**有没有进候选
					// （源没进候选就无从拉起，那类题关系通道救不了）。
					needle{Q: titleOf(p.SrcText, 40), Kind: "rel",
						Expect: store.NoteSessionRef(p.Dst),
						Note:   fmt.Sprintf("%s；jac=%.3f；src=%s", p.Kind, p.Jac, store.NoteSessionRef(p.Src))},
					needle{Q: titleOf(p.DstText, 40), Kind: "rel",
						Expect: store.NoteSessionRef(p.Src),
						Note:   fmt.Sprintf("%s；jac=%.3f；src=%s；反向", p.Kind, p.Jac, store.NoteSessionRef(p.Dst))},
				)
			}

			// 按查询去重：双向出题时如果两端标题相同（比如都以「mnemo B2 …」开头），
			// 会得到两条一模一样的题 —— 配对统计里重复样本会被算两遍，把假象放大。
			seen := map[string]bool{}
			var uniq []needle
			for _, r := range rows {
				if seen[r.Q] {
					continue
				}
				seen[r.Q] = true
				uniq = append(uniq, r)
			}
			dup := len(rows) - len(uniq)
			rows = uniq

			f, err := os.Create(out)
			if err != nil {
				return err
			}
			defer f.Close()
			w := bufio.NewWriter(f)
			enc := json.NewEncoder(w)
			for _, r := range rows {
				if err := enc.Encode(r); err != nil {
					return err
				}
			}
			if err := w.Flush(); err != nil {
				return err
			}

			outW := cmd.OutOrStdout()
			fmt.Fprintf(outW, "已生成 %s：%d 题（声明对 %d，留 %d；词面太像跳过 %d，类型不对跳过 %d，重复标题去掉 %d）\n",
				out, len(rows), len(pairs), kept, skippedJac, skippedKind, dup)
			if len(rows) < 40 {
				fmt.Fprintf(outW, "⚠ 只有 %d 题：40 题 +6 才算统计显著（方案 §9.3），这个题量只能看趋势\n", len(rows))
			}
			fmt.Fprintln(outW, "跑基线：mnemo bench eval --db <库> --set "+out)
			fmt.Fprintln(outW, "再跑开启：MNEMO_NOTE_REL_W=0.3 mnemo bench eval --db <库> --set "+out)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&out, "out", "bench/golden/rel-set.jsonl", "输出文件（.jsonl 不入库）")
	c.Flags().Float64Var(&maxJac, "max-jac", 0.12, "只留词面相似度低于它的对（关系是唯一线索）")
	c.Flags().StringVar(&kinds, "kinds", "supersedes,depends_on,derived_from,contradicts", "纳入的声明类型")
	return c
}

// titleOf 取笔记首句当查询（与召回侧 noteTitle 同一口径：遇到句号/换行就断）。
//
// 为什么要它而不是整段：查询太长会把关系题变成"复述题"—— 整段丢进去词面命中太多了，
// 词面不相似的对就测不出"关系把它拉进来"这件事。
func titleOf(text string, n int) string {
	s := strings.Join(strings.Fields(text), " ")
	if i := strings.IndexAny(s, "。！？!?\n"); i > 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) > n {
		s = string(r[:n])
	}
	return s
}

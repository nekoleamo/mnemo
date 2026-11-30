package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// note rel / note rels：**声明**笔记之间的关系（v15，关系当一等公民）。
//
// 与 `note links` 的分工（这张表里住着三种边，命令也分两类）：
//
//	note links   算出来的边：零模型 bigram 相似度（lexical）+ 模型判的矛盾（judged）
//	note rel(s)  **写时声明的边**（declared）：人说"这条取代那条"，带证据
//
// 为什么不合并：算出来的边可以随时重建、可以被更好的算法替换；声明是断言，
// 一旦写了就代表"当时有人看着证据下过判断"，重建不能碰它。两者的置信来源不同，
// 混在一个命令里迟早会有人用重建去"整理"掉别人的判断（B2 那轮 `--build` 清掉
// 25 条 compatible 就是这种事故的预演）。

func noteRelCmd() *cobra.Command {
	var (
		dbPath   string
		evidence string
		why      string
		rm       bool
		asJSON   bool
	)
	c := &cobra.Command{
		Use:   `rel <src> <kind> <dst> [--evidence "…"]`,
		Short: "声明一条笔记关系（必须带证据）：supersedes/contradicts/depends_on/derived_from/related",
		Long: `声明笔记之间的关系。**证据必填** —— 写结论的时候证据就在手里，给不出证据就说明这条关系是猜的。

类型（按可核验性从高到低）：
  supersedes   这条结论取代了 #dst（顺手把 #dst 标成 superseded —— 防两条矛盾结论同时进注入）
  contradicts  与 #dst 结论相反，但没定谁对（不改状态，等人裁决）
  depends_on   这条成立的前提是 #dst
  derived_from 由 #dst 推出
  related      只说相关（弱边）

例：
  mnemo note rel 162 supersedes 37 --evidence "note:37 说默认关；这次实测开了反而掉 hit@1"
  mnemo note rel 162 depends_on 12 --evidence "cat:internal/tier/tier.go" --why "档位闸的顺序依赖它"
  mnemo note rel 162 supersedes 37 --rm        # 删掉这条声明（算出来的边不受影响）

看一条笔记的关系：mnemo note rels 162`,
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, err := parseNoteID(args[0])
			if err != nil {
				return err
			}
			kind := strings.TrimSpace(args[1])
			dst, err := parseNoteID(args[2])
			if err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			if rm {
				n, err := db.DeleteNoteRel(src, dst, kind)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "已删除 #%d -%s-> #%d 的声明 %d 条\n", src, kind, dst, n)
				return nil
			}

			created, err := db.DeclareNoteRel(store.NoteRel{
				Src: src, Dst: dst, Kind: kind, Evidence: evidence, Why: why,
			})
			if err != nil {
				return err
			}
			verb := "改写"
			if created {
				verb = "已声明"
			}
			if asJSON {
				return json.NewEncoder(out).Encode(map[string]any{"src": src, "dst": dst, "kind": kind, "created": created})
			}
			fmt.Fprintf(out, "%s #%d -%s-> #%d（证据：%s）\n", verb, src, kind, dst, evidence)
			if kind == "supersedes" {
				fmt.Fprintf(out, "#%d 已标为 superseded（不再进召回；用 `mnemo note state %d accepted` 可恢复）\n", dst, dst)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&evidence, "evidence", "", "证据（必填）：原文片段 / note:<id> / <session>#<turn>")
	c.Flags().StringVar(&why, "why", "", "一行理由（显示用）")
	c.Flags().BoolVar(&rm, "rm", false, "删除这条声明边")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

func noteRelsCmd() *cobra.Command {
	var (
		dbPath string
		asJSON bool
		stats  bool
		cands  bool
		limit  int
		minJac float64
		maxJac float64
	)
	c := &cobra.Command{
		Use:   "rels [id]",
		Short: "看一条笔记的声明关系与候选目标；--stats 看覆盖率、--cands 列全库候选对",
		Long: `不带 id 且 --stats：声明边覆盖率（方案 §4.5 的门：覆盖 ≥15% accepted 笔记、证据缺失必须为 0）。

不带 id 且 --cands：列出“相似度在 0.08~0.3、尚未声明关系”的笔记对（M4 的前置工具）。
这是攒声明边唯一不动用模型的路：人看这几十对，确实有关系的才写一条。
为什么区间是这么定的：>0.3 是“重复/改写”（走 note dedupe），<0.08 人自己也看不出关系。

覆盖率是"关系当一等公民"这个方向最直接的体检指标：如果两周后它还是个位数，
结论就不是"抽取算法不行"，而是"连写时都没人愿意声明关系"。`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			if cands {
				pairs, err := db.NoteRelPairCandidates(minJac, maxJac, limit)
				if err != nil {
					return err
				}
				if asJSON {
					return json.NewEncoder(out).Encode(pairs)
				}
				if len(pairs) == 0 {
					fmt.Fprintf(out, "没有候选对（%.2f ≤ 相似度 ≤ %.2f 且未声明）\n", minJac, maxJac)
					return nil
				}
				fmt.Fprintf(out, "候选对 %d 组（人判定，确有关系的才写；相似度 >0.3 属“重复”，用 note dedupe）\n\n", len(pairs))
				for i, p := range pairs {
					fmt.Fprintf(out, "%2d. %.3f  #%d ↔ #%d  %s\n", i+1, p.Jac, p.A, p.B, oneLine(p.AText, 72))
					fmt.Fprintf(out, "                     %s\n", oneLine(p.BText, 72))
					fmt.Fprintf(out, "     确有就写：mnemo note rel %d <kind> %d --evidence \"…\"\n\n", p.A, p.B)
				}
				return nil
			}

			if stats || len(args) == 0 {
				st, err := db.NoteRelStats()
				if err != nil {
					return err
				}
				rate := 0.0
				if st.Accepted > 0 {
					rate = float64(st.Notes) / float64(st.Accepted)
				}
				if asJSON {
					return json.NewEncoder(out).Encode(st)
				}
				fmt.Fprintf(out, "声明边 %d 条（失效 %d），涉及笔记 %d 条 / accepted %d 条 = 覆盖 %.1f%%（门 15%%）\n",
					st.Total, st.Stale, st.Notes, st.Accepted, rate*100)
				if len(st.ByKind) > 0 {
					var kinds []string
					for k := range st.ByKind {
						kinds = append(kinds, k)
					}
					sort.Strings(kinds)
					var parts []string
					for _, k := range kinds {
						parts = append(parts, fmt.Sprintf("%s %d", k, st.ByKind[k]))
					}
					fmt.Fprintf(out, "  按类型：%s\n", strings.Join(parts, " / "))
				}
				if st.NoEvidenc > 0 {
					fmt.Fprintf(out, "  ⚠ 有 %d 条声明边没有证据（应该永远 0 —— 写路径拒收缺证据的边，出现就是被手改过）\n", st.NoEvidenc)
				}
				return nil
			}

			id, err := parseNoteID(args[0])
			if err != nil {
				return err
			}
			rels, err := db.NoteRels(id)
			if err != nil {
				return err
			}
			cands, err := db.NoteRelCandidates(id, 3)
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(out).Encode(map[string]any{"rels": rels, "candidates": cands})
			}
			if len(rels) == 0 {
				fmt.Fprintf(out, "#%d 没有声明关系\n", id)
			} else {
				texts, err := relNoteTexts(db, rels)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "#%d 的声明关系：\n", id)
				for _, r := range rels {
					mark := " "
					if r.Stale {
						mark = "×"
					}
					fmt.Fprintf(out, " %s #%d -%s-> #%d  %s\n", mark, r.Src, r.Kind, r.Dst, relPeerText(texts, r, id))
					fmt.Fprintf(out, "     证据：%s\n", r.Evidence)
					if r.Why != "" {
						fmt.Fprintf(out, "     理由：%s\n", r.Why)
					}
				}
			}
			if len(cands) > 0 {
				fmt.Fprintf(out, "候选（零模型相似度，未声明 —— 要声明就 `mnemo note rel %d <kind> <id> --evidence \"…\"`）：\n", id)
				for _, c := range cands {
					fmt.Fprintf(out, "  #%d  相似度 %.2f\n", c.Dst, c.Weight)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	c.Flags().BoolVar(&stats, "stats", false, "声明边覆盖率（不带 id 时默认就是它）")
	c.Flags().BoolVar(&cands, "cands", false, "列出全库“可能该声明关系”的笔记对（人工过滤）")
	c.Flags().IntVar(&limit, "limit", 40, "（--cands）最多列几对")
	c.Flags().Float64Var(&minJac, "min", 0.08, "（--cands）相似度下限：再不像的人也看不出关系")
	c.Flags().Float64Var(&maxJac, "max", 0.3, "（--cands）相似度上限：再像就是重复/改写（走 note dedupe）")
	return c
}

// relArg 一条待写的声明边（`note add --rel` 的解析结果）。
type relArg struct {
	kind string
	dst  int64
}

// parseNoteRelArgs 解析 `--rel kind:id`。
//
// 为什么在本端就校验类型：写一条错类型的边比不写更糟 —— 它会在 `note rels` 里
// 看起来像个定论，下游（召回加成、失效传播）都会当真。
func parseNoteRelArgs(raws []string) ([]relArg, error) {
	var out []relArg
	for _, raw := range raws {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		// 容忍 kind:id / kind=id / kind->id 三种写法（手敲命令时很容易敲成箭头）
		sep := strings.IndexAny(raw, ":=")
		if sep < 0 {
			if i := strings.Index(raw, "->"); i > 0 {
				sep = i
				raw = raw[:i] + ":" + raw[i+2:]
			}
		}
		if sep < 0 {
			return nil, fmt.Errorf("--rel %q 要写成 kind:id（例如 supersedes:37）", raw)
		}
		kind := strings.TrimSpace(raw[:sep])
		if !store.ValidNoteDeclRel(kind) {
			return nil, fmt.Errorf("--rel 的类型 %q 不合法，可选 %s", kind, strings.Join(store.NoteDeclRelKinds, "/"))
		}
		id, err := parseNoteID(raw[sep+1:])
		if err != nil {
			return nil, err
		}
		out = append(out, relArg{kind: kind, dst: id})
	}
	return out, nil
}

// parseNoteID 解析笔记 id（允许写成 #12）。
func parseNoteID(s string) (int64, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "#")
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("笔记 id 要是正整数（拿到 %q）", s)
	}
	return id, nil
}

// relNoteTexts 批量取关系两端笔记的正文（显示用）。
func relNoteTexts(db *store.DB, rels []store.NoteRel) (map[int64]string, error) {
	var ids []int64
	seen := map[int64]bool{}
	for _, r := range rels {
		for _, id := range []int64{r.Src, r.Dst} {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	notes, err := db.NotesByIDs(ids)
	if err != nil {
		return nil, err
	}
	out := map[int64]string{}
	for id, n := range notes {
		out[id] = truncRunes(n.Text, 60)
	}
	return out, nil
}

// relPeerText 显示关系"另一端"的那句话（自己那端不用重复打印）。
func relPeerText(texts map[int64]string, r store.NoteRel, self int64) string {
	peer := r.Dst
	if peer == self {
		peer = r.Src
	}
	return texts[peer]
}

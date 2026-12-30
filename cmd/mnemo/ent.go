package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/entity"
	"github.com/nekoleamo/mnemo/internal/store"
)

// entCmd 实体层（B1）：把笔记/事实/文档段里的端口、路径、包、命令、env 键、模型名抽成索引。
//
// 为什么是独立命令、不进 MCP 主面：MCP 的 `tools/list` 只有 632 B 的硬预算，
// 而需求侧目前 0 条实体类查询（168 条注入查询里端口 0、配置键 0）。
// 这一层先做成"能查、能量、默认不占任何上下文"的第二屏。
func entCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "ent",
		Short: "实体层：笔记/事实/文档里的端口、路径、包、命令、env、模型名",
		Long: `实体是**派生数据**（零模型抽取，可随时重建）：不进 sync、不进 export。

  mnemo ent build            # 增量抽（maintain 也会顺手跑）
  mnemo ent find 18201       # 哪个端口、谁提过、在哪
  mnemo ent ls --kind path   # 一类里都有哪些、各被提了几次
  mnemo ent stats            # 实体/提及计数、未抽水位

n_mentions=1 的实体默认不展示：v1 实测一次性提及占 25%~67%，几乎全是噪声。`,
	}
	c.AddCommand(entBuildCmd(), entFindCmd(), entLsCmd(), entStatsCmd(), entGraphCmd(), entRelCmd())
	return c
}

func entBuildCmd() *cobra.Command {
	var dbPath, format string
	var limit int
	var force, rel bool
	c := &cobra.Command{
		Use:   "build",
		Short: "增量抽实体提及（按水位；幂等）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if force {
				// 规则改过就必须重建：增量水位会让旧结果永远留着
				if err := db.ResetEntities(); err != nil {
					return err
				}
			}
			st, err := db.ExtractEntities(limit)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if rel {
				// 零模型共现边（B1.5）：只读 entities/mentions，不调模型
				rs, err := db.BuildRuleRelations(limit)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "共现边：topic %d 个 / involves %d 条 / co_occurs %d 条（证据不足跳过 %d）\n",
					rs.Topics, rs.Involves, rs.CoOccurs, rs.Skipped)
			}
			if format == "json" {
				return json.NewEncoder(out).Encode(st)
			}
			fmt.Fprintf(out, "抽完：notes %d / facts %d / cards %d / doc_chunks %d 行 → 提及 %d 条，实体 %d 个\n",
				st.Notes, st.Facts, st.Cards, st.DocChunks, st.Mentions, st.Entities)
			if st.Notes+st.Facts+st.Cards+st.DocChunks == 0 {
				fmt.Fprintln(out, "（没有新增行：水位已是最新）")
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().IntVar(&limit, "limit", 0, "每类源最多处理多少行（0 = 不限）")
	c.Flags().BoolVar(&force, "force", false, "清空重建（抽取规则改过时必须用）")
	c.Flags().BoolVar(&rel, "relations", false, "顺带建零模型共现边（involves / co_occurs，不调模型）")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func entFindCmd() *cobra.Command {
	var dbPath, kind, format string
	var limit, mentions, minN int
	var withRel bool
	c := &cobra.Command{
		Use:   "find <词>",
		Short: "找一个实体：按 kind 分组列提及（带 note:/fact:/doc: 引用）",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			q := strings.Join(args, " ")
			rows, err := db.EntFind(q, kind, limit, mentions)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			var kept []store.EntRow
			var hidden int
			for _, r := range rows {
				if r.N < minN {
					hidden++
					continue
				}
				kept = append(kept, r)
			}
			if format == "json" {
				return json.NewEncoder(out).Encode(jsonSlice(kept))
			}
			if len(kept) == 0 {
				if hidden > 0 {
					fmt.Fprintf(out, "没有 ≥%d 次提及的实体（另有 %d 个只被提过一次：加 --min 1 看）\n", minN, hidden)
					return nil
				}
				fmt.Fprintln(out, "没有命中（先 mnemo ent build）")
				return nil
			}
			lastKind := ""
			for _, r := range kept {
				if r.Kind != lastKind {
					fmt.Fprintf(out, "\n[%s]\n", r.Kind)
					lastKind = r.Kind
				}
				fmt.Fprintf(out, "  %s  （%d 次，最近 %s）\n", r.Key, r.N, fmtTS(r.LastTS))
				for _, m := range r.Mentions {
					ctx := strings.TrimSpace(m.Snippet)
					if ctx == "" {
						ctx = "-"
					}
					fmt.Fprintf(out, "    %-34s %s\n", m.Ref, truncRunes(ctx, 70))
				}
			}
			// --rel：把**带类型的关系**（B2 的出口之一）挂在上面。
			// 只在文本模式下追加：JSON 里塞一张图会让消费方要解析两种形状。
			if withRel && format != "json" && len(kept) > 0 {
				for _, r := range kept[:minInt(3, len(kept))] {
					_, peers, err := db.EntGraph(r.Key, r.Kind, 12)
					if err != nil || len(peers) == 0 {
						continue
					}
					fmt.Fprintf(out, "\n  [%s] 的关系\n", r.Key)
					for _, p := range peers {
						mark := ""
						if p.Source == "llm" {
							mark = "（模型抽）"
						}
						fmt.Fprintf(out, "    --%-11s→ %s %s%s\n", p.Kind, p.Peer.Kind, p.Peer.Key, mark)
					}
				}
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&kind, "kind", "", "只看一类："+strings.Join(entity.Kinds, "|"))
	f.IntVar(&limit, "limit", 20, "最多几个实体")
	f.IntVar(&mentions, "mentions", 3, "每个实体显示几条提及")
	f.IntVar(&minN, "min", 2, "少于几次提及不展示（默认 2：一次性提及多为噪声）")
	f.BoolVar(&withRel, "rel", false, "顺带列出这几个实体的带类型关系（模型抽的会标出来）")
	f.StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func entLsCmd() *cobra.Command {
	var dbPath, kind, format string
	var limit, minN int
	c := &cobra.Command{
		Use:   "ls",
		Short: "列一类实体（各被提了几次）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if kind == "" {
				return fmt.Errorf("要 --kind（%s）", strings.Join(entity.Kinds, "|"))
			}
			rows, err := db.EntList(kind, limit, minN)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(jsonSlice(rows))
			}
			if len(rows) == 0 {
				fmt.Fprintf(out, "[%s] 没有 ≥%d 次提及的实体（先 mnemo ent build）\n", kind, minN)
				return nil
			}
			fmt.Fprintf(out, "[%s] 共 %d 个（≥%d 次提及）\n", kind, len(rows), minN)
			for _, r := range rows {
				fmt.Fprintf(out, "  %-44s %3d 次  最近 %s\n", truncRunes(r.Key, 42), r.N, fmtTS(r.LastTS))
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&kind, "kind", "", "一类："+strings.Join(entity.Kinds, "|"))
	c.Flags().IntVar(&limit, "limit", 20, "最多几条")
	c.Flags().IntVar(&minN, "min", 2, "少于几次提及不展示")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func entStatsCmd() *cobra.Command {
	var dbPath, format string
	c := &cobra.Command{
		Use:   "stats",
		Short: "实体层账目：计数、按 kind 分布、未抽水位",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			total, mentions, byKind, err := db.EntStats()
			if err != nil {
				return err
			}
			notesBG, factsBG, cardsBG, docBG, _ := db.EntBacklog()
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(map[string]any{
					"entities": total, "mentions": mentions, "by_kind": jsonSlice(byKind),
					"backlog": map[string]int{"notes": notesBG, "facts": factsBG, "cards": cardsBG, "doc_chunks": docBG},
				})
			}
			if total == 0 {
				fmt.Fprintln(out, "实体层：空（mnemo ent build 抽一次；maintain 也会顺手跑）")
				return nil
			}
			fmt.Fprintf(out, "实体 %d 个 / 提及 %d 条\n", total, mentions)
			for _, k := range byKind {
				fmt.Fprintf(out, "  %-6s %5d 个 / %6d 次\n", k.Kind, k.Entities, k.Mentions)
			}
			if relTotal, relKinds, pairs, err := db.RelationStats(); err == nil && relTotal > 0 {
				var parts []string
				for _, k := range []string{"involves", "co_occurs"} {
					if n := relKinds[k]; n > 0 {
						parts = append(parts, fmt.Sprintf("%s %d", k, n))
					}
				}
				fmt.Fprintf(out, "边 %d 条（%s；distinct 实体对 %d）\n", relTotal, strings.Join(parts, " / "), pairs)
			}
			fmt.Fprintf(out, "未抽水位：notes %d / facts %d / cards %d / doc_chunks %d\n",
				notesBG, factsBG, cardsBG, docBG)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func entGraphCmd() *cobra.Command {
	var dbPath, kind, format string
	var peers int
	c := &cobra.Command{
		Use:   "graph <词>",
		Short: "看一个实体的一跳关系（零模型共现边；不画图，只列文字）",
		Long: `从某个实体出发列 1-hop 关系：involves（主题涉及什么）、co_occurs（同一段里一起出现）。

为什么只有 1 hop、为什么输出是纯文本：两跳以上的边在这份语料上很稀（note_links 32/124 的教训），
而"图"要渲染才有用 —— 这里的目标是"能读完的一段文字"，给 B2 留一条零成本对账基线。`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			q := strings.Join(args, " ")
			center, rels, err := db.EntGraph(q, kind, peers)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(map[string]any{"center": jsonSlice(center), "relations": jsonSlice(rels)})
			}
			if len(center) == 0 {
				fmt.Fprintln(out, "没有命中（先 mnemo ent build --relations）")
				return nil
			}
			c0 := center[0]
			fmt.Fprintf(out, "%s（%s，%d 次提及）\n", c0.Key, c0.Kind, c0.N)
			if len(rels) == 0 {
				fmt.Fprintln(out, "  （没有边：co_occurs 要求两端各 ≥2 次提及，involves 要求事实主体与实体共现）")
				return nil
			}
			last := ""
			for _, r := range rels {
				if r.Kind != last {
					fmt.Fprintf(out, "  --%s-->\n", r.Kind)
					last = r.Kind
				}
				fmt.Fprintf(out, "    %-6s %-38s %d 次\n", r.Peer.Kind, truncRunes(r.Peer.Key, 36), r.Peer.N)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&kind, "kind", "", "只在某一类里找中心实体")
	f.IntVar(&peers, "peers", 20, "最多列几个邻居")
	f.StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// fmtTS 毫秒时间戳 → 人读；0 = 从没写过。
func fmtTS(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format("01-02 15:04")
}

// minInt 取小（--rel 里最多挂 3 个实体的关系；Go 1.21 的 min 只对 ordered 内建，这里保持一致写法）。
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

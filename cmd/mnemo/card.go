package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/digest"
	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// cardCmd 会话卡：零模型算出来的一眼摘要（title + 结论 + 文件 + 命令）。
//
// 为什么单独一条命令而不藏进 maintain：它是**召回单元**的载体，人要能直接看
// "系统眼里我这个会话是什么"。召回侧把它当第 6 条增强通道（MNEMO_PRIOR_CARD）。
func cardCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "card",
		Short: "会话卡：零模型的会话摘要（title/结论/文件/命令），召回的第 6 条增强通道",
	}
	c.AddCommand(cardBuildCmd(), cardLsCmd(), cardShowCmd())
	return c
}

func cardBuildCmd() *cobra.Command {
	var dbPath, session, writer, exportPath, importPath, fromPath string
	var limit, minEvents int
	var rebuild, clearLead bool
	c := &cobra.Command{
		Use:   "build",
		Short: "建/重建会话卡（只补没有卡或卡比会话旧的；--writer llm 改写首屏）",
		Long: `零模型建卡：结论 / 文件 / 命令三段，取自 events（不调模型）。

写首屏方式（--writer）：
  extractive  （默认）零模型：lead 留空，注入用 digest 的结论段（即改动前的行为）
  llm         模型写“一句话首屏”。**两段式**（mnemo 自己不发模型请求）：
                mnemo card build --writer llm --export /tmp/cards.jsonl
                → llm_cmd 批处理 → mnemo card build --writer llm --import /tmp/cards.out.jsonl --from /tmp/cards.jsonl
              只写 cards.lead（不进 FTS、不参与召回），没标本会话事件 id 的、
              超 120 字符的、多行的 —— 一律丢弃，注入退回 digest。
              ⚠️ card build / maintain 重建卡会把 lead 清空（建卡不写这一栏），重建后重跑一遍。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if clearLead {
				n, err := db.ClearCardLeads()
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "已清空 %d 张卡的首屏（注入回到 digest）\n", n)
				return nil
			}
			if writer == "llm" {
				// pro 档能力：base 档直接拒绕，而不是偷偷退化成 extractive（那样人以为写了，其实没写）
				if err := requireTierFor(db, "card-refine"); err != nil {
					return err
				}
				if !modelcfg.Enabled(db, "card-refine") {
					return fmt.Errorf("card-refine 开关没开：mnemo model on card-refine（配了 llm_cmd 才自动跑）")
				}
				if importPath != "" {
					_, _, err := importCardLLM(db, importPath, fromPath, out)
					return err
				}
				if exportPath == "" {
					return fmt.Errorf("--writer llm 是两段式：先 `--export /tmp/cards.jsonl`（导出素材），\n" +
						"批处理跑完再 `--import /tmp/cards.out.jsonl --from /tmp/cards.jsonl` 回写。\n" +
						"注意：card build / maintain 重建卡会把 lead 清空，重建后需重跑一遍。")
				}
				cards, err := cardsToRefine(db, session, limit, minEvents)
				if err != nil {
					return err
				}
				if len(cards) == 0 {
					// 三种原因要分清，否则用户看着"没有需要改写的卡"不知道下一步做什么
					fmt.Fprintf(out, "没有需要改写首屏的卡（原因之一：lead 都写过了 / 事件数 < --min-events %d / 还没有卡）；\n"+
						"  有卡但事件数不够：--min-events 调小（空间会话不值得调模型）；还没卡：mnemo card build\n", minEvents)
					return nil
				}
				return exportCardLLM(db, cards, exportPath, out)
			}
			if writer != "extractive" {
				return fmt.Errorf("--writer 只支持 extractive | llm（%q 不认识）", writer)
			}
			if session != "" {
				sid, err := resolveSession(db, session)
				if err != nil {
					return err
				}
				card, err := digest.BuildCard(db, sid)
				if err != nil {
					return err
				}
				if _, err := db.UpsertCard(card); err != nil {
					return err
				}
				fmt.Fprintf(out, "已建卡 %s（%d 事件）\n%s\n", sid, card.EventsN, card.Text)
				return nil
			}
			if rebuild {
				// --rebuild：改了抽结论句的算法后，卡并不“过期”（last_event 没变），
				// 不能靠 CardsNeedingBuild 发现 —— 强制全部重算（570 张约 2 s）。
				sids, err := db.AllSessionIDs()
				if err != nil {
					return err
				}
				if limit > 0 && limit < len(sids) {
					sids = sids[:limit]
				}
				built := 0
				for _, sid := range sids {
					card, err := digest.BuildCard(db, sid)
					if err != nil {
						continue
					}
					if _, err := db.UpsertCard(card); err != nil {
						return err
					}
					built++
				}
				with, total, _ := db.CardCoverage()
				fmt.Fprintf(out, "重建卡 %d 张（覆盖 %d/%d 个会话）\n", built, with, total)
				return nil
			}
			n, err := digest.BuildCards(db, limit)
			if err != nil {
				return err
			}
			with, total, _ := db.CardCoverage()
			fmt.Fprintf(out, "建卡 %d 张（覆盖 %d/%d 个会话）\n", n, with, total)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&session, "session", "", "只重建这一个会话（8 位前缀也行）")
	c.Flags().IntVar(&limit, "limit", 0, "最多建几张（0=所有需要建的）")
	c.Flags().BoolVar(&rebuild, "rebuild", false, "全部强制重算（改了抽句算法后必用；卡并不过期）")
	c.Flags().StringVar(&writer, "writer", "extractive", "写首屏方式：extractive（零模型，默认）|llm（两段式模型写，pro 档）")
	c.Flags().StringVar(&exportPath, "export", "", "（--writer llm）导出每张卡的首屏素材到 JSONL，交给 llm_cmd")
	c.Flags().StringVar(&importPath, "import", "", "（--writer llm）回写模型写的首屏；没标出处/超长的卡退回 digest")
	c.Flags().StringVar(&fromPath, "from", "", "（--import）导出文件；批处理输出是 {\"i\":序号} 时按它映射卡 id")
	c.Flags().IntVar(&minEvents, "min-events", 5, "（--writer llm）只改写事件数≥N 的卡（空间会话不值得调模型）")
	c.Flags().BoolVar(&clearLead, "clear-lead", false, "清空全部卡的首屏（回滚：注入回到 digest）")
	return c
}

// cardsToRefine 选要改写的卡：指定会话就那一张，否则按“lead 还空着且事件够多”。
func cardsToRefine(db *store.DB, session string, limit, minEvents int) ([]store.Card, error) {
	if session != "" {
		sid, err := resolveSession(db, session)
		if err != nil {
			return nil, err
		}
		c, err := db.CardBySessionID(sid)
		if err != nil {
			return nil, fmt.Errorf("这个会话还没有卡（先 mnemo card build --session %s）", sid)
		}
		return []store.Card{c}, nil
	}
	return db.CardsNeedingRefine(limit, minEvents)
}

func cardLsCmd() *cobra.Command {
	var dbPath, project string
	var limit int
	c := &cobra.Command{
		Use:   "ls",
		Short: "列出会话卡（最近优先）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			cards, err := db.ListCards(project, limit)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(cards) == 0 {
				fmt.Fprintln(out, "还没有会话卡（mnemo card build；或等 maintain 顺手建）")
				return nil
			}
			for _, c := range cards {
				fmt.Fprintf(out, "%-9s %-24s %s\n", shortID(c.SessionID), oneLine(c.Title, 24), oneLine(c.Digest, 100))
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&project, "project", "", "只看这个项目")
	c.Flags().IntVar(&limit, "limit", 30, "最多几条")
	return c
}

func cardShowCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "show <会话>",
		Short: "看一个会话的卡（建卡输入就是这些，便于判断它为什么被召回）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			sid, err := resolveSession(db, args[0])
			if err != nil {
				return err
			}
			card, err := db.CardBySessionID(sid)
			if err != nil {
				return fmt.Errorf("这个会话还没有卡（mnemo card build --session %s）", sid)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "会话 %s · %s · %s\n", card.SessionID, card.Project, agoText(card.TS))
			fmt.Fprintf(out, "标题：%s\n", card.Title)
			fmt.Fprintf(out, "摘要：%s\n", card.Digest)
			if strings.TrimSpace(card.Lead) != "" {
				fmt.Fprintf(out, "首屏（模型写，注入用）：%s\n", card.Lead)
			} else {
				fmt.Fprintln(out, "首屏：未写（注入用摘要的结论段）")
			}
			fmt.Fprintf(out, "关键词：%s\n", card.Keywords)
			fmt.Fprintf(out, "事件：%d 条（建卡时）· 建卡 %s\n", card.EventsN, agoText(card.BuiltAt))
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

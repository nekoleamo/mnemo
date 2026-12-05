package main

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// noteConflictsCmd 待裁决的相反结论：`note links --judge` 判出来之后，人在这里做决定。
//
// 为什么要这个命令（2026-12-04）：判边（模型离线判"这两条结论相反"）与裁边（人决定谁对）
// 之间以前是断的 —— judged 边默认不进注入（怕误判），于是判出来之后就没人看见，
// 两条相反的结论继续以 accepted 同时参与召回。判边之后缺的就是这张清单。
func noteConflictsCmd() *cobra.Command {
	var dbPath string
	var limit int
	var jsonOut bool
	c := &cobra.Command{
		Use:   "conflicts",
		Short: "列出待裁决的相反结论（谁更新、谁核验过），给出该跑哪条命令",
		Long: `列出**还都活着**的相反结论对（judged 模型判 / declared 人声明）。

  mnemo note conflicts
  mnemo note conflicts --json        # 脚本/GUI

每条给出两边的正文、各自多久没变、有没有核验过（有引文且核对通过），以及建议的下一步：

  mnemo note supersede <新的> <旧的> --evidence "…"    # 一条取代另一条（旧的退出召回）
  mnemo note state <id> rejected                       # 一条就是错的，直接作废
  mnemo note rel <a> contradicts <b> --evidence "…"     # 反过来：确认它们确实相反（人工声明）

裁决完这条边就消失（两端不再同时活着 → 不再是"待裁决"）。
`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			cs, err := db.PendingConflicts(limit)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				if cs == nil {
					cs = []store.PendingConflict{}
				}
				return json.NewEncoder(out).Encode(cs)
			}
			if len(cs) == 0 {
				fmt.Fprintln(out, "✓ 没有待裁决的相反结论")
				return nil
			}
			fmt.Fprintf(out, "⚠ %d 对待裁决的相反结论：\n\n", len(cs))
			for _, it := range cs {
				fmt.Fprintf(out, "  #%d ↔ #%d（%s）\n", it.Src, it.Dst, originLabel(it.Origin))
				fmt.Fprintf(out, "     #%d %s %s\n", it.Src, verifiedLabel(it.SrcVerified, it.SrcUpdatedAt), oneLine(it.SrcText, 110))
				fmt.Fprintf(out, "     #%d %s %s\n", it.Dst, verifiedLabel(it.DstVerified, it.DstUpdatedAt), oneLine(it.DstText, 110))
				if it.Evidence != "" {
					fmt.Fprintf(out, "     判据：%s\n", oneLine(it.Evidence, 110))
				}
				newer, older := newerPair(it)
				fmt.Fprintf(out, "     → 若新的对：mnemo note supersede %d %d --evidence \"…\"\n", newer, older)
				fmt.Fprintf(out, "     → 若某条就是错的：mnemo note state %d rejected\n", older)
				fmt.Fprintln(out)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().IntVar(&limit, "limit", 100, "最多列多少对")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出（给 GUI / 脚本）")
	return c
}

// newerPair 按更新时间排出（新的, 旧的）：supersede 的方向写反会取代错的那条。
func newerPair(it store.PendingConflict) (newer, older int64) {
	if it.SrcUpdatedAt >= it.DstUpdatedAt {
		return it.Src, it.Dst
	}
	return it.Dst, it.Src
}

func originLabel(origin string) string {
	switch origin {
	case "judged":
		return "模型判"
	case "declared":
		return "人声明"
	}
	return origin
}

// verifiedLabel "核验过" / "未核验 · N 天前改过"：裁决时这是最有用的一个信号。
func verifiedLabel(verified bool, updatedAt int64) string {
	if verified {
		return "已核验"
	}
	if updatedAt > 0 {
		return fmt.Sprintf("未核验 · %s改过", agoText(updatedAt))
	}
	return "未核验"
}

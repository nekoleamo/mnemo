package main

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// noteQuoteCmd 给"有来源会话但没引文"的老结论找回来源原话（默认只建议，不写库）。
//
// 为什么需要（2026-12-04）：库里 339 条 accepted 结论属于这一类 —— 多是 v18 之前
// `note propose` 抽出来的，正文本来就是从某条事件摘的，只是当时没存原话。对它们来说
// "引文"不是要人重新判断的东西，而是**库里已经有的那段原文**：拿正文与会话事件做
// bigram 覆盖率，337/339 能找回覆盖 ≥0.9 的那条。
//
// 纪律：覆盖率不够（默认 0.7）就不给 —— 硬凑一句"看起来相关"的原话比没有引文更坏：
// 核验会通过，但核的是错的证据。
func noteQuoteCmd() *cobra.Command {
	var dbPath string
	var limit, show int
	var minCov float64
	var apply, jsonOut, batch bool
	c := &cobra.Command{
		Use:   "quote [--apply] [--min 0.7]",
		Short: "给没有引文的结论找回来源原话（含 pending；默认只建议）",
		Long: `在来源会话的事件的里找与正文最贴近的那条，把它的一段原文记成引文。

覆盖 accepted / provisional / pending：pending 最需要 —— 人过 pending 时看到原话
就能一眼判真假（mnemo note review 会把引文一并打出来）。

  mnemo note quote                  # 只看建议（列出覆盖率与引文片段）
  mnemo note quote --min 0.9        # 更严：只给几乎逐字摘来的
  mnemo note quote --show 0         # 全部列出来（默认只显示前 40 条）
  mnemo note quote --apply          # 写回 quote（不改正文、不改状态）
  mnemo note verify --recheck       # 写完再核验，通过的标成"已核验"

为什么可以自动：这批结论大多是 v18 之前从会话里抽出来的，正文就摘自那条事件 ——
引文不是新判断，只是把"当初从哪句话来的"记回去。覆盖率低于 --min 的一律不给。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			// P4 批量入口：--batch 用 MNEMO_BATCH_LIMIT 限制扫描条数（默认仍是 dry-run，--apply 才写）。
			// 显式 --limit 不能绕过 MNEMO_BATCH_LIMIT（batchLimitFor 越界直接报错）。
			if batch {
				if limit, err = batchLimitFor(limit, cmd.Flags().Changed("limit")); err != nil {
					return err
				}
			}
			// 非 --batch 的 --limit < 1 与越界的 --min 也不能静默换成默认值：
			// 下面输出的「下限 %.2f」必须就是实际过滤用的那个数。
			if limit < 1 {
				return fmt.Errorf("--limit 必须 >= 1，拿到 %d", limit)
			}
			if minCov <= 0 || minCov > 1 {
				return fmt.Errorf("--min（覆盖率下限）必须在 (0,1] 内，拿到 %g", minCov)
			}
			// --show 负值不能静默当 0（全列）：0 是合法的「全列」，负值则说明 flag 用错了
			if show < 0 {
				return fmt.Errorf("--show 必须 >= 0，拿到 %d", show)
			}
			// --json 与 --apply 同用不能静默变成干跑（写库请求不能凭空消失，
			// JSON 数组形状也没有写库回执的位置）：直接报错让调用方自己选。
			if jsonOut && apply {
				return fmt.Errorf("--json 不能与 --apply 同用（--json 只输出建议数组，没有写库回执）；要写库请去掉 --json，或先 --json 看完再去掉它跑 --apply")
			}
			sugs, err := db.SuggestQuotes(limit, minCov)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				// --show 在 JSON 路径同样生效（之前提前返回、flag 被静默忽略）：0 = 全列，>0 截到前 show 条
				if show > 0 && len(sugs) > show {
					sugs = sugs[:show]
				}
				return json.NewEncoder(out).Encode(jsonSlice(sugs))
			}
			// 覆盖率下限已在 SuggestQuotes 里过滤（--json 与人类可读共用同一库口径），
			// 调任方不再重筛 —— 两边各筛一遍很容易只改一边（2026-12-29：--json 漏筛）。
			keep := sugs
			if len(keep) == 0 {
				fmt.Fprintf(out, "没有可补引文的结论（覆盖率下限 %.2f）\n", minCov)
				return nil
			}
			fmt.Fprintf(out, "可补引文 %d 条（覆盖率下限 %.2f）：\n\n", len(keep), minCov)
			for i, s := range keep {
				if show > 0 && i >= show {
					fmt.Fprintf(out, "  …还有 %d 条（--show 0 全部列出，或加 --apply 一次写完）\n", len(keep)-show)
					break
				}
				fmt.Fprintf(out, "  #%d 覆盖 %.2f · %s\n", s.NoteID, s.Coverage, oneLine(s.NoteText, 70))
				fmt.Fprintf(out, "      引文：%s\n", oneLine(s.Quote, 110))
			}
			if !apply {
				fmt.Fprintln(out, "\n（只建议，未写库；确认后加 --apply，再跑 `mnemo note verify --recheck`）")
				return nil
			}
			var n int
			for _, s := range keep {
				q := s.Quote
				ok, err := db.UpdateNote(s.NoteID, store.NotePatch{Quote: &q})
				if err != nil {
					return err
				}
				if ok {
					n++
				}
			}
			fmt.Fprintf(out, "\n已写回 %d 条引文（正文与状态没动）；接着跑 `mnemo note verify --recheck`\n", n)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().IntVar(&limit, "limit", 500, "最多扫多少条无引文的结论")
	c.Flags().Float64Var(&minCov, "min", 0.7, "正文 bigram 覆盖率下限（不够就不给引文）")
	c.Flags().IntVar(&show, "show", 40, "最多列出几条（0 = 全列）")
	c.Flags().BoolVar(&apply, "apply", false, "真的写回 quote（默认只建议）")
	c.Flags().BoolVar(&batch, "batch", false, "批量模式：扫描条数受 MNEMO_BATCH_LIMIT 限制（仍默认 dry-run，加 --apply 才写）")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出")
	return c
}

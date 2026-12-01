package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/extract"
	"github.com/nekoleamo/mnemo/internal/store"
)

// noteProposeCmd 零模型抽取笔记候选（给笔记转正用）。
//
// 为什么是"候选"而不是"自动写"：抽取出来的句子脱离上下文常常"对但不完整"，
// 直接进 accepted 会污染召回（笔记权重 0.4，比事件高）。所以默认落 pending，
// 人一条条 `mnemo note accept <id>`。`--accept` 是给"我信这批"的场景留的快捷方式。
func noteProposeCmd() *cobra.Command {
	var dbPath, since, kinds, profile string
	var limit, maxPerSession, sessions, eventsPerSession int
	var minScore float64
	var dry, accept bool
	var format string
	c := &cobra.Command{
		Use:   "propose",
		Short: "零模型从会话里抽取笔记候选（默认落 pending，人工 accept）",
		Long: `从最近的会话事件里按"结论标记 + 结构信号"抽候选，不调用任何模型。

产出的笔记是 state=pending（不参与召回），需要人工确认：
  mnemo note propose                 # 看候选并写入（默认 provisional，半权重）
  mnemo note propose --dry           # 只看不写
  mnemo note ls --state pending      # 攒着的一批
  mnemo note accept 12 13 14         # 接受（→ accepted，立即参与召回）
  mnemo note rm 12                   # 不要就删

判据（实测见 docs/bench-tuning.md §36 / §144）：命中率靠"人 accept 的比例"，不靠机器自评。
分数只决定 provisional/pending 两档：**机器抽的一律半权重**（实测自动 accepted 会把真值挤出第 1），
"--accept" 才是"我信这批、全转正"。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			cut, err := parseSince(since)
			if err != nil {
				return err
			}
			if !extract.ValidProfile(profile) {
				return fmt.Errorf("--profile %q 不合法，可选 %s", profile,
					strings.Join(extract.ProfileNames(), "/"))
			}
			cands, err := extract.Scan(db, extract.Opt{
				Since: cut, Limit: limit, MaxPerSession: maxPerSession, Profile: profile,
				Sessions: sessions, EventsPerSession: eventsPerSession,
			})
			if err != nil {
				return err
			}
			// 分数下限：分档口径（accepted/provisional/pending）是"写进库之后按分数定档"，
			// 而 --min-score 是"压根不写低分候选" —— 量 A/B 时用它切成不同精度档。
			if minScore > 0 {
				var kept []extract.Candidate
				for _, c := range cands {
					if c.Score >= minScore {
						kept = append(kept, c)
					}
				}
				cands = kept
			}
			if kinds != "" {
				want := map[string]bool{}
				for _, k := range strings.Split(kinds, ",") {
					want[strings.TrimSpace(k)] = true
				}
				var kept []extract.Candidate
				for _, c := range cands {
					if want[c.Kind] {
						kept = append(kept, c)
					}
				}
				cands = kept
			}

			out := cmd.OutOrStdout()
			if format == "json" {
				if !dry && !accept && len(cands) > 0 {
					ids, err := writePending(db, cands)
					if err != nil {
						return err
					}
					return json.NewEncoder(out).Encode(map[string]any{"candidates": cands, "ids": ids})
				}
				return json.NewEncoder(out).Encode(cands)
			}
			if len(cands) == 0 {
				fmt.Fprintln(out, "没有找到新的候选（试试 --since 放宽时间窗口，或先把已有笔记删掉一些）")
				return nil
			}
			fmt.Fprintf(out, "候选 %d 条：\n\n", len(cands))
			for i, c := range cands {
				fmt.Fprintf(out, "  %2d. [%s %.2f] %s\n", i+1, c.Kind, c.Score, oneLine(c.Text, 150))
				fmt.Fprintf(out, "      来源 %s · 命中 %s\n", shortID(c.SessionID), c.WhyText())
			}
			if dry {
				fmt.Fprintln(out, "\n（--dry：未写入）")
				return nil
			}
			ids, err := writePending(db, cands)
			if err != nil {
				return err
			}
			acc, prov, pend := 0, 0, 0
			for _, c := range cands {
				switch noteTier(c.Score) {
				case "accepted":
					acc++
				case "provisional":
					prov++
				default:
					pend++
				}
			}
			fmt.Fprintf(out, "\n已写入 %d 条笔记（#%v）：accepted %d · provisional %d · pending %d\n",
				len(ids), ids, acc, prov, pend)
			if prov+pend > 0 {
				fmt.Fprintln(out, "provisional 已参与召回（权重减半）；pending 需要人确认：")
				fmt.Fprintln(out, "  mnemo note ls --state pending  然后  mnemo note accept <id...>")
			}
			if accept {
				n, err := acceptNotes(db, ids)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "已把全部 %d 条升为 accepted\n", n)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&since, "since", "", "只看这之后的会话（2006-01-02 或 7d/24h 形式的时间点）；默认全库")
	f.IntVar(&limit, "limit", 20, "最多几条候选")
	f.IntVar(&maxPerSession, "max-per-session", 2, "单个会话最多贡献几条")
	// 2026-12-01：扫描改成按会话分片后，这两个旋钮决定"覆盖多少会话"。
	// 默认 120 会话 × 每会话 80 条事件；要铺满全库把 --sessions 拉到库里的会话数（604）。
	f.Float64Var(&minScore, "min-score", 0, "只写这个分数以上的候选（0 = 不筛；用它可以按精度档量 A/B）")
	f.IntVar(&sessions, "sessions", 0, "最多扫多少个会话（0 = 全库，默认；优先扫还没有 accepted 笔记的会话）")
	f.IntVar(&eventsPerSession, "events-per-session", 0, "每个会话最多看几条事件（0 = 默认 80，取最后 N 条）")
	f.StringVar(&kinds, "kinds", "", "只保留这些类型（decision,gotcha,convention,fact,todo 逗号分隔）")
	f.StringVar(&profile, "profile", "", "语言包/域包（默认 zh-coding；换语言用 en-coding，mnemo note propose --help 看全部）")
	f.BoolVar(&dry, "dry", false, "只看不写")
	f.BoolVar(&accept, "accept", false, "写完直接接受（跳过人工复核，慎用）")
	f.StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// 候选落库的三档阈值（按抽取分）。
//
// 为什么不用"全进 accepted"或"全进 pending"：前者让一句"对但不完整"的机器结论
// 跟人确认过的结论同权重（笔记权重 0.4，比事件高），后者让零介入变成零收益——
// 没人会每天去 `note accept` 十几条。三档把置信度变成了权重。
const (
	// 2026-12-01 实测改了默认档位：**分数再高也不自动 accepted**。
	// 依据（同一冻结快照 A/B）：把 38~138 条 auto-accepted 候选写进去，notes-20 hit@1
	// **10 → 9**（一条与真值几乎同义的自动笔记把真值挤到第 2）；改成 provisional（半权重）
	// 后 hit@1 回到 10/10。机器抽的句子**永远半票**，人 `note accept` 才是满票 ——
	// 这才是"笔记 = 人确认过的结论"该有的形状。--accept 保留给"我信这批"的批量放行。
	noteAutoAcceptScore = 2.0 // 阈值抬到不可能（分数满分 ≈1.2）；保留常量给未来"确有把握"的场景
	noteProvisionalMin  = 0.7 // ≥ 这分进 provisional（半权重参与召回）
)

// noteTier 抽取分 → 笔记状态。
func noteTier(score float64) string {
	switch {
	case score >= noteAutoAcceptScore:
		return "accepted"
	case score >= noteProvisionalMin:
		return "provisional"
	default:
		return "pending"
	}
}

// writePending 把候选写成笔记，状态按分数分档（accepted / provisional / pending）。
func writePending(db *store.DB, cands []extract.Candidate) ([]int64, error) {
	var ids []int64
	for _, c := range cands {
		project := c.Project
		if project == "" {
			project = "*"
		}
		state := noteTier(c.Score)
		tags := `["proposed"]`
		if state != "pending" {
			// auto = 机器定档，没经过人眼；抽查时 `note ls --tag auto` 一把筛出来
			tags = `["proposed","auto"]`
		}
		id, err := db.AddNote(store.Note{
			Project: project, Scope: "local", Kind: c.Kind, State: state,
			Text: c.Text, Tags: tags, SourceSession: c.SessionID,
		})
		if err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// acceptNotes 把 pending 笔记改成 accepted。
func acceptNotes(db *store.DB, ids []int64) (int, error) {
	n := 0
	for _, id := range ids {
		ok, err := db.UpdateNote(id, store.NotePatch{State: "accepted"})
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// rejectNotes 批量拒绝（→ rejected：留着但不参与召回）。与 acceptNotes 成对，
// CLI 的 `note reject` 与 GUI 的确认按钮共用这一份（改口径只改这里）。
func rejectNotes(db *store.DB, ids []int64) (int, error) {
	n := 0
	for _, id := range ids {
		ok, err := db.UpdateNote(id, store.NotePatch{State: "rejected"})
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// noteAcceptCmd 接受 pending 笔记（`--all` 接受全部 pending）。
func noteAcceptCmd() *cobra.Command {
	var dbPath string
	var all bool
	var rels []string
	var evidence, why string
	c := &cobra.Command{
		Use:   "accept <id...>",
		Short: "接受 pending 笔记（→ accepted，开始参与召回）；可顺手声明关系",
		Long: `接受 pending 笔记。

这步是人**必须亲自过**的闸（propose 出来的候选不带上下文，自动入库会污染召回），
所以关系也在这里落地：accept 的时候人正看着这条结论，最清楚它取代/依赖/矛盾谁。

  mnemo note accept 162 --rel supersedes:37 --evidence "note:37 说默认关；这次实测开了掉 hit@1"

--rel 只能配单个 id（关系要明确"这一条"是源）。`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var ids []int64
			for _, a := range args {
				var id int64
				if _, err := fmt.Sscan(a, &id); err != nil {
					return fmt.Errorf("笔记 id 必须是数字：%s", a)
				}
				ids = append(ids, id)
			}
			if all {
				pend, err := db.ListNotes("", "", "pending", 5000)
				if err != nil {
					return err
				}
				for _, n := range pend {
					ids = append(ids, n.ID)
				}
			}
			if len(ids) == 0 {
				return fmt.Errorf("没有指定笔记 id（或当前没有 pending 笔记）")
			}
			// 关系参数先校验（与 `note add` 同一套口径）：给了 --rel 却没给 --evidence
			// 就不要接受 —— 否则会留一条“已接受但关系没写成”的半成品。
			parsed, err := parseNoteRelArgs(rels)
			if err != nil {
				return err
			}
			if len(parsed) > 0 {
				if len(ids) != 1 {
					return fmt.Errorf("--rel 只能配单个 id（关系要明确这一条是源）：当前给了 %d 个", len(ids))
				}
				if strings.TrimSpace(evidence) == "" {
					return errors.New("--rel 必须配 --evidence：没有证据的关系一律不写")
				}
			}
			n, err := acceptNotes(db, ids)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已接受 %d 条\n", n)
			// 关系失败不回滚 accept（笔记状态已经是人定的），但必须说清楚哪条没写进去。
			for _, r := range parsed {
				created, err := db.DeclareNoteRel(store.NoteRel{
					Src: ids[0], Dst: r.dst, Kind: r.kind, Evidence: evidence, Why: why,
				})
				if err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "✗ 关系 #%d -%s-> #%d 未写入: %v\n", ids[0], r.kind, r.dst, err)
					continue
				}
				verb := "已改写"
				if created {
					verb = "已声明"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s #%d -%s-> #%d\n", verb, ids[0], r.kind, r.dst)
				if r.kind == "supersedes" {
					fmt.Fprintf(cmd.OutOrStdout(), "  （#%d 已标为 superseded，不再进召回）\n", r.dst)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&all, "all", false, "接受全部 pending")
	c.Flags().StringArrayVar(&rels, "rel", nil, "声明关系 kind:id（只能配单个 id）")
	c.Flags().StringVar(&evidence, "evidence", "", "关系证据（给 --rel 时必填）")
	c.Flags().StringVar(&why, "why", "", "关系理由（显示用）")
	return c
}

// noteRejectCmd 拒绝 pending 笔记（→ rejected，保留记录但不参与召回）。
func noteRejectCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "reject <id...>",
		Short: "拒绝 pending 笔记（→ rejected，保留但不参与召回）",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var ids []int64
			for _, a := range args {
				var id int64
				if _, err := fmt.Sscan(a, &id); err != nil {
					return fmt.Errorf("笔记 id 必须是数字：%s", a)
				}
				ids = append(ids, id)
			}
			n, err := rejectNotes(db, ids)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已拒绝 %d 条\n", n)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

// noteReviewCmd 交互式过一遍 pending（y=接受 / n=拒绝 / s=跳过 / q=退出）。
//
// 批处理接口（accept/reject）已经够用，但"过一遍"才是这个功能的真实使用方式：
// 一条条看、顺手改一个字再接受。所以给一个最小的交互壳，不引入 TUI 依赖。
func noteReviewCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "review",
		Short: "逐条过 pending 笔记（y 接受 / n 拒绝 / s 跳过 / q 退出）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			pend, err := db.ListNotes("", "", "pending", 200)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(pend) == 0 {
				fmt.Fprintln(out, "没有 pending 笔记")
				return nil
			}
			sc := bufio.NewScanner(cmd.InOrStdin())
			var accepted, rejected int
			for i, n := range pend {
				fmt.Fprintf(out, "\n[%d/%d] #%d [%s] %s\n", i+1, len(pend), n.ID, n.Kind, oneLine(n.Text, 300))
				if n.SourceSession != "" {
					fmt.Fprintf(out, "      来源 %s\n", shortID(n.SourceSession))
				}
				// 被 LLM 改写过的（prev_text 有值）要让人看见改了什么 ——
				// 否则 accept 等于盲签一个不可见的数据修改。
				if n.PrevText != "" {
					printDiff(out, n.PrevText, n.Text)
				}
				// 相关笔记（零模型候选）：人过 pending 时最清楚“这条取代/推翻了哪条”，
				// 提示一下，不用让人特意去跑 `note rels`。只在高相似度时显示，免得刷屏。
				if cands, err := db.NoteRelCandidates(n.ID, 3); err == nil && len(cands) > 0 {
					var parts []string
					for _, c := range cands {
						if c.Weight >= 0.2 {
							parts = append(parts, fmt.Sprintf("#%d(%.2f)", c.Dst, c.Weight))
						}
					}
					if len(parts) > 0 {
						fmt.Fprintf(out, "      相关 %s（accept 时可补 --rel：mnemo note accept %d --rel supersedes:<id> --evidence \"…\"）\n",
							strings.Join(parts, " "), n.ID)
					}
				}
				fmt.Fprint(out, "  y=接受 n=拒绝 s=跳过 q=退出 > ")
				if !sc.Scan() {
					break
				}
				switch strings.ToLower(strings.TrimSpace(sc.Text())) {
				case "y", "yes":
					if _, err := db.UpdateNote(n.ID, store.NotePatch{State: "accepted"}); err != nil {
						return err
					}
					accepted++
				case "n", "no":
					if _, err := db.UpdateNote(n.ID, store.NotePatch{State: "rejected"}); err != nil {
						return err
					}
					rejected++
				case "q", "quit", "":
					fmt.Fprintf(out, "\n接受 %d、拒绝 %d、其余保持 pending\n", accepted, rejected)
					return nil
				}
			}
			fmt.Fprintf(out, "\n接受 %d、拒绝 %d\n", accepted, rejected)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

// noteProposeStats 把"候选命中率"记下来：propose 过多少、accept 多少。
// 这是唯一能证明"这一步有用"的数字（不是机器自评的置信度）。
func noteProposeStats(db *store.DB) (proposed, accepted, rejected int, err error) {
	rows, err := queryRows(db, `SELECT state, COUNT(*) FROM notes
		WHERE tags_json LIKE '%proposed%' GROUP BY state`)
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return 0, 0, 0, err
		}
		switch state {
		case "accepted":
			accepted = n
		case "rejected":
			rejected = n
		case "pending":
			proposed = n
		}
	}
	return proposed, accepted, rejected, nil
}

// sqlRows 薄包装，避免在多个函数里重复引入 database/sql。
type sqlRows interface {
	Next() bool
	Scan(...any) error
	Close() error
}

func queryRows(db *store.DB, q string) (sqlRows, error) { return db.R().Query(q) }

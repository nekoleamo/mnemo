package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// feedbackGapsCmd 把"零命中查询"从只读数字变成可操作待办（D3，2026-12-01）。
//
// 为什么需要这个命令：`mnemo feedback` 早就能列出零命中名单，但它是**只读**的 ——
// 看过就忘，下一轮还是同一批查询空着。而且名单本身分不清两件事：
//
//	lex  查询的**词**在库里有（只是整串 AND 卡住了）→ 该加同义/别名，或换个说法再问；
//	new  连一个实词都没出现过 → 库里真的没有，该补语料。
//
// 这两种的处理方式完全不同（一个改查询习惯、一个补内容），所以必须先分开。
//
// `--accept N` 直接把第 N 条落成 **pending 待办笔记**（人确认后才进召回）：
// 零命中从此不是"看一眼就算了"，而是有归属、有出处的一条待补项。
func feedbackGapsCmd(dbPath *string) *cobra.Command {
	var days, top, minTimes, accept, draft int
	var project string
	var asJSON, includePrompts, replay bool
	var entrance string
	c := &cobra.Command{
		Use:   "gaps",
		Short: "零命中查询 → 待补清单（区分“该补语料”和“该换说法”，可一键落成待办）",
		Long: `读 query_log 里 result_n=0 的查询，给每条算出它属于哪一类：

  lex  查询里的词在库里有，整串 AND 没命中 → 说法/词序/同义问题
  new  连一个实词都没出现过                → 库里真的没有，该补语料

` + "`--accept N`" + ` 把第 N 条写成 pending 笔记（kind=todo），带出处与最接近的会话。

  mnemo feedback gaps                       # 近 14 天
  mnemo feedback gaps --days 30 --top 20
  mnemo feedback gaps --accept 1            # 落成待办（人确认后才进召回）
  mnemo feedback gaps --json | jq .`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			items, skippedPrompts, otherEntrance, err := zeroHitGaps(db, days, top, minTimes, project, includePrompts, entrance)
			if err != nil {
				return err
			}
			if replay {
				for i := range items {
					if err := replayGap(db, &items[i]); err != nil {
						return err
					}
				}
			}
			if draft > 0 {
				// 草稿必须带重放判定（换说法 / 补语料 / 机制），否则两档分不开 ——
				// 与 --replay 同一份结果，不另跑一遍。
				if !replay {
					for i := range items {
						if err := replayGap(db, &items[i]); err != nil {
							return err
						}
					}
				}
				return draftGaps(db, items, days, draft, cmd.OutOrStdout())
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(items)
			}
			if len(items) == 0 {
				fmt.Fprintf(out, "近 %d 天%s没有零命中（`mnemo feedback --drain` 先把日志落库？）\n", days, entranceText(entrance))
				if otherEntrance > 0 {
					if store.NormalizeEntrance(entrance) == store.EntranceAll {
						fmt.Fprintf(out, "  另有 %d 行是 inject_skip（从未发出的注入），已按口径排除\n", otherEntrance)
					} else {
						fmt.Fprintf(out, "  但另一侧有 %d 次零命中 —— 换 `--entrance` 再看\n", otherEntrance)
					}
				}
				return nil
			}
			if accept > 0 {
				if accept > len(items) {
					return fmt.Errorf("--accept %d 越界：只有 %d 条", accept, len(items))
				}
				return acceptGap(db, items[accept-1], days, out)
			}
			lex, fresh := 0, 0
			for _, it := range items {
				if it.Class == "lex" {
					lex++
				} else {
					fresh++
				}
			}
			fmt.Fprintf(out, "近 %d 天%s零命中 %d 条（该换说法 %d · 该补语料 %d）\n", days, entranceText(entrance), len(items), lex, fresh)
			if otherEntrance > 0 {
				if store.NormalizeEntrance(entrance) == store.EntranceAll {
					fmt.Fprintf(out, "  另有 %d 行是 inject_skip（从未发出的注入），已按口径排除\n", otherEntrance)
				} else {
					fmt.Fprintf(out, "  另一侧另有 %d 行零命中未列出（`--entrance all` 一起看）\n", otherEntrance)
				}
			}
			if skippedPrompts > 0 {
				fmt.Fprintf(out, "  另有 %d 条是机器灌进来的指令体（长文本/JSON/`Task:`），已排除 —— `--include-prompts` 带上\n", skippedPrompts)
			}
			if replay {
				cnt := map[string]int{}
				for _, it := range items {
					cnt[it.Verdict]++
				}
				fmt.Fprintf(out, "  重放（带时间截断）：ok-now %d · mode %d · **gate %d**（当时库里有、注入没给）· grew %d（当时真没有）· rephrase %d · missing %d\n",
					cnt["ok-now"], cnt["mode"], cnt["gate"], cnt["grew"], cnt["rephrase"], cnt["missing"])
			}
			fmt.Fprintln(out)
			for i, it := range items {
				tail := ""
				if it.Shape == store.ShapePrompt {
					tail = " · 指令体"
				}
				if replay {
					tail += fmt.Sprintf(" · 重放 mode %d / 当时 %d / 今天 %d → %s", it.ModeN, it.ThenN, it.NowN, it.Verdict)
					if it.Mode == "inject" {
						tail = strings.Replace(tail, "今天", "今天注入 kept", 1)
					}
				}
				fmt.Fprintf(out, "%2d. [%s] %s\n", i+1, it.Class, oneLine(it.Query, 70))
				fmt.Fprintf(out, "     %d 次 · 项目 %s · %s%s\n", it.Times, it.Project, it.When, tail)
				if it.Nearest != "" {
					hint := ""
					if it.Class == "new" {
						hint = "，只碰到泛词"
					}
					fmt.Fprintf(out, "     最接近：%s「%s」（实词命中 %d/%d%s）\n",
						it.Nearest, oneLine(it.NearestTitle, 40), it.TermsHit, it.TermsTotal, hint)
				}
			}
			fmt.Fprintf(out, "\n--accept N 落成待办；lex 类优先试“换个说法/加同义”，new 类只能补语料。\n")
			return nil
		},
	}
	c.Flags().IntVar(&days, "days", 14, "看最近几天")
	c.Flags().IntVar(&top, "top", 20, "最多列几条")
	c.Flags().IntVar(&minTimes, "min", 1, "出现次数下限（≥2 = 只看被反复问的）")
	c.Flags().StringVar(&project, "project", "", "只看这个项目（默认全部）")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	c.Flags().IntVar(&accept, "accept", 0, "把第 N 条落成 pending 待办笔记（1 起）")
	c.Flags().BoolVar(&includePrompts, "include-prompts", false, "连机器灌进来的指令体（长文本/JSON）一起列")
	c.Flags().BoolVar(&replay, "replay", false, "用当前实现重跑每条，区分“闸门吃掉”与“说法太偏”（不写反馈日志）")
	c.Flags().IntVar(&draft, "draft", 0, "按重放判定把 top N 条写成一张 pending 待办草稿（周任务用；同内容的草稿不重复写）")
	c.Flags().StringVar(&entrance, "entrance", "active", "看哪一侧：active（主动查询，默认）/ inject（注入空块）/ all（全部，不含 inject_skip）")
	return c
}

// GapItem 一条零命中查询的判定结果。
type GapItem struct {
	Query        string `json:"query"`
	Times        int    `json:"times"`
	Project      string `json:"project"`
	When         string `json:"when"`
	Class        string `json:"class"` // lex | new
	Nearest      string `json:"nearest,omitempty"`
	NearestTitle string `json:"nearest_title,omitempty"`
	NearestHits  int    `json:"nearest_events,omitempty"` // 最接近会话里踩到几个实词
	TermsHit     int    `json:"terms_hit"`
	TermsTotal   int    `json:"terms_total"`
	// LastTS 这条查询最近一次出现的时间（replay 用它做时间截断）。
	LastTS int64 `json:"-"`
	// Shape 人问的一句（query）还是机器灌进来的指令体（prompt）。
	// 指令体永远零命中（2044 字的 diff 指令不可能是库里的一个会话），必须与“人问的零命中”分开报。
	Shape string `json:"shape"`
	// Mode 这条查询当时走的 mode（query_log.mode 的取值，如 recall/context）。
	Mode string `json:"mode,omitempty"`
	// --replay 才有：两种重放各拿到几条 + 判定。
	//   ModeN = 用**当时的 mode**（同一个 SearchWith 路径）重放
	//   NowN  = 不带 mode 的纯 Recall（最宽松，代表“库里到底有没有”）
	ModeN int `json:"mode_n,omitempty"`
	// ThenN = 带**时间截断**（只算查询当时已存在的会话）的纯召回条数 —— 这才是"当时库里有没有"。
	ThenN int `json:"then_n,omitempty"`
	// NowN = 今天不截断的纯召回条数（含之后长出来的数据）。
	NowN    int    `json:"now_n,omitempty"`
	Verdict string `json:"verdict,omitempty"` // ok-now | mode | gate | grew | rephrase | missing
}

// zeroHitGaps 汇总零命中查询并逐条判定 lex/new。
//
// 判定只用"实词在正文里出现过几次"这一条（零模型、可解释）：
// 任一词命中 ⇒ lex（词在，是组合/词序问题）；全不命中 ⇒ new（库是空白）。
func zeroHitGaps(db *store.DB, days, top, minTimes int, project string, includePrompts bool, entrance string) ([]GapItem, int, int, error) {
	since := store.NowMS() - int64(days)*86400000
	// 入口过滤：`feedback` 的召回口径本来就把 inject/doc/ent 排除在外（见 store.FeedbackSummary），
	// 而 gaps 以前**一个口径都没加** —— 于是"零命中清单"整张都是注入侧的空块（真库实测：
	// 近 14 天 109 行零命中 100% 是 mode=inject，主动查询零命中是 0/64）。
	// 两件事都要看，但必须分开问：「用户问了却什么都没有」≠「这一轮注入没找到相关会话」。
	where, other := `1 = 1`, `0 = 1`
	switch store.NormalizeEntrance(entrance) {
	case store.EntranceInject:
		where, other = `mode = 'inject'`, `mode NOT IN ('inject','inject_skip','doc','ent')`
	case store.EntranceActive:
		where, other = `mode NOT IN ('inject','inject_skip','doc','ent')`, `mode = 'inject'`
	case store.EntranceAll:
		// 批 3（2026-12-25）：entrance=all 以前落入默认不分支 → 1=1，把从未发送的 inject_skip
		// 也当成了零命中查询；这里显式排除，并在 other 里报出被排掉的行数。
		where, other = `mode NOT IN ('inject_skip')`, `mode = 'inject_skip'`
	}
	q := `SELECT COALESCE(q,''), COUNT(*), COALESCE(MAX(project),''), MAX(ts), COALESCE(MAX(mode),'')
		FROM query_log WHERE result_n = 0 AND ts >= ?1 AND COALESCE(q,'') <> '' AND ` + where
	args := []any{since}
	if project != "" {
		q += ` AND project = ?2`
		args = append(args, project)
	}
	q += ` GROUP BY q HAVING COUNT(*) >= ` + fmt.Sprint(minTimes) + ` ORDER BY COUNT(*) DESC, MAX(ts) DESC LIMIT ` + fmt.Sprint(top*4)
	rows, err := db.R().Query(q, args...)
	if err != nil {
		return nil, 0, 0, err
	}
	type raw struct {
		q       string
		times   int
		project string
		lastTS  int64
		mode    string
	}
	var raws []raw
	for rows.Next() {
		var r raw
		if err := rows.Scan(&r.q, &r.times, &r.project, &r.lastTS, &r.mode); err != nil {
			rows.Close()
			return nil, 0, 0, err
		}
		raws = append(raws, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	out := make([]GapItem, 0, len(raws))
	skipped := 0
	for _, r := range raws {
		shape := store.QueryShape(r.q)
		if shape == store.ShapePrompt && !includePrompts {
			skipped++ // 机器灌进来的指令体不算“人问的零命中”（总数另报）
			continue
		}
		it := GapItem{Query: strings.TrimSpace(r.q), Times: r.times, Project: r.project, Class: "new",
			Shape: shape, Mode: r.mode, LastTS: r.lastTS, When: agoShort(r.lastTS)}
		sid, title, events, hit, total, err := nearestSession(db, it.Query)
		it.TermsHit, it.TermsTotal = hit, total
		if err == nil && hit > 0 {
			it.Nearest, it.NearestTitle, it.NearestHits = shortID(sid), title, events
		}
		// lex 的判据是"**大部分**实词都在"（≥ 一半），不是"碰到一个算一个"：
		// 中文里"分析/方案/继续"这种泛 bigram 到处都有，只踩一个不代表库里讲过这件事。
		if hit > 0 && hit*2 >= total {
			it.Class = "lex"
		}
		out = append(out, it)
		if len(out) >= top {
			break
		}
	}
	// 另一侧的行数（提示用）：口径不对是这张清单以前最容易犯的错，所以把它显式报出来。
	// `--project` 也要带上（2026-12-08 审查 D2）：本侧按项目过滤、另一侧全库数，
	// 提示里的"N 条"就会和主清单对不上 —— 用户按项目查时看到的是别人项目的量。
	var otherN int
	otherQ := `SELECT COUNT(*) FROM query_log WHERE result_n = 0 AND ts >= ?1
		AND COALESCE(q,'') <> '' AND ` + other
	otherArgs := []any{since}
	if project != "" {
		otherQ += ` AND project = ?2`
		otherArgs = append(otherArgs, project)
	}
	if err := db.R().QueryRow(otherQ, otherArgs...).Scan(&otherN); err != nil {
		return nil, 0, 0, err
	}
	return out, skipped, otherN, nil
}

// nearestSession 库里"最接近"的会话：查询的实词命中最多那一个。
//
// 为什么不直接用召回：这条查询本身零命中（召回给不出东西）；这里要的是**诊断**，
// 所以退回"逐词 instr 计数" —— 它天然能回答"这些词到底在不在库里"。
// 返回（最接近的会话、标题、它命中的事件数、**该会话里**命中几个实词、共几个实词）。
func nearestSession(db *store.DB, query string) (sid, title string, events, termsHit, termsTotal int, err error) {
	terms := contentTermsOf(query)
	if len(terms) == 0 {
		return "", "", 0, 0, 0, nil
	}
	termsTotal = len(terms)
	conds := make([]string, len(terms))
	args := make([]any, len(terms))
	for i, t := range terms {
		conds[i] = fmt.Sprintf("instr(text_norm, ?%d) > 0", i+1)
		args[i] = t
	}
	row := db.R().QueryRow(`SELECT session_id, COUNT(*) c FROM events WHERE `+
		strings.Join(conds, " OR ")+` GROUP BY session_id ORDER BY c DESC LIMIT 1`, args...)
	if err := row.Scan(&sid, &events); err != nil {
		return "", "", 0, 0, termsTotal, nil // 一个实词都没出现过 = 真新话题
	}
	// 实词命中数必须落在**这个会话里**数（跨全库数会把"每个词都在库里某处"
	// 读成"这几句就在讲这件事"，实测直接把分类毁掉）。
	for _, t := range terms {
		var n int
		if e := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ?1 AND instr(text_norm, ?2) > 0`,
			sid, t).Scan(&n); e == nil && n > 0 {
			termsHit++
		}
	}
	var t string
	if err := db.R().QueryRow(`SELECT COALESCE(title,'') FROM sessions WHERE id = ?1`, sid).Scan(&t); err == nil {
		title = t
	}
	return sid, title, events, termsHit, termsTotal, nil
}

// contentTermsOf 拆出查询里的实词：ASCII 词整段保留，中文按 **bigram** 切。
//
// 为什么中文要切 bigram（2026-12-01 实测踩到）：按标点切的话一整句中文就是一个"词"，
// 于是"命中 1/1 个实词"退化成"这句话原样在库里"—— 分类失去意义。
// bigram 才是中文的最小可判据（与召回侧 cjk 通道同一套口径），最多取 6 个。
func contentTermsOf(q string) []string {
	fields := strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !(r == '_' || r == '-' || r == '.' || r == '/' || r >= '0' && r <= '9' ||
			r >= 'a' && r <= 'z' || r >= 0x4e00 && r <= 0x9fff)
	})
	seen := map[string]bool{}
	out := make([]string, 0, 8)
	add := func(t string) {
		t = strings.TrimSpace(t)
		if len([]rune(t)) < 2 || seen[t] {
			return
		}
		seen[t] = true
		out = append(out, t)
	}
	for _, f := range fields {
		runes := []rune(f)
		if len(runes) >= 2 && runes[0] >= 0x4e00 && runes[0] <= 0x9fff {
			for i := 0; i+1 < len(runes); i++ {
				add(string(runes[i : i+2]))
				if len(out) >= 6 {
					break
				}
			}
		} else {
			add(f)
		}
		if len(out) >= 6 {
			break
		}
	}
	return out
}

// acceptGap 把一条零命中落成 pending 待办（人确认后才进召回）。
func acceptGap(db *store.DB, it GapItem, days int, out io.Writer) error {
	text := fmt.Sprintf("补语料：%s（近 %d 天零命中 %d 次", it.Query, days, it.Times)
	if it.Class == "lex" && it.Nearest != "" {
		text += fmt.Sprintf("；最接近 %s「%s」命中 %d/%d 个实词 —— 先试换说法",
			it.Nearest, oneLine(it.NearestTitle, 30), it.TermsHit, it.TermsTotal)
	} else {
		text += "；库里连一个实词都没有 —— 真的缺这段语料"
	}
	text += "）"
	proj := it.Project
	if proj == "" || proj == "*" {
		proj = currentProject("")
	}
	id, err := db.AddNote(store.Note{
		Project: proj,
		Kind:    "todo",
		State:   "pending",
		Text:    text,
		Tags:    `{"via":"feedback-gaps"}`,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "已记下 #%d（pending：人确认后才进召回；`mnemo note state %d accepted`）\n%s\n", id, id, text)
	return nil
}

// agoShort 毫秒时间戳 → "3 天前" 这种短描述（gaps 输出用）。
func agoShort(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	d := (store.NowMS() - ms) / 1000
	switch {
	case d < 3600:
		return fmt.Sprintf("%d 分钟前", d/60+1)
	case d < 86400:
		return fmt.Sprintf("%d 小时前", d/3600)
	default:
		return fmt.Sprintf("%d 天前", d/86400)
	}
}

// replayGap 用**当前实现**把一条零命中查询重放三遍，回答"当时为什么空"。
//
// 为什么要有它（2026-12-06）：零命中的分类只有 lex/new，而真库 14 天里 20 条 lex 中，
// 多条「最接近会话实词命中 5/6 却 result_n=0」。三种完全不同的原因，修法也不同：
//
//	ok-now   同 mode 路径现在就能召出 → 当时是数据没长出来/版本不同，不用改代码
//	mode     mode 路径空、纯 Recall 有 → mode 的预算/早停/闸门吃掉（可优化）
//	gate     【注入侧】时间截断后仍有候选 → 库里有，注入的 min-score/预算没给（白捡）
//	grew     时间截断后为空、今天有 → 数据长了，不是闸门（观察项，不是 bug）
//	rephrase 两条都空，但实词在库里 → 说法/词序问题
//	missing   连实词都没有 → 该补语料
//
// **必须带时间截断**（ExcludeSince = 查询当时的时刻）：库每天都在长，不带截断重放
// 会得出"20/20 都能召出"的假结论 —— 那是新数据，不是当年的闸门（本轮真踩到）。
//
// 只读：三遍都不写 feedback.jsonl / query_log（NoLog）。
func replayGap(db *store.DB, it *GapItem) error {
	proj := currentProject(it.Project)
	rc := retrieve.New(db)
	cut := it.LastTS // 只算"这条查询发生的那个时刻已经存在的会话"
	injectSide := it.Mode == "inject"

	if !injectSide && it.Mode != "" {
		if m, err := retrieve.ParseMode(it.Mode); err == nil {
			if res, err := rc.SearchWith(context.Background(), it.Query, m,
				retrieve.Options{Project: proj, NoLog: true, ExcludeSince: cut}); err == nil {
				it.ModeN = res.Stats.Returned
			}
		}
	}
	if hits, _, err := rc.Recall(context.Background(), it.Query,
		retrieve.Options{Limit: 20, NoLog: true, Project: proj, ExcludeSince: cut}); err == nil {
		it.ThenN = len(hits)
	} else {
		return err
	}
	if injectSide {
		// 注入侧要量的是**注入链路自己**给不给货（keepForInject 的 min-score/lexical-only 都在里面），
		// 不是纯 Recall 能捞几条 —— 拿 Recall 当 NowN 会把"闸门"和"库里有"混成一件事。
		if res, err := runInjectQuery(context.Background(), db, injectOpts{
			Query: it.Query, Budget: 1200, Limit: 3, MinScore: 0.02, LexicalOnly: true,
		}); err == nil {
			it.NowN = res.Kept
		}
	} else {
		hits, _, err := rc.Recall(context.Background(), it.Query,
			retrieve.Options{Limit: 20, NoLog: true, Project: proj})
		if err != nil {
			return err
		}
		it.NowN = len(hits)
	}

	switch {
	case injectSide && it.NowN > 0 && it.ThenN > 0:
		it.Verdict = "ok-now" // 今天的注入链路给货 → 当时那次是数据/环境差，不用改码
	case injectSide && it.ThenN > 0:
		it.Verdict = "gate" // 注入链路稳定给不出货、而库里当时就有 ⇒ 真的闸门（白捡）
	case injectSide && it.NowN > 0:
		it.Verdict = "grew" // 当时真没有，后来长出来的
	case injectSide:
		it.Verdict = "missing"
	case it.ModeN > 0:
		it.Verdict = "ok-now"
	case it.ThenN > 0:
		it.Verdict = "mode"
	case it.NowN > 0:
		it.Verdict = "grew"
	case it.Class == "lex":
		it.Verdict = "rephrase"
	default:
		it.Verdict = "missing"
	}
	return nil
}

// entranceText 把入口说成人话（输出头一行用）。
func entranceText(entrance string) string {
	switch store.NormalizeEntrance(entrance) {
	case store.EntranceInject:
		return "注入侧（空块）"
	case store.EntranceAll:
		return ""
	default:
		return "主动查询侧"
	}
}

// draftGaps 把零命中按**重放判定**归成三档，一次写成一张 pending 待办草稿。
//
// 为什么是三档而不是原来的 lex/new 两档（2026-12-07，E 的收尾）：
// 只有两档时人还得自己判断"这条到底是我说法不对，还是库里真没有"；重放（带时间截断）
// 已经把三种完全不同的原因分开了，周任务只要把它们摆整齐，人只裁决"补哪个"：
//
//	换说法（rephrase）      词在库里，整串 AND 没命中 → 加同义/换问法
//	补语料（missing）       连实词都没有                 → 库里真没有这件事
//	机制侧（gate/mode/…）   库里有、注入或 mode 没给       → 不是语料问题，是闸门
//
// 去重：**同内容草稿不重复写**。周任务每周跑，不去重就会每周长一张一样的待办，
// 而待办列表一旦被同一个填满，人就再也不看了。判重按 note 正文精确相等（note 不加时间戳）。
func draftGaps(db *store.DB, items []GapItem, days, topN int, out io.Writer) error {
	if topN <= 0 {
		topN = 5
	}
	var rephrase, missing, gate []GapItem
	for _, it := range items {
		switch it.Verdict {
		case "rephrase":
			rephrase = append(rephrase, it)
		case "missing":
			missing = append(missing, it)
		case "gate", "mode", "ok-now", "grew":
			gate = append(gate, it)
		}
	}
	if len(rephrase)+len(missing)+len(gate) == 0 {
		fmt.Fprintf(out, "近 %d 天没有可起草的零命中（重放判定为空：可能一条零命中都没有）\n", days)
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "周回归 gaps 草稿（近 %d 天，零命中 %d 条；分类来自带时间截断的重放）\n", days, len(items))
	writeBucket := func(title, hint string, list []GapItem) {
		if len(list) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s（%s）\n", title, hint)
		for i, it := range list {
			if i >= topN {
				fmt.Fprintf(&b, "- 另有 %d 条同类，`mnemo feedback gaps --replay` 看全\n", len(list)-topN)
				break
			}
			fmt.Fprintf(&b, "- %s（×%d · 项目 %s）\n", oneLine(it.Query, 60), it.Times, it.Project)
		}
	}
	writeBucket("该换说法", "词在库里，整串没命中 → 加同义或换个问法", rephrase)
	writeBucket("该补语料", "连实词都没有 → 库里真没有这件事", missing)
	writeBucket("机制侧", "库里有、注入/mode 没给 → 不是语料问题，先看闸门", gate)
	b.WriteString("\n裁决方式：`mnemo note state <id> accepted` 留用，`rejected` 丢弃。\n")
	text := b.String()

	// 判重按**草稿要点**而不是逐字（2026-12-07 踩到两次）：
	//   ① AddNote 会掐掉正文尾部换行 —— 拿全文逐字比永远不中；
	//   ② 周任务每周跑，`×次数` 这类计数每周都会变，逐字比等于每周长一张新待办，
	//      而待办列表被同一个东西填满之后人就不看了。
	// 所以键 = 各档列出的那几条查询（排序后），计数变了也算同一张。
	key := draftKey(rephrase, missing, gate, topN)
	var dup int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE kind='todo' AND tags_json LIKE ?1`,
		"%\"key\":\""+key+"\"%").Scan(&dup); err != nil {
		return err
	}
	if dup > 0 {
		fmt.Fprintf(out, "已有一张同样的草稿（要点相同，%d 张），这次不重复写\n", dup)
		return nil
	}
	id, err := db.AddNote(store.Note{
		Project: currentProject(""),
		Kind:    "todo",
		State:   "pending",
		Text:    text,
		Tags:    `{"via":"weekly-gaps-draft","key":"` + key + `"}`,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "已记下草稿 #%d（pending，人裁决后才算数）\n", id)
	fmt.Fprintln(out, text)
	return nil
}

// draftKey 草稿要点键：各档列出的那几条查询（排序后）的短哈希。
//
// 只取"人会去裁决的那几条"（topN × 三档），所以同一批零命中重复跑出的是同一个键；
// 而 `×次数` 变一变、多一条同类在列表之外，都不会让草稿重写一遍。
func draftKey(rephrase, missing, gate []GapItem, topN int) string {
	pick := func(list []GapItem) []string {
		out := make([]string, 0, len(list))
		for i, it := range list {
			if i >= topN {
				break
			}
			out = append(out, it.Query)
		}
		sort.Strings(out)
		return out
	}
	all := append(append(pick(rephrase), pick(missing)...), pick(gate)...)
	sort.Strings(all)
	sum := sha1.Sum([]byte(strings.Join(all, "\u0000")))
	return hex.EncodeToString(sum[:6])
}

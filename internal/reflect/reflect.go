// Package reflect 回答"当初为什么这么定"—— 把散在笔记、页、会话里的**证据**按时间线摆出来。
//
// 与"让模型写一段综述"的做法差别要说清：那条路要模型（可能编、可能有延迟）；
// mnemo 这一版**不做生成**，只做"排序 + 摘录 + 标注来源"。理由有三条：
//
//  1. base 档零模型的铁律（reflect 属于基础能力，不该绑死在 API key 上）；
//  2. 记忆场景里"可核对的证据"比"流畅的综述"更有用 —— 页的抽取式正文实测 1.80 >
//     模型写 1.60（docs/bench-tuning.md §33），同一条规律在这里也成立；
//  3. 生成会引入"记错但听起来很确定"的风险，而这恰恰是记忆系统最不能犯的错。
//
// 所以输出的形态是**证据包**：每条都带 `[note:12]` / `[page:1]` / `[sess:01a0000f]` 这样的引用，
// 用户点回原文就能核对。想得到综述的，把这份证据包交给任何模型即可 —— 那属于 pro 档、可选。
package reflect

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/digest"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// Opt 参数。
type Opt struct {
	// K 最多取多少条证据（默认 10）
	K int
	// MaxBytes 输出正文上限（默认 2400：比 recall 的 4 KB 小，因为它是"读一遍想清楚"的场景）
	MaxBytes int
	// SessionDigest 每个会话证据带多少字节的提纲（默认 500）
	SessionDigest int
	// Project 项目偏向（空 = 不偏向）
	Project string
}

// Item 一条证据。
type Item struct {
	Kind    string  `json:"kind"`  // note | page | session
	Ref     string  `json:"ref"`   // 引用串：[note:12] / [page:1] / [sess:01a0000f]
	Title   string  `json:"title"` // 一句话它是什么（笔记首句 / 页问题 / 会话标题）
	Text    string  `json:"text"`  // 正文（笔记原文 / 页正文 / 会话提纲）
	TS      int64   `json:"ts,omitempty"`
	Score   float64 `json:"score"`
	Session string  `json:"session,omitempty"` // 页/会话的来源会话（便于下钻）
}

// Result 一次 reflect 的结果。
type Result struct {
	Query string `json:"query"`
	// Summary 抽取式摘要：从 Items 里挑最多 3 条结论句 + 引用，**不生成一个字**。
	// 空 = 挑不出来（证据太短/没有结论段），此时只有下面的证据清单。
	Summary string `json:"summary,omitempty"`
	Items   []Item `json:"items"`
	Bytes   int    `json:"bytes"`
	// Empty 说明为什么是空的（区别于"什么都没查到"与"库是空的"）
	Empty string `json:"empty,omitempty"`
}

// Build 收集证据。
//
// 复用召回器（含权重、闸门、项目偏向、向量/笔记/页各条通道），
// 所以 reflect 的"哪些相关"与 recall 一致 —— 用户不会遇到"recall 找得到、reflect 找不到"。
func Build(ctx context.Context, db *store.DB, query string, opt Opt) (*Result, error) {
	if opt.K <= 0 {
		opt.K = 10
	}
	if opt.MaxBytes <= 0 {
		opt.MaxBytes = 2400
	}
	if opt.SessionDigest <= 0 {
		opt.SessionDigest = 500
	}
	res := &Result{Query: query}

	r := retrieve.New(db)
	opts := retrieve.DefaultOptions()
	opts.Mode = "orient" // orient 就是"翻故纸堆"，候选比 recall 多一些
	opts.Limit = opt.K * 3
	// 放宽笔记路的语言闸：reflect 问的是"当初为什么这么定"，答案天然落在**笔记**上。
	// 实测（2026-12-01）`为什么 legacyctx 退役`（5 汉字 + 1 英文词）被老闸判成"不像人话"，
	// 一条笔记都进不来，只剩一条 fact；放宽后 note:12 / note:124 正常出现在证据里。
	// 召回/注入的口径不动（那边开会让 multi-pages hit@1 掉 1）。
	// 回滚旋钮：`MNEMO_REFLECT_RELAX=0` 退回"只认汉字/英文词计数"的老闸。
	// 留着它有两个用处：① 判据的可证伪性 —— `bench reflect` 在关闭时应当明显变差
	// （否则那个集只是在自证）；② 万一放宽后某类问句变坏，不用改代码就能退。
	opts.RelaxedNoteGate = envInt("MNEMO_REFLECT_RELAX", 1) == 1
	if opt.Project != "" {
		opts.Project = opt.Project
	}
	hits, _, err := r.Recall(ctx, query, opts)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		res.Empty = "召回没有任何命中：这句话可能没在这台机器的记忆里出现过（换个说法或放宽范围再试）"
		return res, nil
	}

	// 先把"结论"挑出来，同时记下每条的 id（后面沿引用链找过程证据）
	var conclusions []Item
	var noteIDs, pageIDs []int64
	var plainSessions []Item
	for _, h := range hits {
		switch {
		case strings.HasPrefix(h.SessionID, "note:"):
			conclusions = append(conclusions, Item{
				Kind: "note", Ref: "[" + h.SessionID + "]", Title: h.Title,
				Text: h.Event.Text, TS: h.StartedAt, Score: h.Score,
			})
			noteIDs = append(noteIDs, parseRefID(h.SessionID))
		case strings.HasPrefix(h.SessionID, "page:"):
			conclusions = append(conclusions, Item{
				Kind: "page", Ref: "[" + h.SessionID + "]", Title: h.Title,
				Text: h.Event.Text, TS: h.StartedAt, Score: h.Score,
			})
			pageIDs = append(pageIDs, parseRefID(h.SessionID))
		default:
			plainSessions = append(plainSessions, Item{
				Kind: "session", Ref: "[sess:" + shortID(h.SessionID) + "]",
				Title: h.Title, TS: h.StartedAt, Score: h.Score, Session: h.SessionID,
			})
		}
	}

	// 事实层（B1）：只读 active 的 facts，按与查询的 bigram 重合挑最多 3 条。
	//
	// 位置在**笔记之后、页之前**：fact 是模型抽的（可信度低于人写的 note），
	// 但它比页更"针尖对麦芒" —— 问"沙箱构建怎么走"时，一条 `沙箱构建 / 必须走
	// local/sandbox-run.sh` 比一整页纪要更有用。
	//
	// 为什么 ≥2 个 bigram 才要（与 §74 的摘要闸同一条）：1 个 bigram 能对上的是
	// "必须/什么/配置"这类泛词，那种命中等于没说。
	qTokens := tokenSet(store.Bigrams(store.Normalize(query)))
	factItems := pickFacts(db, opt.Project, qTokens, 3)
	if len(factItems) > 0 {
		conclusions = append(conclusions, factItems...)
	}

	// 引用链：笔记的 source_session、页的成员会话 —— 这些才是"这件事在哪次对话里形成的"。
	// 不沿链会怎样：实测问"为什么把上下文检索服务下线"，过程段给出的是 web_search 402 与
	// 429 限流那两次会话（词面沾边），而真正相关的会话（页的成员）根本不在里面。
	var linked []string
	seenLinked := map[string]struct{}{}
	if len(noteIDs) > 0 {
		if notes, err := db.NotesByIDs(noteIDs); err == nil {
			for _, id := range noteIDs {
				if n, ok := notes[id]; ok && n.SourceSession != "" {
					if _, dup := seenLinked[n.SourceSession]; !dup {
						seenLinked[n.SourceSession] = struct{}{}
						linked = append(linked, n.SourceSession)
					}
				}
			}
		}
	}
	if len(pageIDs) > 0 {
		if pages, err := db.PagesByIDs(pageIDs); err == nil {
			for _, id := range pageIDs {
				if p, ok := pages[id]; ok {
					for _, sid := range p.Sessions {
						if _, dup := seenLinked[sid]; !dup {
							seenLinked[sid] = struct{}{}
							linked = append(linked, sid)
						}
					}
				}
			}
		}
	}

	// 过程证据：先沿链，再补词面命中的会话（补位时才用，最多 4 条）
	var processes []Item
	filled := 0
	for _, sid := range linked {
		if len(processes) >= 4 {
			break
		}
		d := digest.Outline(db, sid, "", opt.SessionDigest)
		title, _ := sessionTitle(db, sid)
		if strings.TrimSpace(d) == "" && title == "" {
			continue
		}
		processes = append(processes, Item{
			Kind: "session", Ref: "[sess:" + shortID(sid) + "]", Title: title,
			Text: strings.TrimSpace(d), Session: sid,
		})
	}
	// 补位用的词面会话必须"真的沾边"：与查询至少共享 2 个 bigram，且最多补 2 条。
	// 不设这道门的时候，实测问"为什么把上下文检索服务下线"补进来的是
	// web_search 402 与 429 限流那两次会话 —— 词面擦边（都有"服务"），但与问题无关。
	for _, ps := range plainSessions {
		// 已有引用链证据时不再补词面会话：链上的才是"这件事怎么形成的"，
		// 词面沾边的多数是"用了同样的词、说的是别的事"。
		if len(processes) > 0 || filled >= 2 || len(processes) >= 4 {
			break
		}
		// 没有链时补位要求更强：至少共享 3 个 bigram
		if overlapCount(tokenSet(store.Bigrams(store.Normalize(ps.Title))), qTokens) < 3 {
			continue
		}
		if _, dup := seenLinked[ps.Session]; dup {
			continue
		}
		d := digest.Outline(db, ps.Session, "", opt.SessionDigest)
		if strings.TrimSpace(d) == "" {
			d = ps.Text
		}
		ps.Text = strings.TrimSpace(d)
		processes = append(processes, ps)
		filled++
	}

	// 结论层去噪 + 重排（2026-12-02）。
	//
	// 起因：`reflect "为什么 legacyctx 退役"` 原本 1 条证据（只有一条 fact），
	// 放宽语言闸后变成 6 条，但混进了两条**与问题毫无共同词**的笔记（note:14/16，
	// 讲的是文档章节删除）—— 它们是笔记路 FTS 的弱命中，靠"备份/需要"这类泛词上来的。
	// 排在正确的结论旁边，人读起来就是"系统在瞎猜"。
	//
	// 两条处理都是本函数内的（不动召回/注入的口径）：
	//  1. **零覆盖的结论直接丢**：与查询没有任何 bigram 交集 ⇒ 它跟这个问题没关系；
	//  2. 其余按覆盖率**重排**（同分保持原来的时间正序），让"最贴题的结论"排在最前。
	//     以前按时间正序，问"为什么这么定"时最贴题的那条经常排在第三四位。
	// 去噪 + 重排（2026-12-02）：
	//   1. **与问题零共同 bigram 的结论直接丢** —— 它跟这个问题没有关系（实测放宽语言闸后
	//      混进来的 note:14「IM 章节删除」就是这种：靠"需要/备份"这类泛词过的笔记路闸）；
	//   2. 其余按**覆盖率**重排（同分保持时间正序）。以前是纯时间正序，问"为什么这么定"
	//      时最贴题的那条常排在第三四位。
	// 这两步都在本函数内，不动召回/注入的口径（那边开混合闸会让 multi-pages hit@1 掉 1）。
	cov := func(it Item) int {
		return overlapCount(tokenSet(store.Bigrams(store.Normalize(it.Title+" "+it.Text))), qTokens)
	}
	var keptConc []Item
	for _, it := range conclusions {
		c := cov(it)
		if c == 0 {
			continue
		}
		it.Score = float64(c) // 复用 Score 承载"与问题的重合度"，仅在本函数内使用
		keptConc = append(keptConc, it)
	}
	conclusions = keptConc
	sort.SliceStable(conclusions, func(a, b int) bool {
		if conclusions[a].Score != conclusions[b].Score {
			return conclusions[a].Score > conclusions[b].Score
		}
		if conclusions[a].TS != conclusions[b].TS {
			return conclusions[a].TS < conclusions[b].TS
		}
		return false
	})
	items := append(conclusions, processes...)
	if len(items) > opt.K {
		items = items[:opt.K]
	}

	// 摘要先从预算里扣（它是引子，不能挤掉证据本体；证据在它之后裁）。
	// 会话证据的结论句优先取卡片 digest —— 比提纲短、比正文准。
	var sids []string
	for _, it := range items {
		if it.Kind == "session" {
			sids = append(sids, it.Session)
		}
	}
	cards, _ := db.CardsBySessionIDs(sids)
	res.Summary = summarize(items, cards, qTokens, opt.MaxBytes/summaryDiv)

	// 字节预算：结论优先保，过程先裁（结论是"为什么"的核心证据）
	used := len(res.Summary)
	var kept []Item
	for _, it := range items {
		text := it.Text
		room := opt.MaxBytes - used - len(it.Title) - len(it.Ref) - 24
		if room <= 40 {
			break
		}
		if len(text) > room {
			text = store.TruncateUTF8(text, room)
		}
		it.Text = text
		used += len(text) + len(it.Title) + len(it.Ref) + 24
		kept = append(kept, it)
	}
	res.Items = kept
	res.Bytes = used
	if len(kept) == 0 {
		// 摘要也不算裁掉的证据：一条证据都没有时摘要没有意义
		res.Summary = ""
		if len(items) == 0 {
			// 召回到了会话，但没有笔记/页可当结论，补位会话又被"至少共享 3 个 bigram"的门描住。
			// 这两种空不能共用一个提示：一个是"库里没有"，一个是"预算太小"。
			res.Empty = "召回到了会话，但没找到能当结论的笔记/页，补位会话与问题共享的词也太少（换个说法，或先用 mnemo note add 把结论记下来）"
		} else {
			res.Empty = "命中的内容都装不进当前字节预算（--bytes 调大再试）"
		}
	}
	return res, nil
}

// Render 把结果渲染成"人读一遍就能想清楚"的文本。
//
// 形态刻意做成清单而不是段落：段落会让人以为是系统下的结论，
// 清单+引用才能让人自己判断"这条还成立吗"。
func Render(res *Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "关于「%s」的记忆（%d 条证据，全部可回原文核对）：\n", res.Query, len(res.Items))
	if res.Empty != "" {
		fmt.Fprintf(&b, "\n%s\n", res.Empty)
		return b.String()
	}
	if res.Summary != "" {
		b.WriteString("\n## 摘要（抽取式：下面证据里的原句拼接，没有生成）\n")
		b.WriteString(res.Summary)
	}
	// 按**档位分组**渲染（2026-12-02）：结论层现在按"与问题的重合度"重排，
	// 所以 note/fact/page 会交替出现 —— 逐条看 kind 变化会产生一堆重复的
	// 「## 结论」小标题（实测同一段里出现两次）。这里改成先按固定档位顺序分组，
	// 组内保留 items 的原有次序（即重合度/时间序），标题自然只出现一次。
	order := []string{"note", "fact", "page", "session"}
	rank := func(k string) int {
		for i, o := range order {
			if o == k {
				return i
			}
		}
		return len(order)
	}
	items := append([]Item(nil), res.Items...)
	sort.SliceStable(items, func(a, b int) bool { return rank(items[a].Kind) < rank(items[b].Kind) })
	var cur string
	n := 0
	for _, it := range items {
		head := it.Kind
		if head != cur {
			cur = head
			n = 0
			switch it.Kind {
			case "note":
				b.WriteString("\n## 结论（笔记：我们定过什么）\n")
			case "fact":
				b.WriteString("\n## 事实（项目现在是什么样；每条带出处，旧的会被取代）\n")
			case "page":
				b.WriteString("\n## 页（一段过程/一个问题的常驻答案）\n")
			case "session":
				b.WriteString("\n## 过程（哪几次对话形成了它）\n")
			}
		}
		n++
		when := ""
		if it.TS > 0 {
			when = fmt.Sprintf("（%s）", dateText(it.TS))
		}
		fmt.Fprintf(&b, "%d. %s %s%s\n   %s\n", n, it.Ref, oneLine(it.Title, 80), when, indent(it.Text, "   "))
	}
	b.WriteString("\n（这些是原始记录，不是系统的结论；技术事实请对着当前代码核一遍再照用。）\n")
	return b.String()
}

func indent(s, pad string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, l := range lines {
		if i == 0 {
			continue
		}
		lines[i] = pad + strings.TrimSpace(l)
	}
	return strings.Join(lines, "\n")
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// tokenSet 词的集合（bigram 去重）。
func tokenSet(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, t := range strings.Fields(s) {
		out[t] = struct{}{}
	}
	return out
}

// overlapCount 两个集合的交集大小。
func overlapCount(a, b map[string]struct{}) int {
	n := 0
	for t := range a {
		if _, ok := b[t]; ok {
			n++
		}
	}
	return n
}

// parseRefID 从 "note:12" / "page:3" 里取 id（不是这两种返回 0）。
func parseRefID(sid string) int64 {
	if i := strings.LastIndexByte(sid, ':'); i >= 0 {
		var id int64
		if _, err := fmt.Sscan(sid[i+1:], &id); err == nil {
			return id
		}
	}
	return 0
}

// sessionTitle 会话标题与项目（渲染时当一行标题用）。
func sessionTitle(db *store.DB, sid string) (string, string) {
	var title, project string
	err := db.R().QueryRow(`SELECT COALESCE(title,''), COALESCE(project,'') FROM sessions WHERE id = ?`, sid).
		Scan(&title, &project)
	if err != nil {
		return "", ""
	}
	return title, project
}

func shortID(sid string) string {
	if len(sid) > 8 {
		return sid[:8]
	}
	return sid
}

func dateText(ms int64) string {
	// 只到天：reflect 关心的是"先发生什么"，不是精确时刻
	t := ms / 1000
	days := t / 86400
	// 1970-01-01 + days（避免引入 time 包的开销无所谓，但保持确定性输出）
	y, m, d := civilFromDays(days)
	return fmt.Sprintf("%04d-%02d-%02d", y, m, d)
}

// civilFromDays 天数 → 公历年月日（Howard Hinnant 的算法，无 time 包依赖、跨平台一致）。
func civilFromDays(z int64) (int64, int64, int64) {
	z += 719468
	era := z / 146097
	if z < 0 {
		era = (z - 146096) / 146097
	}
	doe := z - era*146097
	yoe := (doe - doe/1460 + doe/36524 - doe/146096) / 365
	y := yoe + era*400
	doy := doe - (365*yoe + yoe/4 - yoe/100)
	mp := (5*doy + 2) / 153
	d := doy - (153*mp+2)/5 + 1
	m := mp + 3
	if mp >= 10 {
		m = mp - 9
	}
	if m <= 2 {
		y++
	}
	return y, m, d
}

// pickFacts 从 active 事实里挑与查询最相关的几条（零模型、纯 bigram 重合）。
//
// 三道判据，都对着一个具体的坏例子：
//   - 至少在 subject+claim 上共享 2 个 bigram（1 个只能对上"必须/什么"这类泛词）；
//   - 同分时新的优先（事实层有时序语义，新的取代旧的）；
//   - 最多 3 条（reflect 的第一屏是"结论"，超过 3 条就不叫结论了）。
//
// project 为空时不限项目：reflect 常常是跨项目问"当初为什么这么定"。
func pickFacts(db *store.DB, project string, qTokens map[string]struct{}, max int) []Item {
	if len(qTokens) == 0 || max <= 0 {
		return nil
	}
	facts, err := db.ActiveFacts(project)
	if err != nil || len(facts) == 0 {
		return nil
	}
	type cand struct {
		f     store.Fact
		score float64
	}
	var cands []cand
	for _, f := range facts {
		text := f.SubjectRaw + " " + f.Claim
		toks := tokenSet(store.Bigrams(store.Normalize(text)))
		ov := 0
		for t := range toks {
			if _, ok := qTokens[t]; ok {
				ov++
			}
		}
		if ov < 2 {
			continue
		}
		cands = append(cands, cand{f: f, score: float64(ov) + float64(f.BuiltAt)/1e18})
	}
	sort.Slice(cands, func(a, b int) bool { return cands[a].score > cands[b].score })
	if len(cands) > max {
		cands = cands[:max]
	}
	out := make([]Item, 0, len(cands))
	for _, c := range cands {
		ref := "[fact:" + strconv.FormatInt(c.f.ID, 10) + "]"
		text := c.f.Claim
		if c.f.SessionID != "" {
			text += "\n出处：" + ref + " ← [sess:" + shortID(c.f.SessionID) + "]"
		}
		out = append(out, Item{
			Kind: "fact", Ref: ref, Title: c.f.SubjectRaw, Text: text,
			TS: c.f.BuiltAt, Score: c.score, Session: c.f.SessionID,
		})
	}
	return out
}

// envInt 读一个整型环境变量（缺省/非法时用默认值）。
//
// 为什么不复用 retrieve 里那个：reflect 是 retrieve 的上层，反向依赖会成环。
func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

package retrieve

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// Mode 是单工具的 mode 分派（方案 §3.1：按 mode 分档预算）。
type Mode string

const (
	ModeRecall  Mode = "recall"
	ModeContext Mode = "context"
	// ModeInject 是 `mnemo inject` 专用：渲染与 context 一样（标题 + 一行摘要），
	// 只多一个身份 —— query_log 里 mode='inject' 才能后验"注入了多少、有没有被用"。
	ModeInject Mode = "inject"
	ModeFix    Mode = "fix"
	ModeOrient Mode = "orient"
	ModeBlame  Mode = "blame"
)

// ParseMode 校验 mode 名。
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case ModeRecall, ModeContext, ModeFix, ModeOrient, ModeBlame, ModeInject:
		return Mode(s), nil
	case "":
		return ModeRecall, nil
	}
	return "", fmt.Errorf("未知 mode: %s（可选 recall/context/fix/orient/blame）", s)
}

// Budget 一个 mode 的返回预算（硬上限；配置只能往下调）。
type Budget struct {
	MaxBytes  int // 整个响应 ≤ 这个字节数
	Limit     int // 最多几个会话
	FullBytes int // 第一条全文切片上限
	TitleChar int // 其余条目只给标题（字符）
	OnlyTools bool
}

// BudgetFor 取 mode 的预算，数字来自 mnemo-召回与token预算.md §3.1。
func BudgetFor(m Mode) Budget {
	switch m {
	case ModeContext, ModeInject:
		// inject 块自己还会按 --budget（默认 800 B）再裁一次，给 context 的额度即可
		return Budget{MaxBytes: 2048, Limit: 3, FullBytes: 700, TitleChar: 60}
	case ModeFix:
		return Budget{MaxBytes: 800, Limit: 5, FullBytes: 200, TitleChar: 40, OnlyTools: true}
	case ModeOrient:
		return Budget{MaxBytes: 600, Limit: 5, FullBytes: 120, TitleChar: 40}
	case ModeBlame:
		return Budget{MaxBytes: 1536, Limit: 3, FullBytes: 400, TitleChar: 60}
	default: // recall
		return Budget{MaxBytes: 4096, Limit: 8, FullBytes: 2048, TitleChar: 60}
	}
}

// NoHitText 未命中响应：≤100B，只给方向，不复述搜索词。
const NoHitText = "no_hits：换更具体的关键词（错误原文/路径/命令）或 mode=context"

// Result 一次按 mode 渲染的召回结果。
type Result struct {
	Mode      Mode   `json:"mode"`
	Text      string `json:"text"`
	Bytes     int    `json:"bytes"`
	EstTokens int    `json:"est_tokens"`
	Hits      []Hit  `json:"hits,omitempty"`
	NoHits    bool   `json:"no_hits,omitempty"`
	Stats     Stats  `json:"stats"`
}

// Search 召回 + 按 mode 渲染，一次调用给模型的就是最终字节预算内的文本。
func (r *Recaller) Search(ctx context.Context, query string, mode Mode) (Result, error) {
	return r.SearchWith(ctx, query, mode, Options{})
}

// SearchWith 同 Search，但允许透传过滤参数（如 ExcludeSince）。
func (r *Recaller) SearchWith(ctx context.Context, query string, mode Mode, opt Options) (Result, error) {
	b := BudgetFor(mode)
	// 先按 mode 的条数取，渲染时再按字节裁
	// 把 mode 透传下去：pro 档向量路只对 fix/orient 生效，主链路 recall 不受影响
	opt.Mode = string(mode)
	// 整体接过调用方的 Options，只覆盖本层决定的 Limit/Snippet/Mode ——
	// 手写字面量会静默丢字段（--as-of 在 --mode 路径就是这么没生效的，2026-12-29 审查 high）。
	sub := opt
	sub.Limit = b.Limit
	sub.Snippet = b.FullBytes
	hits, st, err := r.Recall(ctx, query, sub)
	if err != nil {
		return Result{}, err
	}
	// 正文补充（默认关，`MNEMO_SNIPPET_EVENTS` > 0 才做）：给前几条命中各拼一段
	// "该会话最近 N 条散文事件"，渲染时优先用它。判据来自 bench-tuning §151：
	// 现状 top-1 给的是**命中事件**，那段几乎从不包含答案（0/60）；换成
	// "最近 2 条事件 × 每条 600 B"后，同一批上事实可见率 0/60 → 34/52（65%）。
	if mode != ModeInject { // 注入有自己的渲染器（renderInject），不吃 Snippet —— 别为它多查库
		r.fillSnippets(hits)
	}
	res := Result{Mode: mode, Hits: hits, Stats: st}
	if len(hits) == 0 {
		res.NoHits = true
		res.Text = NoHitText
		res.Bytes = len(res.Text)
		res.EstTokens = estTokens(res.Bytes)
		// 零命中也要记账（以前这里直接 return，于是 `mnemo feedback` 的「零命中名单」
		// 只看得到注入侧 —— 而“问了但库里没有”恰恰是最该看的信号）。
		if !opt.NoLog {
			r.logQuery(query, mode, res)
		}
		return res, nil
	}
	// 与 RenderWith 同一道 weak 闸门（两处渲染口径必须一致，否则 MCP/CLI 与深挖重排会给出不同结论）。
	res.Text = render(dropWeakFor(mode, hits), mode, b)
	if res.Text == NoHitText {
		res.NoHits = true
	}
	res.Bytes = len(res.Text)
	res.EstTokens = estTokens(res.Bytes)
	if !opt.NoLog {
		r.logQuery(query, mode, res)
	}
	return res, nil
}

// RenderWith 用给定的 hits 与 stats 按 mode 渲染（**不重新召回**）。
//
// 给深挖重排用：候选被重排之后必须**重新裁一次字节预算**，
// 而不是复用重排前的 Text —— 否则正确答案排到第一，也进不了那 800 B。
func RenderWith(mode Mode, hits []Hit, st Stats) Result {
	res := Result{Mode: mode, Hits: hits, Stats: st}
	if len(hits) == 0 {
		res.NoHits = true
		res.Text = NoHitText
		res.Bytes = len(res.Text)
		res.EstTokens = estTokens(res.Bytes)
		return res
	}
	res.Text = render(dropWeakFor(mode, hits), mode, BudgetFor(mode))
	if res.Text == NoHitText {
		// 全是兜底轮命中、被注入闸门挡掉 → 等价于"没有相关记忆"，别让调用方以为有内容。
		res.NoHits = true
	}
	res.Bytes = len(res.Text)
	res.EstTokens = estTokens(res.Bytes)
	return res
}

// dropWeakFor 自动注入类 mode 丢掉 weak 命中（只有 OR 兜底轮支撑的那些）。
//
// 为什么在渲染层做而不是在召回层：`recall` 的结构化输出要保留它们（调用方/评测自己要判断），
// 但**自动进上下文的那些 mode** 不该拿"相关但没答案"的会话去占预算、误导措辞。
// 实测依据：外部集 25 条弃答题，兜底让 22 条产生命中，而这些命中都是"话题在、答案不在"；
// 词面信号分不开（正例顶端分数 p50 0.0148 vs 弃答 0.0144）。MNEMO_WEAK_INJECT=1 可放开（只作观测）。
func dropWeakFor(mode Mode, hits []Hit) []Hit {
	if weakInjectOn() {
		return hits
	}
	switch mode {
	case ModeContext, ModeInject, ModeFix, ModeOrient:
	default:
		return hits
	}
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if h.Weak {
			continue
		}
		out = append(out, h)
	}
	return out
}

// weakInjectOn 是否允许 weak 命中进自动注入类 mode（默认关）。
func weakInjectOn() bool { return envInt("MNEMO_WEAK_INJECT", 0) == 1 }

// WeakInjectOn 给 cmd 层用（注入命令的 keepForInject 与渲染层要同一口径）。
func WeakInjectOn() bool { return weakInjectOn() }

// logQuery 落 query_log（可解释性与离线分析的原料）。失败不影响召回。
//
// picked_ids 的格式（两种，合成一列）：
//   - 事件命中 → 事件 id（纯数字，历史格式不变）；
//   - 伪会话命中（笔记/页/文档）→ 完整 session id（`note:12` / `page:3` / `doc:5`）。
//
// 为什么必须写完整 id 而不是 EventID（2026-11-30 修的真 bug）：笔记/页/文档都是伪会话，
// 没有 events 行，`Event.EventID` 恒为 0 —— 以前一律写 0，于是：
//  1. `store.NoteHits` 从 query_log 数 `note:<id>` 命中，**从来没有数据**，
//     它支撑的“常被命中的笔记提升 importance”（maintain 月度那一跑）从上线起就是空转；
//  2. 任何“某次查询命中了哪条笔记”的离线分析都做不了（234 条历史行里 111 条含 0，含义不明）。
func (r *Recaller) logQuery(query string, mode Mode, res Result) {
	ids := make([]string, 0, len(res.Hits))
	for _, h := range res.Hits {
		if h.Event.EventID > 0 {
			ids = append(ids, strconv.FormatInt(h.Event.EventID, 10))
			continue
		}
		if h.SessionID != "" {
			ids = append(ids, h.SessionID) // 伪会话：note:12 / page:3 / doc:5
		}
	}
	cands := make([]string, 0, len(res.Stats.Cands))
	for k, v := range res.Stats.Cands {
		cands = append(cands, fmt.Sprintf("%s:%d", k, v))
	}
	sort.Strings(cands)
	row := store.QueryLogRow{
		Mode: string(mode), Q: query, Project: "",
		ResultN: res.Stats.Returned, Bytes: res.Bytes, LatencyMS: res.Stats.LatencyMS,
		ScoreJSON: `{"cands":"` + strings.Join(cands, ",") + `"}`, PickedIDs: strings.Join(ids, ","),
	}
	if len(res.Hits) > 0 {
		row.Project = res.Hits[0].Project
	}
	_ = r.db.LogQuery(row)
}

func estTokens(bytes int) int { return (bytes + 3) / 4 }

// render 按 mode 出文本，并在超预算时从尾部裁（永远保留 top1）。
func render(hits []Hit, mode Mode, b Budget) string {
	if len(hits) == 0 {
		return NoHitText
	}
	// 早停：top1 分数是第二名的 2 倍以上，就只给 1 条全文
	earlyStop := len(hits) == 1 || (len(hits) > 1 && hits[0].Score > 2*hits[1].Score)
	limit := len(hits)
	if earlyStop {
		limit = 1
	}
	if limit > b.Limit {
		limit = b.Limit
	}

	var lines []string
	projSeen := map[string]struct{}{}
	for i := 0; i < limit; i++ {
		h := hits[i]
		switch {
		case mode == ModeFix:
			if !isToolish(h.Event.Kind) {
				continue
			}
			lines = append(lines, fmt.Sprintf("- %s · %s", firstLine(h.Event.Text, 140), agoOf(h.StartedAt)))
		case mode == ModeOrient:
			// orient：最近活动 + 去重后的活跃项目（同一项目只出现一次）
			if i == 0 {
				lines = append(lines, fmt.Sprintf("近期活动：%s %s（%d 处命中）", agoOf(h.StartedAt), firstLine(h.Title, b.TitleChar), h.Matches))
			}
			proj := firstLine(h.Project, 44)
			if _, seen := projSeen[proj]; !seen {
				projSeen[proj] = struct{}{}
				lines = append(lines, fmt.Sprintf("- %s（%d 处）", proj, h.Matches))
			}
		case mode == ModeBlame:
			lines = append(lines, fmt.Sprintf("%d) %s · %s · %d 处", i+1, firstLine(h.Title, b.TitleChar), agoOf(h.StartedAt), h.Matches))
		case mode == ModeContext || mode == ModeInject:
			ref := refOf(h)
			if i == 0 {
				lines = append(lines, fmt.Sprintf("%s 「%s」 %s · %d 处", ref, firstLine(h.Title, b.TitleChar), agoOf(h.StartedAt), h.Matches))
				lines = append(lines, bodyOf(h))
			} else if h.Body != "" {
				// 正文补充（`MNEMO_SNIPPET_EVENTS`）：这几条命中也被补过正文，一起给出来。
				lines = append(lines, fmt.Sprintf("%s 「%s」 %s · %d 处", ref, firstLine(h.Title, b.TitleChar), agoOf(h.StartedAt), h.Matches))
				lines = append(lines, bodyOf(h))
			} else {
				lines = append(lines, fmt.Sprintf("%s 「%s」 %s · %d 处", ref, firstLine(h.Title, b.TitleChar), agoOf(h.StartedAt), h.Matches))
			}
			lines = append(lines, conflictLines(h)...)
		default: // recall
			ref := refOf(h)
			if i == 0 {
				lines = append(lines, fmt.Sprintf("%s 「%s」 %s · %d 处", ref, firstLine(h.Title, b.TitleChar), agoOf(h.StartedAt), h.Matches))
				lines = append(lines, bodyOf(h))
			} else if h.Body != "" {
				lines = append(lines, fmt.Sprintf("%s 「%s」 %s · %d 处", ref, firstLine(h.Title, b.TitleChar), agoOf(h.StartedAt), h.Matches))
				lines = append(lines, bodyOf(h))
			} else {
				lines = append(lines, fmt.Sprintf("%s 「%s」 %s · %d 处", ref, firstLine(h.Title, b.TitleChar), agoOf(h.StartedAt), h.Matches))
			}
			lines = append(lines, conflictLines(h)...)
		}
	}
	if earlyStop && len(hits) > 1 {
		lines = append(lines, fmt.Sprintf("（早停：仅 1 条，另有 %d 个弱相关会话）", len(hits)-1))
	}
	out := strings.Join(lines, "\n")

	// 字节兜底：超预算就依次丢尾部行，但至少留 top1 那两行
	for len(out) > b.MaxBytes && len(lines) > 2 {
		lines = lines[:len(lines)-1]
		out = strings.Join(lines, "\n")
	}
	if len(out) > b.MaxBytes {
		out = trimBrokenTail(out[:b.MaxBytes])
	}
	return out
}

// bodyOf 一条命中的正文：补过就用 Body（该会话最近 N 条散文事件），否则用命中事件。
func bodyOf(h Hit) string {
	if h.Body != "" {
		return h.Body
	}
	return h.Event.Text
}

func isToolish(kind string) bool { return kind == "tool_result" || kind == "tool_call" }

// conflictLines 一条笔记的“结论相反”提醒（v15，只来自声明边）。
//
// 为什么用 ⚠ 而不是把它当成一条命中：它不占名额、不进排名，只是把“这两条相互矛盾”
// 这件事告诉读者（人或模型）—— 判断谁对是人的事。漏了它，两条矛盾结论会一起被当依据。
func conflictLines(h Hit) []string {
	if len(h.Conflicts) == 0 {
		return nil
	}
	out := make([]string, 0, len(h.Conflicts))
	for _, c := range h.Conflicts {
		out = append(out, fmt.Sprintf("  ⚠ 与 #%d 结论相反（已声明，需人裁决）：%s", c.NoteID, firstLine(c.Text, 60)))
	}
	return out
}

func refOf(h Hit) string {
	ref := short(h.SessionID)
	if h.Event.TurnIdx > 0 {
		ref = fmt.Sprintf("%s#%d", ref, h.Event.TurnIdx)
	}
	// 机器自动接受的笔记打个"(待核)"（默认关：`MNEMO_NOTE_STATE_TAG=1` 打开）。
	//
	// 为什么默认关：它按定义不改变排序与命中（只多 7 个字节），而注入预算是硬上限 ——
	// 2026-12-07 的 A/B（en-holdout + inject-notes × 两档）显示命中逐个不变、
	// 字节 +0.4~1.3%，也就是说"现在的收益为零、代价是预算"。要开先在单机上量一轮。
	if h.Provisional && NoteStateTagOn() {
		ref += "(待核)"
	}
	return ref
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func agoOf(ms int64) string {
	if ms == 0 {
		return "时间未知"
	}
	d := time.Since(time.UnixMilli(ms))
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	}
}

func firstLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// NoteStateTagOn `MNEMO_NOTE_STATE_TAG=1` 时给机器自动接受的笔记打"(待核)"。
//
// 导出出来是因为**注入块有自己的渲染器**（`cmd/mnemo/inject.go` 的 renderInject：
// 笔记渲染成「正文 · 项目 · 短 id」，不走 refOf）。两处都要能问同一个开关 ——
// 只改一处的结果是"recall 里看得见待核、注入里看不见"，而注入才是模型每轮真正读到的。
func NoteStateTagOn() bool { return envInt("MNEMO_NOTE_STATE_TAG", 0) == 1 }

// Package extract 从会话里**零模型**抽取"值得记住的结论"候选（给笔记转正用）。
//
// 为什么必须是零模型：笔记是 base 档能力（`internal/tier` 里 notes 是 imported/零模型）。
// 如果靠模型总结，就等于把 base 档最有用的一层绑死在 API key 上 —— 与这个项目的定位冲突。
//
// 抽取靠**标记词 + 结构**，不靠理解：
//
//   - 结论标记：`结论:` `决定:` `根因` `原因是` `教训` `注意` `必须` `一律` `以后` `不要再` `已修复`
//   - 结构信号：assistant 的最后一条消息里的列表项（人读的时候也是先看这个）
//   - 反信号：问句（`吗？`/`？` 结尾）、TODO/待办、纯路径、纯命令、过短/过长
//
// 它的定位是**候选生成器，不是自动写库**：产出 `state=pending` 的笔记，人一条条 accept。
// 这是刻意的 —— 抽取出来的句子没有上下文时经常是"对但不完整"，自动入库会污染召回。
// 实测口径见 docs/bench-tuning.md §36。
package extract

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/nekoleamo/mnemo/internal/payload"
	"github.com/nekoleamo/mnemo/internal/store"
)

// Candidate 一条候选笔记。
type Candidate struct {
	Text string // 建议的笔记正文（已压成一行、截断）
	// Quote 来源引文：这一条是从哪句原话抽出来的（逐字、已压空白、≤200 字符）。
	// 为什么必须带上：`note accept` 要核验它 —— 抽歪的那类笔记（把"考虑过"写成"决定用"）
	// 只有靠"结论 vs 原话"的逐字比对才能自动发现，而候选阶段正是唯一还握着原话的时刻。
	Quote     string
	Kind      string // decision | gotcha | convention | fact | todo | rejected
	SessionID string
	EventID   int64
	Project   string
	Score     float64  // 越大越像"该记下来的结论"
	Why       []string // 命中理由（给人复核用，不是给机器用的）
}

// Opt 抽取参数。
type Opt struct {
	Since         int64 // 只看这之后开始/更新的会话（0 = 不限）
	Limit         int   // 最多返回多少条候选
	MinRunes      int   // 正文最短（默认 12 个字符：再短的多半是"好的/继续"）
	MaxRunes      int   // 正文最长（默认 220：笔记是一句结论，不是段落）
	MaxPerSession int   // 单个会话最多贡献几条（默认 3，防长会话刷屏）
	// Sessions 这一轮最多扫几个会话（0 = 全库，默认）。分片的意义见 Scan 的注释：
	// 全局取 N 条事件会被几条长会话吃满，覆盖不了库里的会话分布。
	Sessions int
	// EventsPerSession 每个会话内部最多看几条事件（默认 80，取最后 80 条）。
	EventsPerSession int
	// Profile 语言包/域包名（空 = 默认 zh-coding）。换语言/域时只换它，
	// 抽取算法本身不变 —— 见 profile.go。
	Profile string
}

// 标记词与反信号现在由 Profile 提供（见 profile.go）：
// 默认 zh-coding 与历史行为逐字节相同，换语言/域只换 profile。

// Extract 从一段文本（一条事件）里抽候选句（默认语言包）。纯函数，便于单测。
func Extract(text string) []Candidate { return ExtractWith(text, GetProfile("")) }

// ExtractWith 按指定语言包/域包抽取。
//
// 注意：换 profile 会改变抽出的笔记集合（标记词不同），所以换之前要先量
// 接受率与召回（docs/bench-tuning.md §36 的口径）—— 不是换个配置就完事。
func ExtractWith(text string, p Profile) []Candidate {
	var out []Candidate
	for _, raw := range splitSentences(text) {
		c, ok := judgeWith(raw, p)
		if ok {
			out = append(out, c)
		}
	}
	return out
}

// splitSentences 按句号/分号/换行/列表符切句，并去掉 Markdown 装饰。
//
// 为什么不按行长切：assistant 的回答常常一段一句，按行切会把"结论：xxx。
// 所以 xxx。"整段丢进来（太长），按句号切才能拿到"结论"那一句。
func splitSentences(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var parts []string
	var cur strings.Builder
	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		s = strings.TrimLeft(s, "-*+•0123456789.、) ")
		s = strings.TrimSpace(s)
		if s != "" {
			parts = append(parts, s)
		}
	}
	for _, r := range text {
		switch r {
		case '\n', '。', '；', ';':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return parts
}

// judgeWith 判断一句是否像"该记下来的结论"（标记词/反信号来自 profile）。
func judgeWith(s string, p Profile) (Candidate, bool) {
	trimmed := strings.TrimSpace(s)
	n := len([]rune(trimmed))
	if n < 12 || n > 400 {
		return Candidate{}, false
	}
	// Markdown 行首装饰（`##`/`- `/`**`/引用符）在这里就清掉，**不能留到后面**：
	// 所有"句首"判据（命令句/报告行/指代开头）都靠首字，而列表项 `- 发布 0.12.2…`
	// 以 "-" 开头会让它们全部失效（实测一条"发布…"就这么漏进了候选）。
	trimmed = cleanMarkdown(trimmed)
	if trimmed == "" {
		return Candidate{}, false
	}
	if n = len([]rune(trimmed)); n < 12 {
		return Candidate{}, false
	}
	// 反信号：问句/过程描述/纯符号
	for _, neg := range p.Negatives {
		if strings.Contains(strings.ToLower(trimmed), strings.ToLower(neg)) {
			return Candidate{}, false
		}
	}
	if isMostlyCode(trimmed) {
		return Candidate{}, false
	}
	if looksLikeToolPayload(trimmed) {
		return Candidate{}, false
	}
	// 片段与命令（2026-11-27 加，起因：时间线上一半笔记是半句/命令行）：
	//   · 以命令开头 → 那是干活，不是结论（`echo '…'` / `go test …` / `mnemo …`）
	//   · 括号引号不配对 → 从长句里切出来的片段
	//   · 以连接词开头 / 以逗号顿号括号结尾 → 半句
	// 这四类在注入里全是噪声：它们排在最前（笔记权重最高），模型会当成"定下来的结论"
	if isCommandLike(trimmed) || unbalanced(trimmed) || isFragment(trimmed) {
		return Candidate{}, false
	}
	// 自包含性（2026-12-01 加；`Profile.Pronouns` 早就在域包里定义，但一直没人用）：
	// 单拎出来读不懂的句子不该成为"结论"。实测 `note propose --dry` 的头两条就是这类：
	//   「此时词面覆盖类信号已耗尽，…」     ← 指代开头，读者不知道"此时"是什么时候
	//   「过门后默认为 0.9**：固定题集 20 对…」 ← 强调残留，原句是重述
	//   「文档：方案 §0… / §10.3… / §10.4…」  ← 报告行（清单拼接），换个时间就过时
	if startsWithReferent(trimmed, p.Pronouns) {
		return Candidate{}, false
	}
	if strings.Contains(trimmed, "**") {
		return Candidate{}, false
	}
	if isReportLine(trimmed) {
		return Candidate{}, false
	}
	// 命令句（"顺带把 X 改成 Y"、"跑完告诉我"）：这是**待办**，不是结论 ——
	// 结论是"定下来的状态"，命令句是"还要去做的事"。实测 propose 输出里这类占多数。
	if isImperative(trimmed) {
		return Candidate{}, false
	}
	for _, tv := range tailVerbs {
		if strings.HasSuffix(trimmed, tv) {
			return Candidate{}, false
		}
	}
	// 角色扮演/任务书（"以资深财务经理身份执行：…"）：不是结论，是提示词。
	// 判据用"以…身份/角色"而不是首字 `以` —— `以后…` 是最常见的约定开头，砍了就误伤。
	if head30 := trimmed[:min(len(trimmed), 30)]; strings.HasPrefix(trimmed, "以") &&
		(strings.Contains(head30, "身份") || strings.Contains(head30, "角色")) {
		return Candidate{}, false
	}
	// 多分句长句（≥3 个逗号）：实测这类全是"过程叙述/症状描述"，不是一句结论。
	// 笔记的定位是"一句可执行的结论"，宁可漏也不要让人复核时一行行删。
	if strings.Count(trimmed, "，") >= 3 {
		return Candidate{}, false
	}
	// 标题式清单（"文档地图 / 开发约定 / 明确不做（六条…）"）：A / B / C + 括号注释，
	// 没有谓语，读的人不知道到底定了什么。（"Go 单二进制 / base 纯词法"这类规格串没有括号，要留。）
	if strings.Count(trimmed, " / ") >= 2 && strings.ContainsAny(trimmed, "（）()") {
		return Candidate{}, false
	}
	// 通用 payload 判据（internal/payload）：补原来漏的类型 ——
	// 二进制、长 base64、XML/CSV、unified diff 都不是"一句结论"。
	// 只排除这些确定的类型，JSON/JSONL 仍由 looksLikeToolPayload 单独管
	// （那条还带了命令特征，比单纯看格式更严）。
	switch payload.Looks(trimmed) {
	case payload.Binary, payload.Base64, payload.XML, payload.CSV, payload.Diff:
		return Candidate{}, false
	}
	// 以标点开头 = 从句子里切出来的半截（实测 `:53 那次 apply 才改成 475712`）
	if r := []rune(trimmed); len(r) > 0 && !unicode.IsLetter(r[0]) && !unicode.IsDigit(r[0]) && !unicode.Is(unicode.Han, r[0]) {
		return Candidate{}, false
	}
	// 列表拼接（`Now progress.md 记录 + 里程碑行 + Plan 口径文档`）：名词串在一起，没有谓语
	if strings.Count(trimmed, " + ") >= 2 {
		return Candidate{}, false
	}
	// 括号里说完、正文只剩一个标题的（"两条必须记住的坑（已写进规则）"、"文档（按项目约定均在本地）"）：
	// 去掉括号内容后正文 < 12 字 ⇒ 这是标题/索引行，不是一句结论。
	if len([]rune(stripBrackets(trimmed))) < 12 {
		return Candidate{}, false
	}
	// 列表小标题（"A. 阻断级：…"、"二、挖出的硬约束：…"）：cleanMarkdown 只清阿拉伯数字序号，
	// 字母/中文数字序号要单独判 —— 它们是"这一段的标题"，不是一句结论。
	if looksLikeEnumHead(trimmed) {
		return Candidate{}, false
	}

	kind, score := "fact", 0.0
	var why []string
	// 大小写不敏感匹配：中文没有大小写，但换到英文/德文时 "Root cause" 必须命中 "root cause"。
	// 这是"标记词表可换语言"能成立的前提 —— 否则每个语言包都要穷举大小写变体。
	lower := strings.ToLower(trimmed)
	for _, m := range p.Markers {
		for _, w := range m.Words {
			if strings.Contains(lower, strings.ToLower(w)) {
				if m.Weight > score {
					kind, score = m.Kind, m.Weight
				}
				why = append(why, w)
			}
		}
	}
	if score == 0 {
		return Candidate{}, false
	}
	// 修复类标记但句子里没有具体对象 = 无内容的评价句（"修好了，而且确认了实测路径"）：
	// 读者无法从这里知道修了什么，进笔记层只会占位。
	if !hasConcrete(trimmed) {
		for _, w := range []string{"修好了", "已修复", "已解决", "已改"} {
			if strings.Contains(trimmed, w) {
				return Candidate{}, false
			}
		}
	}
	// 句子里有具体对象（路径/命令/标识符/数字）更像"可执行的结论"
	if hasConcrete(trimmed) {
		score += 0.2
		why = append(why, "含具体对象")
	}
	// 疑问/建议口气降权
	if strings.HasPrefix(trimmed, "建议") || strings.HasPrefix(trimmed, "可以") {
		score -= 0.1
	}
	return Candidate{Text: collapse(trimmed), Kind: kind, Score: score, Why: why}, true
}

// isMostlyCode 纯代码/路径/命令行不算结论（没有"道理"可记）。
func isMostlyCode(s string) bool {
	var letters, code int
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.Is(unicode.Han, r):
			letters++
		case r == '/' || r == '_' || r == '\\' || r == '=' || r == '{' || r == '}' ||
			r == '(' || r == ')' || r == '|' || r == '$':
			code++
		}
	}
	if code > letters {
		return true
	}
	// 第二判据：**语法符号密度**。第一判据只看"符号 vs 字母"，对
	// `do printf "%-14s" "$s(always)"` 这种"字母多但明显是 shell"的行无效
	// （实测英文包下它被当成 convention 抽出来）。
	// 这条判据与语言无关（任何语言的代码行符号都密），所以放在通用逻辑里而不是语言包里。
	var syntax, total int
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		total++
		switch r {
		case '"', '\'', '`', '$', '%', '{', '}', '(', ')', '=', '|', '&', ';', '<', '>', '\\', '[', ']', '#', '*':
			syntax++
		}
	}
	if total == 0 {
		return false
	}
	if float64(syntax)/float64(total) > 0.10 {
		return true
	}
	// 第三判据：命令行特征（管道、重定向、选项、转义引号、反引号）。
	// 这三条任意命中即算代码 —— 它们在任何语言的代码/终端输出里都罕见出现在自然句里。
	for _, hint := range []string{" 2>/dev/null", " 2>&1", "| ", "--json", "--db", "\\\"", "`", "$(", "$s", "&&", "||", " # "} {
		if strings.Contains(s, hint) {
			return true
		}
	}
	return false
}

// cleanMarkdown 去掉行首的标题/引用/加粗/代码围栏残留（它们不是内容的一部分）。
//
// 保留行内的 `标识符`：那一句常常正因为有它才有价值（"禁 `ORDER BY rank`"）。
func cleanMarkdown(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "#>-*• ")
	// 行首序号（8. / 12、 / 3)）也不是内容
	if i := strings.IndexFunc(s, func(r rune) bool {
		return r != '.' && r != '、' && r != ')' && r != ' ' && (r < '0' || r > '9')
	}); i > 0 {
		s = strings.TrimLeft(s[i:], " .、)")
	}
	for strings.HasPrefix(s, "**") && strings.HasSuffix(s, "**") && len(s) > 4 {
		s = strings.TrimSuffix(strings.TrimPrefix(s, "**"), "**")
	}
	s = strings.TrimSpace(s)
	// Python heredoc/JSON 拼接残留（`, ‘//`, `",’` 开头）：都不是"结论"
	if strings.HasPrefix(s, ",") || strings.HasPrefix(s, "'") || strings.HasPrefix(s, `"`) {
		return ""
	}
	// 代码围栏/表格行/Python heredoc 残留：都不是"结论"
	if strings.HasPrefix(s, "```") || strings.HasPrefix(s, "|") || strings.Contains(s, "\x27\x27\x27") {
		return ""
	}
	return s
}

// looksLikeToolPayload 工具调用/JSON/代码转义片段不算结论。
//
// 为什么必须单独判：assistant 事件里夹着大量 `{"command":"cd …"}` 这种工具调用载荷，
// 它们含"必须/不能"之类的词（命令里常常有），光靠标记词会全捞进来（实测前 8 条里 3 条是这种）。
func looksLikeToolPayload(s string) bool {
	if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") || strings.HasSuffix(s, "}") {
		return true
	}
	// 判据与语言无关：JSON/JSONL 片段的键值分隔符 `":"`、数组起始 `[{"`、闭合 `"}]`
	// 在任何自然语言的句子里都不会出现（实测英文包下 JSON 片段被当成结论抽出）。
	for _, bad := range []string{`"command"`, `"path"`, `"content"`, `":"`, `[{"`, `"}]`, `\n`, `\t`, "\t", "func(", "t.Fatal"} {
		if strings.Contains(s, bad) {
			return true
		}
	}
	// 反引号过多 = 代码块（正常结论里最多出现一两个标识符）
	if strings.Count(s, "`") > 3 {
		return true
	}
	return false
}

// hasConcrete 句子里有没有"具体对象"（路径、命令、标识符、数字、反引号）。
func hasConcrete(s string) bool {
	if strings.Contains(s, "`") || strings.Contains(s, "/") {
		return true
	}
	hasDigit := false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			hasDigit = true
			break
		}
	}
	return hasDigit
}

// collapse 压成一行并截断（笔记的正文习惯：一句结论，不带换行）。
func collapse(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 220 {
		s = string(r[:220]) + "…"
	}
	return s
}

// Scan 扫库抽候选：会话分片 → assistant/user 事件 → 候选句 → 去掉与已有笔记重复的。
//
// 只扫 assistant 与 user：tool 输出是机器的日志，几乎不会有"结论"（个别有，
// 但那需要读输出上下文，零模型读不动）。
//
// **为什么按会话分片**（2026-12-01 改，覆盖率的根因）：以前是"全局取最近 4000 条事件"
// （`ORDER BY e.ts DESC LIMIT 4000`），而事件数在会话之间极不均衡 —— 一条长会话就有上千条，
// 4000 条窗口被最近几条长会话吃满，其余会话一条都扫不到。实测后果：accepted 笔记只覆盖
// **29/604 个会话（5%）**，而库里并不缺"结论句"。
// 现在先挑会话（优先还没有 accepted 笔记的、组内按时间新→旧），再在每个会话内部取
// 最近 EventsPerSession 条事件 —— 候选自然摊到上百个会话上。
func Scan(db *store.DB, opt Opt) ([]Candidate, error) {
	if opt.Limit <= 0 {
		opt.Limit = 30
	}
	if opt.MinRunes <= 0 {
		opt.MinRunes = 12
	}
	if opt.MaxPerSession <= 0 {
		opt.MaxPerSession = 3
	}
	if opt.EventsPerSession <= 0 {
		opt.EventsPerSession = 80
	}
	prof := GetProfile(opt.Profile)

	targets, err := scanSessions(db, opt)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	var cands []Candidate
	for _, t := range targets {
		if len(cands) >= opt.Limit {
			break
		}
		// 会话内部取**最后** EventsPerSession 条：assistant 的收尾总结最像结论
		rows, err := db.R().Query(`SELECT id, text FROM events
			WHERE session_id = ?1 AND role IN ('assistant','user') AND length(text) BETWEEN 24 AND 2000
			ORDER BY id DESC LIMIT ?2`, t.id, opt.EventsPerSession)
		if err != nil {
			return nil, err
		}
		n := 0
		for rows.Next() {
			var id int64
			var text string
			if err := rows.Scan(&id, &text); err != nil {
				rows.Close()
				return nil, err
			}
			for _, c := range ExtractWith(text, prof) {
				key := normKey(c.Text)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				c.SessionID, c.EventID, c.Project = t.id, id, t.project
				c.Quote = store.QuoteTrim(text)
				cands = append(cands, c)
				n++
				if n >= opt.MaxPerSession {
					break
				}
			}
			if n >= opt.MaxPerSession {
				break
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// 与已有笔记去重（同项目 + 高相似度）：候选生成器最丢人的失败是"提议一条你已经写过的"
	existing, err := db.ListNotes("", "", "", 5000)
	if err != nil {
		return nil, err
	}
	var kept []Candidate
	for _, c := range cands {
		if similarToAny(c.Text, existing) {
			continue
		}
		// 候选**之间**去重：同一处改动常在相邻两条 assistant 事件里各说一遍
		// （实测 propose 输出里出现过 10、11 两条几乎同句），人复核时白看一遍。
		if similarToAny(c.Text, keptAsNotes(kept)) {
			continue
		}
		kept = append(kept, c)
	}
	sort.SliceStable(kept, func(a, b int) bool {
		if kept[a].Score != kept[b].Score {
			return kept[a].Score > kept[b].Score
		}
		return kept[a].EventID > kept[b].EventID
	})
	if len(kept) > opt.Limit {
		kept = kept[:opt.Limit]
	}
	return kept, nil
}

// scanSession 一个待扫的会话（带上项目，省得每条事件再 JOIN 一次）。
type scanSession struct {
	id      string
	project string
}

// scanSessions 挑这一轮要扫的会话：**先补覆盖，再补新鲜**。
//
// 排序依据 `COUNT(accepted 笔记)` 升序 —— 没有结论的会话排最前，这是"覆盖 5% → 20%"
// 这个目标的直接实现（否则永远是那几条高产会话贡献候选）。同组内按开始时间新→旧。
func scanSessions(db *store.DB, opt Opt) ([]scanSession, error) {
	q := `SELECT s.id, COALESCE(s.project,'')
		FROM sessions s
		LEFT JOIN notes n ON n.state = 'accepted' AND (
		    n.source_session = s.id
		    OR (length(n.source_session) >= 8 AND length(n.source_session) < length(s.id)
		        AND s.id LIKE n.source_session || '%'))
		WHERE s.deleted_at IS NULL`
	var args []any
	if opt.Since > 0 {
		q += ` AND s.started_at >= ?1`
		args = append(args, opt.Since)
	}
	q += ` GROUP BY s.id ORDER BY COUNT(n.id) ASC, s.started_at DESC`
	if opt.Sessions > 0 { // 0 = 全库（默认；实测 604 个会话全扫 ≈2.7 s，没必要抽样）
		q += ` LIMIT ?` + strconv.Itoa(len(args)+1)
		args = append(args, opt.Sessions)
	}
	rows, err := db.R().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scanSession
	for rows.Next() {
		var s scanSession
		if err := rows.Scan(&s.id, &s.project); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// keptAsNotes 把已收候选包成 Note 视图，复用 similarToAny 的 bigram 覆盖率判据。
func keptAsNotes(cs []Candidate) []store.Note {
	out := make([]store.Note, 0, len(cs))
	for _, c := range cs {
		out = append(out, store.Note{Text: c.Text})
	}
	return out
}

// normKey 去重键：归一化（小写、去标点、压空白）。
func normKey(s string) string {
	return strings.Join(strings.Fields(store.Normalize(s)), " ")
}

// similarToAny 与已有笔记的相似度是否已经"够像"（重复）。
//
// 用 bigram 覆盖率而不是编辑距离：中文的编辑距离对"加一个词"极不敏感
// （"用 A 而不用 B" vs "用 A" 距离很小但意思可能相反），覆盖率更稳。
func similarToAny(text string, notes []store.Note) bool {
	bg := strings.Fields(store.Bigrams(store.Normalize(text)))
	if len(bg) == 0 {
		return false
	}
	set := map[string]struct{}{}
	for _, t := range bg {
		set[t] = struct{}{}
	}
	for _, n := range notes {
		nb := strings.Fields(store.Bigrams(store.Normalize(n.Text)))
		if len(nb) == 0 {
			continue
		}
		have := map[string]struct{}{}
		for _, t := range nb {
			have[t] = struct{}{}
		}
		hit := 0
		for t := range set {
			if _, ok := have[t]; ok {
				hit++
			}
		}
		if float64(hit)/float64(len(set)) >= 0.75 {
			return true
		}
	}
	return false
}

// WhyText 命中理由压成一行（CLI 打印用）。
func (c Candidate) WhyText() string {
	if len(c.Why) == 0 {
		return ""
	}
	return strings.Join(c.Why, "、")
}

// String 便于日志/测试输出。
func (c Candidate) String() string {
	return fmt.Sprintf("[%s %.2f] %s（%s）", c.Kind, c.Score, c.Text, c.SessionID)
}

// commandVerbs 一句话是不是"在跑命令"（这些开头的多半是操作记录，不是结论）。
var commandVerbs = []string{
	"echo ", "cd ", "ls ", "cat ", "git ", "go ", "npm ", "npx ", "pnpm ", "yarn ",
	"curl ", "wget ", "bash ", "sh ", "zsh ", "python ", "python3 ", "node ", "uv ",
	"uvx ", "sqlite3 ", "docker ", "make ", "brew ", "sed ", "awk ", "grep ", "rg ",
	"mnemo ", "scp ", "ssh ", "tar ", "cp ", "mv ", "rm ", "mkdir ", "chmod ", "export ",
}

// isCommandLike 以命令动词开头（允许前面有 `$` / `>` 提示符）。
func isCommandLike(s string) bool {
	t := strings.TrimLeft(s, "$> #\t")
	low := strings.ToLower(t)
	for _, v := range commandVerbs {
		if strings.HasPrefix(low, v) {
			return true
		}
	}
	// 带反引号/变量展开的片段：`$(…)`、`${…}` 出现在句首或成对缺失时都不是结论
	if strings.HasPrefix(t, "`") || strings.HasPrefix(t, "$(") {
		return true
	}
	return false
}

// unbalanced 括号/引号是否配对（不配对的几乎都是从长句里切出来的）。
func unbalanced(s string) bool {
	pairs := [][2]rune{{'(', ')'}, {'（', '）'}, {'[', ']'}, {'【', '】'}, {'「', '」'}}
	for _, p := range pairs {
		if strings.Count(s, string(p[0])) != strings.Count(s, string(p[1])) {
			return true
		}
	}
	// 双引号：奇数个就是被切开了（中文引号同理）
	for _, q := range []string{`"`, "“", "”"} {
		if strings.Count(s, q)%2 == 1 {
			return true
		}
	}
	return false
}

// stripBrackets 去掉成对的括号内容（中英文圆括号/方括号），用来判断"正文是不是只有个标题"。
func stripBrackets(s string) string {
	pairs := [][2]rune{{'(', ')'}, {'（', '）'}, {'[', ']'}, {'【', '】'}}
	for _, p := range pairs {
		for {
			i := strings.IndexRune(s, p[0])
			if i < 0 {
				break
			}
			j := strings.IndexRune(s[i:], p[1])
			if j < 0 {
				break
			}
			s = s[:i] + s[i+j+len(string(p[1])):]
		}
	}
	return strings.TrimSpace(s)
}

// startsWithReferent 句首是不是指代/指示词（"它/这/此时/上述…"）—— 这类句子离开上文就读不懂。
//
// 判据只认**开头**（前 2 个字内）：句中出现的指代是正常的（"这条路径是每段约 36ms 的线性成本"）。
func startsWithReferent(s string, pronouns []string) bool {
	head := []rune(s)
	if len(head) > 2 {
		head = head[:2]
	}
	h := string(head)
	for _, pn := range pronouns {
		if pn == "" {
			continue
		}
		if strings.HasPrefix(h, pn) || strings.HasPrefix(s, pn) {
			return true
		}
	}
	// 语言无关的兜底：中文里最常见的两个"接上文"起手式
	for _, h2 := range []string{"此时", "这里", "上面", "前面", "上述", "前者", "后者"} {
		if strings.HasPrefix(s, h2) {
			return true
		}
	}
	return false
}

// looksLikeEnumHead 是不是列表小标题（"A. …" / "二、…" / "（1）…"）。
func looksLikeEnumHead(s string) bool {
	r := []rune(s)
	if len(r) < 3 {
		return false
	}
	// 字母序号：`A. ` / `B、`（后跟分隔符）
	if (r[0] >= 'A' && r[0] <= 'Z') || (r[0] >= 'a' && r[0] <= 'z') {
		if r[1] == '.' || r[1] == '、' || r[1] == ')' || r[1] == '）' {
			return true
		}
	}
	// 中文数字序号：`二、` / `十二、`
	cn := "一二三四五六七八九十"
	if strings.IndexRune(cn, r[0]) >= 0 {
		for i := 1; i < len(r) && i <= 3; i++ {
			if r[i] == '、' || r[i] == '.' || r[i] == '）' {
				return true
			}
			if strings.IndexRune(cn, r[i]) < 0 {
				break
			}
		}
	}
	return false
}

// imperativeHeads 这些起手的句子是"要去做的事"（命令/请求），不是"已经定下来的结论"。
var imperativeHeads = []string{
	"把", "跑", "试", "看", "给", "发", "改", "删", "加", "装", "重新", "再",
	"请", "帮我", "麻烦", "顺带", "顺便", "记得", "记住", "别忘了", "不要忘了", "接下来",
	// 状态汇报（"现在到了 A2，这是一个 1.5 天的独立阶段…"）：说的是"走到哪了"，
	// 而"走到哪了"由 timeline / sessions wip 回答，不该占笔记层。
	"现在", "目前", "已经", "这是", "还剩",
	// 发布/收尾类宣布（"发布 0.12.2（途中撞了两个坑…）"）：是进度，Python 不如 timeline
	"发布", "上线", "完成", "搞定", "收尾",
}

// tailVerbs 以这些动词结尾的句子是"还要去做的事"（"…现在的颜色和黑底不好分辨，全面检查"）。
var tailVerbs = []string{"检查", "核对", "验证", "确认", "排查", "看看", "再试", "补上", "加上", "改掉"}

// isImperative 是不是命令句/请求句（"顺带把 §14.8 改成…"、"跑完把结论告诉我"）。
func isImperative(s string) bool {
	for _, h := range imperativeHeads {
		if strings.HasPrefix(s, h) {
			return true
		}
	}
	return false
}

// reportHeads 以这些词开头 + 紧跟冒号的，是"工作报告行"而不是结论。
//
// 实测样本：「文档：方案 §0 开工卡片 / §10.3 L1 表…」「进度：3/4」这类句子。
// 它们的寿命极短（下一个时间点就过时），进笔记层只会挤掉真正的结论。
var reportHeads = []string{
	"文档", "方案", "文件", "参数", "输出", "日志", "结果", "命中", "来源", "进度", "改动",
	"变更", "测试", "报错", "命令", "路径", "版本", "耗时", "延迟", "字节", "token", "花费",
	// 提示词/任务书里的字段名（"证据: 引用关键代码 2-6 行"、"前置：…"）：
	"证据", "要求", "规则", "步骤", "流程", "格式", "身份", "角色", "前提", "前置", "验收",
}

// isReportLine 是不是「文档：…」这种报告行。
func isReportLine(s string) bool {
	i := strings.IndexAny(s, "：:")
	if i <= 0 || i > 6 {
		return false
	}
	head := strings.TrimSpace(s[:i])
	for _, h := range reportHeads {
		if strings.EqualFold(head, h) {
			return true
		}
	}
	return false
}

// fragmentHeads 这些开头的句子是"接着上一句说的"，单独拿出来没有主语。
var fragmentHeads = []string{
	"且", "但", "而", "所以", "因此", "因为", "并且", "然后", "另外", "不过", "而且", "至于",
	// 同理/同样/此外…：这些是"接着上一条说的"，单独拿出来没有主语也说不清对象
	"同理", "同样", "此外", "同时", "顺便", "于是", "也就是", "这也是", "这正是", "这只是",
	"那就", "随后", "接着", "最后",
}

// isFragment 半句判定：以连接词开头，或以逗号/顿号/开括号结尾。
func isFragment(s string) bool {
	for _, h := range fragmentHeads {
		if strings.HasPrefix(s, h) {
			return true
		}
	}
	last := []rune(s)
	if len(last) == 0 {
		return true
	}
	switch last[len(last)-1] {
	case '，', '、', '（', '(', '：', ':', '；', ';', '…':
		return true
	}
	return false
}

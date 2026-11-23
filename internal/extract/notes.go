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
	"strings"
	"unicode"

	"github.com/nekoleamo/mnemo/internal/payload"
	"github.com/nekoleamo/mnemo/internal/store"
)

// Candidate 一条候选笔记。
type Candidate struct {
	Text      string // 建议的笔记正文（已压成一行、截断）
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
	// 通用 payload 判据（internal/payload）：补原来漏的类型 ——
	// 二进制、长 base64、XML/CSV、unified diff 都不是"一句结论"。
	// 只排除这些确定的类型，JSON/JSONL 仍由 looksLikeToolPayload 单独管
	// （那条还带了命令特征，比单纯看格式更严）。
	switch payload.Looks(trimmed) {
	case payload.Binary, payload.Base64, payload.XML, payload.CSV, payload.Diff:
		return Candidate{}, false
	}
	trimmed = cleanMarkdown(trimmed)
	if trimmed == "" {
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
	for _, hint := range []string{" 2>/dev/null", " 2>&1", "| ", "--json", "--db", "\\\"", "`", "$(", "$s", "&&", "||"} {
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

// Scan 扫库抽候选：最近会话的 assistant/user 事件 → 候选句 → 去掉与已有笔记重复的。
//
// 只扫 assistant 与 user：tool 输出是机器的日志，几乎不会有"结论"（个别有，
// 但那需要读输出上下文，零模型读不动）。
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
	q := `SELECT e.id, e.session_id, COALESCE(s.project,''), e.text
		FROM events e JOIN sessions s ON s.id = e.session_id
		WHERE e.role IN ('assistant','user') AND length(e.text) BETWEEN 24 AND 2000`
	var args []any
	if opt.Since > 0 {
		q += ` AND e.ts > ?`
		args = append(args, opt.Since)
	}
	q += ` ORDER BY e.ts DESC LIMIT 4000`
	rows, err := db.R().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	prof := GetProfile(opt.Profile)
	seen := map[string]struct{}{}
	perSession := map[string]int{}
	var cands []Candidate
	for rows.Next() {
		var id int64
		var sid, project, text string
		if err := rows.Scan(&id, &sid, &project, &text); err != nil {
			return nil, err
		}
		if perSession[sid] >= opt.MaxPerSession {
			continue
		}
		for _, c := range ExtractWith(text, prof) {
			key := normKey(c.Text)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			c.SessionID, c.EventID, c.Project = sid, id, project
			cands = append(cands, c)
			perSession[sid]++
			if perSession[sid] >= opt.MaxPerSession {
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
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

// fragmentHeads 这些开头的句子是"接着上一句说的"，单独拿出来没有主语。
var fragmentHeads = []string{
	"且", "但", "而", "所以", "因此", "因为", "并且", "然后", "另外", "不过", "而且", "至于",
	// 同理/同样/此外…：这些是"接着上一条说的"，单独拿出来没有主语也说不清对象
	"同理", "同样", "此外", "同时", "顺便", "于是", "也就是", "这也是", "这正是", "这只是",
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

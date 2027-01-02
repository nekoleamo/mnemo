package store

// 注入采纳率（D1）：回答"注入了的东西，后来在那个会话里真的被用上了吗"。
//
// 为什么需要它（2026-12-01，路线图 §7）：注入是**唯一每轮都跑的路径**（637 次），
// 而它的价值只有一个间接指标（"命中/空"）—— 没有任何数据回答"帮上忙了吗"。
// 没有这个数，注入侧的每次调整（预算 / 阈值 / 取段 / 条数）都是盲调；
// 它也是对外讲"记忆层有效"的唯一硬证据。
//
// 判定方式（刻意保持零模型、可解释）：
//   - 记账时从注入文本里抽几段**判别片段**（标题 + 摘要开头，见 InjectKeys）；
//   - 统计时在这些片段出现的**同一会话的后续 assistant 事件**里找它们；
//   - 出现任一 → 记为采納。
//
// 已知边界：同一会话继续讨论同一主题时措辞天然会重复，所以这个数是**下界偏高的上限估计**
// （宁可高估也不漏掉真采纳：漏掉会让"注入有效"被系统性低估，而那是更贵的误判）。

import (
	"encoding/json"
	"strings"
	"sync"
	"unicode/utf8"
)

// InjectKeys 从注入文本里抽判别片段（最多 max 段）。
//
// 注入文本的形状是 `- 标题 · 项目 · 短id：摘要`（见 cmd/mnemo/renderInject），笔记行没有摘要。
// 所以每行抽两段：标题（判别力最强，通常是会话第一句）与摘要开头（复述概率最高）。
func InjectKeys(rendered string, max int) []string {
	if max <= 0 {
		max = 6
	}
	lines := strings.Split(rendered, "\n")
	// 计量锚（#m:…）在注入块末尾：必须先给它预留一个槽位，否则前面 ≥3 行内容
	// （每行最多 2 个片段）就能把 out 填满，锚被 len(out)<max 挡掉 ——
	// 而 P3 的不变式是“每次非空注入必有锚”。
	hasMark := false
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), InjectMarkPrefix) {
			hasMark = true
			break
		}
	}
	contentMax := max
	if hasMark {
		if contentMax > 1 {
			contentMax = max - 1 // 留一个槽给计量锚
		} else {
			contentMax = 0
		}
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if len(out) >= contentMax {
			return
		}
		s = strings.TrimSpace(strings.Trim(s, " \t-·，。、；：（）()[]【】<>《》\"'`"))
		if utf8.RuneCountInString(s) < 4 || idLike(s) || keyShapeSkip(s) != "" {
			return
		}
		n := Normalize(s)
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, s)
	}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ">") || strings.HasPrefix(line, "⚠") ||
			strings.HasPrefix(line, TailHintPrefix) {
			continue // 前缀提示行、冲突提示行、深读尾提示都不是"注入的内容"
		}
		// 判别片段 #m:<会话短id>:<seq>（P3）：注入块末尾的稳定 token。
		// 它是**计量锚**不是注入内容：不过形状过滤（含数字/冒号会撞 idLike/keyShapeSkip），
		// 原样记进 keys —— 有了它，每一次非空注入都带至少一个判别片段，adopt 的分母
		// （WithKeys）不再随渲染格式漂移掉到 55%。
		if strings.HasPrefix(line, InjectMarkPrefix) {
			if n := Normalize(line); n != "" && !seen[n] && len(out) < max {
				seen[n] = true
				out = append(out, line)
			}
			continue
		}
		line = strings.TrimPrefix(line, "- ")
		head, body := line, ""
		if i := strings.Index(line, "："); i >= 0 {
			head, body = line[:i], line[i+len("："):]
		}
		if i := strings.Index(head, " · "); i > 0 {
			head = head[:i] // 表头取标题段（后面是项目与短 id）
		}
		add(clipRunes(head, 24))
		add(clipRunes(body, 40))
	}
	return out
}

// TitleShapeSkip 标题侧的机器形状判据：比 ProbeSkipReason 窄——
// 只拒强机器形状（纯符号/Task: 模板/代码/命令/路径引用/JSON），不把「你是/请在/请把/请按/## 」
// 这些人类请求/普通标题前缀当模板（否则「你是什么模型？」会被误跳过，标题落到弱 turn）。
func TitleShapeSkip(s string) string {
	t := strings.TrimSpace(s)
	if t == "" {
		return "empty"
	}
	if r := ProbeSkipReason(t); r != "" {
		if r == SkipTaskTemplate && !hasAnyPrefix(t, []string{"Task:", "task:"}) {
			return ""
		}
		return r
	}
	return ""
}

// keyShapeSkip 判别片段里“结构上不可能被后续回答复述”的机器形状。
//
// 2026-12-17 的 20 条未采纳 audit 里 9/20 的片段本身就是路径、工具输出行、
// 代码引用或“用 X 工具把…”这类上一轮操作的自述：它们做关键词时是纯噪声。
// ProbeSkipReason 管探针输入那一套形状；这里补上片段侧的真样例，仍保持零模型。
func keyShapeSkip(s string) string {
	t := strings.TrimSpace(s)
	if t == "" {
		return "empty"
	}
	// 探针语境的模板前缀（请在/请把/请按/你是/## ）在判别片段里是正常人话，
	// 只保留 Task:/task: 这类强模板头。
	if r := ProbeSkipReason(t); r != "" {
		if r != SkipTaskTemplate || hasAnyPrefix(t, []string{"Task:", "task:"}) {
			return r
		}
	}
	// ① 工具输出行：'Error: Failed to load ex'、'✓ 全部依赖就绪' 等
	if hasAnyPrefix(t, []string{"✓", "✗", "✔", "✖"}) {
		return "tool_output"
	}
	if !hasCJK(t) && hasAnyPrefix(t, []string{"Error:", "error:", "panic:", "Traceback", "exit code", "warning:"}) {
		return "tool_output"
	}
	// ② 代码围栏/代码为主的花括号载荷/markdown 标题段：结构上是粘贴或文档残段，不是人的话。
	// 含行内代码或括号的中文提问（“用 `mnemo inject` 怎么用”）要保留：只在 CJK 占比很低时判代码。
	if strings.HasPrefix(t, "```") || strings.Contains(t, " ## ") {
		return "code_dump"
	}
	if (strings.Contains(t, "`") || strings.ContainsAny(t, "{}")) && cjkRatio(t) < 0.15 {
		return "code_dump"
	}
	// ③ 路径：开头就是路径（'/Users/…/.zprofi'）或文中路径但几乎没有 CJK（'读 ~/notes/…'）。
	// “把 ~/.pi/wf 的 TODO 迁走”这种含路径的正常中文提问要保留。
	if hasAnyPrefix(t, []string{"/Users/", "/home/", "/tmp/", "/opt/", "./", "../"}) {
		return "path"
	}
	homePath := strings.Contains(t, "~/Documents/") || strings.Contains(t, "~/.pi/") || strings.Contains(t, "/Users/")
	if homePath && cjkRatio(t) < 0.2 {
		return "path"
	}
	// ④ 上一轮操作自述：'用 write 工具把 …'、'用 subagent 工具…'
	if strings.HasPrefix(t, "用 ") && strings.Contains(t, "工具") {
		return "tool_instruction"
	}
	return ""
}

// idLike 看起来是 id / 数字 / 纯 ASCII 短串（这些做匹配会误命中，且没有判别力）。
func idLike(s string) bool {
	digit, alpha := 0, 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digit++
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '-', r == '_':
			alpha++
		}
	}
	total := utf8.RuneCountInString(s)
	return alpha+digit == total && (digit > 0 || total <= 8)
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// InjectMarkPrefix 判别片段的前缀（注入块末尾 `#m:<会话短id>:<seq>`）。
const InjectMarkPrefix = "#m:"

// injectLogIdxOnce 每个库路径只尝试补一次 inject_log(session_id) 索引。
//
// 键用库路径而不是 *DB 指针：指针做键会把句柄钉死在 map 里（永不删除 → 句柄泄漏），
// 且句柄关掉后地址被新库复用时会误判"已补过"从而漏建索引。路径键条目数 = 库文件数，天然有界。
var injectLogIdxOnce sync.Map // 库路径 -> struct{}

// ensureInjectLogSessionIndex 给 inject_log(session_id) 补幂等索引。
//
// 为什么要补：InjectSeqFor 每轮注入都按 session 计数，COUNT(*) 会全表扫 inject_log。
// schema.sql 已写同名索引（新库直接有），但存量 v26 库不会再跑 repairSchemaRaw，所以写句柄在时
// 补一条 CREATE INDEX IF NOT EXISTS 兑底（新库/已补过 → no-op）；只读句柄（OpenRead）补不了，
// 按原查询走。失败不致命：seq 只服务可读性，不能把注入搞挂。
func (d *DB) ensureInjectLogSessionIndex() {
	if d.w == nil {
		return
	}
	if _, loaded := injectLogIdxOnce.Load(d.path); loaded {
		return
	}
	// 先 Exec 成功再记「已补」：失败不缓存，下次调用还能重试（之前 LoadOrStore 在前
	// 且吞错，一次失败就永久跳过补索引）。并发重复 Exec 也是 IF NOT EXISTS 幂等的。
	if _, err := d.w.Exec(`CREATE INDEX IF NOT EXISTS ix_inject_log_session ON inject_log(session_id)`); err != nil {
		return
	}
	injectLogIdxOnce.Store(d.path, struct{}{})
}

// InjectSeqFor 该会话已记账的注入次数 + 1（`#m:<sid>:<seq>` 里的 seq）。
//
// 口径：inject_log 按 session 计数，**不新列**（v26 定案）—— seq 只服务"这次注入在这个
// 会话里是第几次"的可读性，不参与任何统计。读库失败退 1（不能让记账把注入本身搞挂）。
// 查询条件必须可走索引（`session_id = ?1`，不再用 COALESCE(session_id,”) 包住列，
// 否则即使有索引也用不上）。
func (d *DB) InjectSeqFor(sessionID string) int {
	d.ensureInjectLogSessionIndex()
	q := `SELECT COUNT(*) FROM inject_log WHERE session_id = ?1`
	if sessionID == "" {
		// 与旧口径等价：空会话 id 也计入 session_id 为 NULL 的行。
		q = `SELECT COUNT(*) FROM inject_log WHERE session_id IS NULL OR session_id = ''`
	}
	var n int
	if err := d.R().QueryRow(q, sessionID).Scan(&n); err != nil {
		return 1
	}
	return n + 1
}

// adoptItems 解析 inject_log.items_json。新格式 {"sids":[…],"keys":[…]}，
// 老格式是纯数组（只有 sids）—— 两种都要读得动（老行不能因为格式变了就统计不了）。
func adoptItems(raw string) (sids, keys []string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if strings.HasPrefix(raw, "[") {
		_ = json.Unmarshal([]byte(raw), &sids)
		return sids, nil
	}
	var obj struct {
		Sids []string `json:"sids"`
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return nil, nil
	}
	return obj.Sids, obj.Keys
}

// AdoptRow 一次注入的采纳判定。
type AdoptRow struct {
	TS          int64    `json:"ts"`
	Session     string   `json:"session"`
	Q           string   `json:"q"`
	Sids        []string `json:"sids"`
	Keys        []string `json:"keys"`
	LaterEvents int      `json:"later_events"` // 注入后该会话新增的 assistant 事件数
	MatchedKeys int      `json:"matched_keys"`
	Adopted     bool     `json:"adopted"`
}

// AdoptStats 采纳率汇总。
type AdoptStats struct {
	Since       int64 `json:"since"`
	Injects     int   `json:"injects"`      // 窗口内的注入次数
	WithSession int   `json:"with_session"` // 其中带会话归属的（老记录没有）
	WithKeys    int   `json:"with_keys"`    // 其中带判别片段的
	// NotIndexed 注入后该会话在 events 里根本不存在
	// （wf 子会话就是这种：transcript 落在 ~/.pi/agent/local/wf/sessions/，
	//  不是登记给索引器的源根）→ 结构上不可能判定，单列一档、不进分母。
	NotIndexed int               `json:"not_indexed"`
	NoLater    int               `json:"no_later"` // 注入后该会话没有任何新 assistant 事件（结构上不可能被用）
	Adopted    int               `json:"adopted"`
	ByKind     map[string][2]int `json:"by_kind"` // 笔记/会话 → [采纳, 总数]
	Rows       []AdoptRow        `json:"rows,omitempty"`
}

// NotIndexedSessions 窗口内被注入过、但库里**一条事件都没有**的会话 id（adopt 的第三级掉量）。
//
// 为什么单独拉出来：`--reindex` 要先知道该去补采谁；而阶段 3 的量化脚本也要用它区分
// "transcript 还在（可回收）"与"transcript 已被清理（结构上判不了）"。
func (d *DB) NotIndexedSessions(since int64, hook string) ([]string, error) {
	rows, err := d.R().Query(`SELECT DISTINCT i.session_id FROM inject_log i
		WHERE i.ts >= ?1 AND COALESCE(i.session_id,'') <> ''
		AND (?2 = '' OR COALESCE(i.hook,'') = ?2)
		AND NOT EXISTS (SELECT 1 FROM events e
			WHERE e.session_id = i.session_id OR (e.session_id >= i.session_id || '-' AND e.session_id < i.session_id || '.'))`,
		since, hook)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return out, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AdoptStatsOf 统计窗口内的注入采纳率。minAgeMS 用来跳过太快的新注入
// （同一轮的 assistant 回复要一会儿才落盘，刚注入的行判"没采纳"是噪声）。
// hook 非空时只统计该注入时机的行（session_start / per_turn / …）：两种时机的"该不该被用"
// 完全不是一回事，混在一起算采纳率会得出没有行动含义的数。
func (d *DB) AdoptStatsOf(since, minAgeMS int64, detail int, hook string) (AdoptStats, error) {
	cut := NowMS() - minAgeMS
	st, rows, err := d.adoptEval(since, cut, hook, false)
	if err != nil {
		return st, err
	}
	if detail > 0 {
		if len(rows) > detail {
			rows = rows[:detail]
		}
		st.Rows = rows
	}
	return st, nil
}

// adoptEval 采纳判定的唯一实现（AdoptStatsOf 与 note_usage 派生共用，不写第二份）。
//
// 返回全部进入判定阶段的行（带 Sids/Adopted）：AdoptStatsOf 只截前 detail 条展示，
// rebuildNoteUsage 用它把 per-note 采纳次数落表。
func (d *DB) adoptEval(since, cut int64, hook string, notesOnly bool) (AdoptStats, []AdoptRow, error) {
	st := AdoptStats{Since: since, ByKind: map[string][2]int{}}
	// q 在 query_log 里（inject_log 没有这一列）：同一次注入两表各一行、ts 相同，按 ts 关联。
	// 关联不上也没关系（老行 / 手工插入），q 只用于明细展示。
	rows, err := d.R().Query(`SELECT i.ts, COALESCE(i.session_id,''), COALESCE(q2.q,''), COALESCE(i.items_json,'')
		FROM inject_log i LEFT JOIN query_log q2 ON q2.ts = i.ts AND q2.mode = 'inject'
		WHERE i.ts >= ?1 AND i.ts <= ?2 AND (?3 = '' OR COALESCE(i.hook,'') = ?3)
		ORDER BY i.ts DESC`, since, cut, hook)
	if err != nil {
		return st, nil, err
	}
	type rec struct {
		ts      int64
		session string
		q       string
		sids    []string
		keys    []string
	}
	var recs []rec
	for rows.Next() {
		var r rec
		var items string
		if err := rows.Scan(&r.ts, &r.session, &r.q, &items); err != nil {
			rows.Close()
			return st, nil, err
		}
		r.sids, r.keys = adoptItems(items)
		if notesOnly {
			hasNote := false
			for _, s := range r.sids {
				if strings.HasPrefix(s, "note:") {
					hasNote = true
					break
				}
			}
			if !hasNote {
				continue
			}
		}
		recs = append(recs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, nil, err
	}

	var out []AdoptRow
	for _, r := range recs {
		st.Injects++
		if r.session == "" {
			continue // 老记录没有会话归属，无法判定
		}
		st.WithSession++
		// 索引覆盖检查：events 里连一条这个会话都没有 ⇒ 这个库从没索引过它。
		// 2026-12-06 实测：近 14 天 37 次带会话注入里 **27 次（73%）** 是这种，
		// 以前它们全被判成 NoLater，于是 D1 读起来像“注入了没人用”，其实是“没索引”。
		var indexed bool
		if err := d.R().QueryRow(`SELECT EXISTS(SELECT 1 FROM events
			WHERE session_id = ?1 OR (session_id >= ?1 || '-' AND session_id < ?1 || '.'))`, r.session).Scan(&indexed); err != nil {
			return st, nil, err
		}
		if !indexed {
			st.NotIndexed++
			continue
		}
		if len(r.keys) == 0 {
			continue
		}
		st.WithKeys++
		kind := "session"
		for _, s := range r.sids {
			if strings.HasPrefix(s, "note:") {
				kind = "note"
				break
			}
		}
		// 注入后该会话的 assistant 事件（只读文本，不上模型）。
		// 会话 id 兼容短 id：`mnemo inject --session 01a00005` 这种前缀也能对上完整 uuid
		// （pi 扩展传的是完整 id；手动调用时人只会敲前 8 位）。
		evs, err := d.R().Query(`SELECT text_norm FROM events
			WHERE (session_id = ?1 OR (session_id >= ?1 || '-' AND session_id < ?1 || '.')) AND ts > ?2 AND role='assistant'
			ORDER BY ts LIMIT 200`, r.session, r.ts)
		if err != nil {
			return st, nil, err
		}
		var later []string
		for evs.Next() {
			var t string
			if err := evs.Scan(&t); err != nil {
				evs.Close()
				return st, nil, err
			}
			later = append(later, t)
		}
		evs.Close()
		if err := evs.Err(); err != nil {
			return st, nil, err
		}
		row := AdoptRow{TS: r.ts, Session: r.session, Q: r.q, Sids: r.sids, Keys: r.keys, LaterEvents: len(later)}
		if len(later) == 0 {
			st.NoLater++
		} else {
			blob := strings.Join(later, "\n")
			for _, k := range r.keys {
				if strings.Contains(blob, Normalize(k)) {
					row.MatchedKeys++
				}
			}
			row.Adopted = row.MatchedKeys > 0
			if row.Adopted {
				st.Adopted++
			}
			c := st.ByKind[kind]
			if row.Adopted {
				c[0]++
			}
			c[1]++
			st.ByKind[kind] = c
		}
		out = append(out, row)
	}
	return st, out, nil
}

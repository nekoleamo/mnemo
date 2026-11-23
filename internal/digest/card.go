package digest

import (
	"database/sql"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// BuildCard 零模型给一个会话建卡（不写库：调用方决定何时落）。
//
// 卡片内容来自三个"本来就在 events 里"的列，不算新索引、不调模型：
//
//	title     首轮 user 意图（sessions.title 已有）
//	digest    结论 / 文件 / 命令的紧凑骨架（与 Outline 同一套 SQL，但按行分开存）
//	keywords  标题切片 + 文件基名 + 命令首 token（给 FTS 补词面）
//
// 为什么不用 Outline 直接当 text：Outline 里塞了"问过/结论/文件/命令"的标签与分隔符，
// 作为人看的摘要很好，但会让 FTS 的 bm25 把标签词当正文权重。卡把结构拆成字段，
// text 由建卡侧拼（title 在前、digest 次之、keywords 兜底）。
func BuildCard(db *store.DB, sid string) (store.Card, error) {
	in, err := db.SessionCardInputOf(sid)
	if err != nil {
		return store.Card{}, err
	}
	n, last, err := db.EventStatsOf(sid)
	if err != nil {
		return store.Card{}, err
	}

	// 结论句：从末尾几条回复里挑（带结论标记、能装进 120 rune 注入窗口的句子优先）；
	// 一句都不像结论时回退到旧口径（末尾两条回复的首行）。见 conclusion.go 的包内说明。
	decisions := conclusions(db, sid, in.Title)
	if len(decisions) == 0 {
		decisions = firstLines(textCol(db, `SELECT CAST(substr(CAST(text AS BLOB),1,400) AS TEXT) FROM events
			WHERE session_id = ?1 AND role = 'assistant' AND kind = 'turn'
			ORDER BY turn_idx DESC LIMIT 2`, sid), 2, 240)
	}
	files := baseNames(textCol(db, `SELECT DISTINCT path FROM events
		WHERE session_id = ?1 AND path IS NOT NULL AND path <> '' LIMIT 24`, sid), 6)
	cmds := firstLines(textCol(db, `SELECT CAST(substr(CAST(text AS BLOB),1,200) AS TEXT) FROM events
		WHERE session_id = ?1 AND tool_name IN ('bash','powershell') AND kind = 'tool_call'
		ORDER BY turn_idx LIMIT 20`, sid), 4, 80)

	var d strings.Builder
	addLine := func(label, sep string, vals []string) {
		if len(vals) == 0 {
			return
		}
		if d.Len() > 0 {
			d.WriteString(" / ")
		}
		d.WriteString(label)
		d.WriteString(strings.Join(vals, sep))
	}
	// 标签跟着**会话语言**走（§64）：英文会话的卡片摘要不该是中文字段名 + 英文正文
	// （注入给一个英文 speaking 的 agent 时，读起来像拼接）。
	// 判定用"标题 + 结论正文"的字母占比，与查询侧同一个函数（`store.IsEnglishQuery`），
	// 保证"英文会话的卡"和"英文查询"不会各判各的。
	label := [3]string{"结论:", "文件:", "命令:"}
	if store.IsEnglishQuery(in.Title + " " + strings.Join(decisions, " ")) {
		label = [3]string{"Conclusion:", "Files:", "Cmd:"}
	}
	addLine(label[0], " ; ", decisions)
	addLine(label[1], " ", files)
	addLine(label[2], " ; ", cmds)

	kw := keywords(in.Title, files, cmds)
	card := store.Card{
		SessionID: sid,
		Project:   in.Project,
		Title:     strings.TrimSpace(in.Title),
		Digest:    strings.TrimSpace(d.String()),
		Keywords:  kw,
		EventsN:   n,
		LastEvent: last,
		TS:        in.StartedAt,
	}
	card.Text = store.CardText(card.Title, card.Digest, card.Keywords)
	return card, nil
}

// BuildCards 批量建卡（limit 0 = 全部需要建的）。返回建了几张。
//
// 只在维护 / 显式命令里跑：它要为每个会话跑 4 条 SQL，482 个会话约 1~2 s。
func BuildCards(db *store.DB, limit int) (int, error) {
	sids, err := db.CardsNeedingBuild(limit)
	if err != nil {
		return 0, err
	}
	built := 0
	for _, sid := range sids {
		c, err := BuildCard(db, sid)
		if err != nil {
			if err == sql.ErrNoRows {
				continue // 会话被忘了（软删/硬删）
			}
			return built, err
		}
		if _, err := db.UpsertCard(c); err != nil {
			return built, err
		}
		built++
	}
	return built, nil
}

// firstLines 每条压成一行、按字符上限截断、去重，最多 cap 条。
func firstLines(vals []string, cap, perRunes int) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, v := range vals {
		v = oneLine(v)
		if v == "" {
			continue
		}
		if len([]rune(v)) > perRunes {
			v = store.TruncateUTF8(v, perRunes)
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
		if len(out) >= cap {
			break
		}
	}
	return out
}

// baseNames 路径 → 基名（只留文件名：卡是摘要，长路径会把字节预算吃光）。
func baseNames(paths []string, cap int) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if i := strings.LastIndexAny(p, `/\`); i >= 0 && i+1 < len(p) {
			p = p[i+1:]
		}
		if len([]rune(p)) > 48 {
			p = store.TruncateUTF8(p, 48)
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
		if len(out) >= cap {
			break
		}
	}
	return out
}

// keywords 关键词：标题切片 + 文件基名去扩展名 + 命令首 token。
//
// 为什么不全用标题：标题常是"继续开发"这类空话，文件基名（schema、sandbox）与
// 命令（go、pnpm、docker）反而是这个词能不能被召回到的关键词面。
func keywords(title string, files, cmds []string) string {
	seen := map[string]struct{}{}
	var out []string
	push := func(w string) {
		w = strings.TrimSpace(w)
		if len([]rune(w)) < 3 {
			return
		}
		if _, dup := seen[w]; dup {
			return
		}
		seen[w] = struct{}{}
		out = append(out, w)
		if len(out) >= 24 {
			return
		}
	}
	// 标题按标点/空白切（保留像路径/标识符的长串）
	for _, t := range strings.FieldsFunc(title, func(r rune) bool {
		return strings.ContainsRune(" \t,，。；;：:、!！?？()（）[]【】\"'`|", r)
	}) {
		push(t)
	}
	for _, f := range files {
		if i := strings.LastIndexByte(f, '.'); i > 0 && len(f)-i <= 8 {
			f = f[:i]
		}
		push(f)
	}
	for _, c := range cmds {
		fields := strings.Fields(c)
		if len(fields) == 0 {
			continue
		}
		push(fields[0])
		if len(fields) > 1 {
			push(fields[1])
		}
	}
	return strings.Join(out, " ")
}

// oneLine 压成一行（内部函数，卡片摘要用）。
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

package store

// Doc2Query 的"该补哪些会话"—— 一份条件，两个调用方（`synth export` 与 doctor）。
//
// 为什么单独抽出来：2026-11-25 之前 `synth export` 的 NOT EXISTS 没有按 source 过滤，
// 于是"只被 rules 模板问覆盖过"的会话永远不会进 doc2query 队列。实测后果是
// 规则合成问覆盖 461 个会话、doc2query 只有 377 —— 差的 84 个不是"还没排上"，
// 而是**永远排不上**。doc2query 是 base 档唯一的复述类通道，这个洞直接卡住 base 的天花板。
//
// 现在条件只有一处：doctor 用 Count 报"待补 N"，`synth export` 用 List 取画像。
// 两边数字对不上就等于又埋了一个"文档说有、实际没有"。

// synthCandidateWhere 候选条件（不含 LIMIT）。
//
//	① 标题够长或事件够多：标题很短（"继续开发"）时只要会话本身有实质内容就算数
//	② 至少 3 条事件：空会话/子代理 transcript 生成了也是噪声
//	③ 还没被 doc2query 覆盖过：**只按 source 过滤**，模板问不算（它们 w=0.2，是另一条通道）
//	④ 没被忘掉：软删（deleted_at）的会话不该再进离线生成队列
const synthCandidateWhere = `
	FROM sessions s
	WHERE s.deleted_at IS NULL
	  AND (length(COALESCE(s.title,'')) >= 8
	       OR (SELECT COUNT(*) FROM events e2 WHERE e2.session_id = s.id) >= 20)
	  AND (SELECT COUNT(*) FROM events e WHERE e.session_id = s.id) >= 3
	  AND NOT EXISTS (
	        SELECT 1 FROM session_queries q
	        WHERE q.session_id = s.id AND q.source = 'doc2query')`

// SynthCandidate 一个待生成画像的会话。
type SynthCandidate struct {
	ID      string
	Title   string
	Project string
}

// Doc2QueryBacklog 还能补 doc2query 的会话数（doctor 用它把"缺的能补"变成可执行数字）。
func (d *DB) Doc2QueryBacklog() (int, error) {
	var n int
	err := d.R().QueryRow(`SELECT COUNT(*) ` + synthCandidateWhere).Scan(&n)
	return n, err
}

// Doc2QueryCandidates 取待补会话的画像源（按最近会话优先，limit<=0 表示不限）。
func (d *DB) Doc2QueryCandidates(limit int) ([]SynthCandidate, error) {
	if limit <= 0 {
		limit = 100000
	}
	rows, err := d.R().Query(`SELECT s.id, COALESCE(s.title,''), COALESCE(s.project,'') `+
		synthCandidateWhere+` ORDER BY s.started_at DESC LIMIT ?1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SynthCandidate
	for rows.Next() {
		var c SynthCandidate
		if err := rows.Scan(&c.ID, &c.Title, &c.Project); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// EnglishSessions 英文会话集合（判定只看 cards.text 的 ASCII 字母占比）。
//
// 与 EnglishCoverage 同一份口径：doctor 报的"覆盖 322/384"与 `synth export --lang en`
// 的候选分母必须是同一个数，否则又是"报告 384、实际导不出"那种分裂。
func (d *DB) EnglishSessions() (map[string]bool, error) {
	rows, err := d.R().Query(`SELECT c.session_id, c.text FROM cards c`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	en := map[string]bool{}
	for rows.Next() {
		var sid, text string
		if err := rows.Scan(&sid, &text); err != nil {
			return nil, err
		}
		if asciiLetterRatio(text) > 0.6 {
			en[sid] = true
		}
	}
	return en, rows.Err()
}

// enSynthCandidateWhere 英文关键词的候选条件（比中文那套只差 source 与语言门）。
//
// source 换成 doc2query-en：两条通道互不吹销 —— 已有中文 doc2query 不影响
// 它还需要英文关键词，反之亦然。语言门（英文会话）在 Go 里过，因为 SQL 算不了字母占比。
const enSynthCandidateWhere = `
	FROM sessions s
	WHERE s.deleted_at IS NULL
	  AND (SELECT COUNT(*) FROM events e WHERE e.session_id = s.id) >= 3
	  AND NOT EXISTS (
	        SELECT 1 FROM session_queries q
	        WHERE q.session_id = s.id AND q.source = 'doc2query-en')`

// EnSynthBacklog 还能补英文关键词的英文会话数（doctor / maintain 用它报缺口）。
func (d *DB) EnSynthBacklog() (int, error) {
	cands, err := d.EnSynthCandidates(0)
	if err != nil {
		return 0, err
	}
	return len(cands), nil
}

// EnSynthCandidates 取待补英文关键词的会话（只挑英文会话，按最近优先）。
func (d *DB) EnSynthCandidates(limit int) ([]SynthCandidate, error) {
	en, err := d.EnglishSessions()
	if err != nil {
		return nil, err
	}
	if len(en) == 0 {
		return nil, nil
	}
	rows, err := d.R().Query(`SELECT s.id, COALESCE(s.title,''), COALESCE(s.project,'') ` +
		enSynthCandidateWhere + ` ORDER BY s.started_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SynthCandidate
	for rows.Next() {
		var c SynthCandidate
		if err := rows.Scan(&c.ID, &c.Title, &c.Project); err != nil {
			return nil, err
		}
		if !en[c.ID] {
			continue
		}
		out = append(out, c)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// EnglishCoverage 英文合成问的覆盖：英文会话里有多少已经有英文提问。
//
// 为什么需要这条（§62）：英文记忆的 base 档召回是 7/14/20（hit@1 12%），而 pro 档
// 42/50/52（70%）—— 差的那 30 条全靠向量路。原因是**合成问全是中文**：
// `synth rules` 的模板是中文、doc2query 的 prompt 也是中文，于是英文查询在 base 档
// 没有任何"预先写好的说法"可匹配。这条数字让这个缺口从"感觉"变成"可执行"。
//
// 语言判定用两条便宜的代理（都在几百~几千行上算，不扫 events）：
//   - 会话：cards.text（486 行）的 ASCII 字母占比 > 0.6；
//   - 提问：session_queries.q 的 ASCII 字母占比 > 0.6。
func (d *DB) EnglishCoverage() (enSessions, covered, enQueries int, err error) {
	en, err := d.EnglishSessions()
	if err != nil {
		return 0, 0, 0, err
	}
	if len(en) == 0 {
		return 0, 0, 0, nil
	}
	qrows, err := d.R().Query(`SELECT session_id, q FROM session_queries`)
	if err != nil {
		return 0, 0, 0, err
	}
	defer qrows.Close()
	got := map[string]bool{}
	for qrows.Next() {
		var sid, q string
		if err := qrows.Scan(&sid, &q); err != nil {
			return 0, 0, 0, err
		}
		if asciiLetterRatio(q) > 0.6 && en[sid] {
			got[sid] = true
			enQueries++
		}
	}
	return len(en), len(got), enQueries, qrows.Err()
}

// asciiLetterRatio 英文字母占"字母总数"的比例（汉字不算字母，所以中文句子会得到 0）。
func asciiLetterRatio(s string) float64 {
	var ascii, cjk int
	for _, r := range s {
		switch {
		case r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'):
			ascii++
		case r >= 0x4e00 && r <= 0x9fff:
			cjk++
		}
	}
	if ascii+cjk == 0 {
		return 0
	}
	return float64(ascii) / float64(ascii+cjk)
}

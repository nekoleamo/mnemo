package store

import (
	"math"
	"sort"
	"strings"
)

// 笔记之间的边，以及"这条笔记有多重要"。
//
// 两件配套的小事（2026-11-28，设计说明见 docs/设计取舍.md）：
//   - 链接化：每条记忆不是孤立的，而是有链接的。mnemo 的 notes 一直是
//     "一堆结论"，谁跟谁相关只能靠检索时现算；
//   - importance：注入只看命中强度，没有"这条有多重要"的维度。
//
// 两条都只用**零模型**规则先落地（base 档红线），并且默认不改变召回排序：
// 边先存在，importance 只做同分 tie-break。要不要进排名，得拿全量评测集量。

// NoteLink 一条边（src → dst）。
//
// kind: supersedes | contradicts | depends_on | derived_from | related | duplicates | compatible
// origin: declared（写时声明）| judged（模型事后判）| lexical（零模型现算）
// —— v15 起三种来路共享一张表，靠这两列分辨；判定/重建**只能动自己的那一类**。
type NoteLink struct {
	Src      int64   `json:"src"`
	Dst      int64   `json:"dst"`
	Kind     string  `json:"kind"`
	Weight   float64 `json:"weight"`
	Origin   string  `json:"origin"`
	Evidence string  `json:"evidence,omitempty"`
	Why      string  `json:"why,omitempty"`
	Stale    bool    `json:"stale,omitempty"`
	BuiltAt  int64   `json:"built_at"`
}

// 建边时参与比较的笔记：非 rejected、非空文本。
type linkCandidate struct {
	id      int64
	project string
	kind    string
	grams   map[string]bool
	weight  float64 // importance，用来决定谁指向谁（重要的当 dst）
}

// BuildNoteLinks 零模型建边：同项目（或全局 '*'）内按 bigram Jaccard 取每条笔记的 topK。
//
// 为什么要限"同项目或全局"：跨项目的笔记本来就不该互相解释（"用哪套测试框架"在别的项目里是另一件事）。
// 双向各存一条：查"跟这条相关的是什么"时不用 OR。
//
// 返回 (边数, 参与笔记数)。
func (d *DB) BuildNoteLinks(minWeight float64, topK int) (int, int, error) {
	if d.w == nil {
		return 0, 0, ErrReadOnly
	}
	if topK <= 0 {
		topK = 5
	}
	if minWeight <= 0 {
		minWeight = 0.12
	}
	rows, err := d.R().Query(`SELECT id, project, kind, text FROM notes
		WHERE state != 'rejected' AND length(trim(text)) > 0`)
	if err != nil {
		return 0, 0, err
	}
	var cands []linkCandidate
	for rows.Next() {
		var c linkCandidate
		var text string
		if err := rows.Scan(&c.id, &c.project, &c.kind, &text); err != nil {
			rows.Close()
			return 0, 0, err
		}
		c.grams = gramSet(Bigrams(Normalize(text)))
		c.weight = NoteImportance(kindBaseWeight(c.kind), false)
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if len(cands) < 2 {
		return 0, len(cands), nil
	}

	now := NowMS()
	type pair struct {
		src, dst int64
		kind     string
		w        float64
	}
	var pairs []pair
	for i := range cands {
		type scored struct {
			idx int
			w   float64
		}
		var near []scored
		for j := range cands {
			if i == j || !sameScope(cands[i].project, cands[j].project) {
				continue
			}
			w := jaccard(cands[i].grams, cands[j].grams)
			if cands[i].kind == cands[j].kind {
				w += 0.05
			}
			if w > 1 {
				w = 1
			}
			if w >= minWeight {
				near = append(near, scored{idx: j, w: w})
			}
		}
		sort.Slice(near, func(a, b int) bool { return near[a].w > near[b].w })
		if len(near) > topK {
			near = near[:topK]
		}
		for _, n := range near {
			k := "related"
			if n.w >= 0.85 {
				k = "duplicates" // 几乎同一句话：交给 `mnemo note dedupe` 处理
			}
			pairs = append(pairs, pair{src: cands[i].id, dst: cands[n.idx].id, kind: k, w: n.w})
		}
	}

	tx, err := d.w.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	// 只删**零模型算出来的**边（related/duplicates）—— contradict 与 compatible 是模型判的结论，
	// 重建一次就清掉等于每轮 maintain 都要重花一遍钱（2026-11-28 实跑踩到：25 条 compatible 一次 --build 全没了）。
	// v15 起还要避开 `origin='declared'`：写时声明的关系是人的判断，重建一次就没了等于
	// "记下来的东西会自己消失"，这比多花一遍钱严重得多。
	if _, err := tx.Exec(`DELETE FROM note_links WHERE kind IN ('related','duplicates') AND origin = 'lexical'`); err != nil {
		return 0, 0, err
	}
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO note_links(src, dst, kind, weight, built_at, origin)
		VALUES(?1,?2,?3,?4,?5,'lexical')`)
	if err != nil {
		return 0, 0, err
	}
	defer stmt.Close()
	for _, p := range pairs {
		// declared 优先：同一对同一 kind 已经有声明边时，别用相似度把它盖掉
		// （权重会从 1.0 降到 bigram 系数，`note rels` 里那条证据也跟着被清空）。
		var declared int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM note_links WHERE src = ?1 AND dst = ?2 AND origin = 'declared'`,
			p.src, p.dst).Scan(&declared); err != nil {
			return 0, 0, err
		}
		if declared > 0 {
			continue
		}
		if _, err := stmt.Exec(p.src, p.dst, p.kind, math.Round(p.w*1000)/1000, now); err != nil {
			return 0, 0, err
		}
	}
	// 顺手把 importance 写回（规则算，零模型）：只在建边这一轮算，避免每次注入都算一遍
	for _, c := range cands {
		if _, err := tx.Exec(`UPDATE notes SET importance = ?1 WHERE id = ?2`, c.weight, c.id); err != nil {
			return 0, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return len(pairs), len(cands), nil
}

// ListNoteLinks 跟一条笔记相关的其它笔记（按权重降序）。
func (d *DB) ListNoteLinks(noteID int64, limit int) ([]NoteLink, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.R().Query(`SELECT src, dst, kind, weight, origin, evidence, why, stale, built_at FROM note_links
		WHERE src = ?1 ORDER BY stale, weight DESC, dst LIMIT ?2`, noteID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NoteLink
	for rows.Next() {
		var l NoteLink
		var stale int
		if err := rows.Scan(&l.Src, &l.Dst, &l.Kind, &l.Weight, &l.Origin, &l.Evidence, &l.Why, &stale, &l.BuiltAt); err != nil {
			return nil, err
		}
		l.Stale = stale == 1
		out = append(out, l)
	}
	return out, rows.Err()
}

// DuplicateNotes 近似重复的笔记对（不写库，report 用）。
//
// 「睡眠期整理」的安全形态：先把候选找出来给人看，`--apply` 才动状态。
// 直接合并是危险的 —— 两条"看起来一样"的结论经常差一个前提条件。
func (d *DB) DuplicateNotes(threshold float64) ([]NoteLink, error) {
	if threshold <= 0 {
		threshold = 0.85
	}
	rows, err := d.R().Query(`SELECT src, dst, weight FROM note_links
		WHERE kind = 'duplicates' AND weight >= ?1 ORDER BY weight DESC`, threshold)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NoteLink
	for rows.Next() {
		var l NoteLink
		if err := rows.Scan(&l.Src, &l.Dst, &l.Weight); err != nil {
			return nil, err
		}
		l.Kind = "duplicates"
		l.Origin = "lexical"
		out = append(out, l)
	}
	return out, rows.Err()
}

// NoteImportance 规则的 importance：kind 基础分 + 人工编辑加成，夹到 0~1。
//
// 为什么不交给模型打分：这条路径要在 base 档跑（零模型），而且它只做同分 tie-break，
// 花了钱也换不来排序变化。
func NoteImportance(base float64, pinned bool) float64 {
	if pinned {
		base += 0.15
	}
	return math.Min(1, math.Round(base*100)/100)
}

func kindBaseWeight(kind string) float64 {
	switch kind {
	case "decision":
		return 0.85
	case "gotcha":
		return 0.8
	case "convention":
		return 0.75
	case "fact":
		return 0.65
	case "todo":
		return 0.5
	default: // auto 等
		return 0.45
	}
}

func sameScope(a, b string) bool {
	if a == b {
		return true
	}
	return a == "*" || b == "*"
}

// gramSet 把 Bigrams 的空格分隔串转成集合（bigram 天然有重复，去重后 Jaccard 才有意义）。
func gramSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, g := range strings.Fields(s) {
		out[g] = true
	}
	return out
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, big := a, b
	if len(small) > len(big) {
		small, big = big, small
	}
	inter := 0
	for g := range small {
		if big[g] {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// NoteNeighborSessions 引用链 1-hop 的落点：种子会话 → 它们的笔记 → note_links 邻居 →
// 拥有邻居笔记的会话。返回 map[会话]最高边权（0~1），不含种子自己。
//
// 为什么一条 SQL 做完：召回主链路 p95 预算按毫秒算，种子最多 8 个会话却可能有十几条笔记，
// "查笔记 → 查边 → 查会话"三步就是三次往返，还要在 Go 侧拼参数。
// 双向取边（src 侧 ∪ dst 侧）是因为 BuildNoteLinks 只保头 K 条，i→j 不一定有 j→i。
//
// 只认 accepted/provisional 且未被取代的笔记：rejected/superseded 的是"已经作废的结论"，
// 拿它去传染会话等于把过期知识带回前排。
func (d *DB) NoteNeighborSessions(seeds []string, limit int) (map[string]float64, error) {
	out := map[string]float64{}
	if len(seeds) == 0 {
		return out, nil
	}
	if limit <= 0 {
		limit = 50
	}
	ph := strings.Repeat("?,", len(seeds))
	ph = ph[:len(ph)-1]
	args := make([]any, 0, len(seeds)*2)
	for _, s := range seeds {
		args = append(args, s)
	}
	for _, s := range seeds {
		args = append(args, s)
	}
	args = append(args, limit)
	q := `WITH seed_notes AS (
		SELECT n.id, n.source_session FROM notes n
		WHERE n.source_session IN (` + ph + `)
		  AND n.state IN ('accepted','provisional') AND n.superseded_by IS NULL
	), edges AS (
		SELECT nl.dst AS other, nl.weight AS w FROM seed_notes sn JOIN note_links nl ON nl.src = sn.id
		WHERE COALESCE(nl.stale,0) = 0
		UNION ALL
		SELECT nl.src AS other, nl.weight AS w FROM seed_notes sn JOIN note_links nl ON nl.dst = sn.id
		WHERE COALESCE(nl.stale,0) = 0
	)
	SELECT n.source_session, MAX(e.w) AS w
	FROM edges e JOIN notes n ON n.id = e.other
	WHERE COALESCE(n.source_session,'') <> ''
	  AND n.source_session NOT IN (` + ph + `)
	  AND n.state IN ('accepted','provisional') AND n.superseded_by IS NULL
	GROUP BY n.source_session
	ORDER BY w DESC
	LIMIT ?`
	rows, err := d.R().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		var w float64
		if err := rows.Scan(&sid, &w); err != nil {
			return nil, err
		}
		out[sid] = w
	}
	return out, rows.Err()
}

// NoteJudgePair 一对等着判"是否结论相反"的笔记（离线的 contradicts 判定用）。
type NoteJudgePair struct {
	Src     int64   `json:"src"`
	Dst     int64   `json:"dst"`
	A       string  `json:"a"` // src 正文
	B       string  `json:"b"` // dst 正文
	Project string  `json:"project,omitempty"`
	Weight  float64 `json:"weight"` // 零模型的 bigram 相似度（只用于排序：像的才值得判）
	AKind   string  `json:"a_kind,omitempty"`
	BKind   string  `json:"b_kind,omitempty"`
}

// NoteJudgePairs 取还没判过"是否相反"的近邻对（按相似度降序，最多 limit 条）。
//
// 只在**已有 related 边**里挑：矛盾几乎总发生在"讲同一件事"的两条笔记之间，
// 全库两两判是 O(n²) 次模型调用，且绝大多数是"完全无关"（判了也没信息）。
//
// 已判过的不再重复问：判"不矛盾"的写 kind='compatible' 当标记（见 MarkNoteCompatible）。
// 标记会被 `note links --build` 重建时清掉（它只保留 contradicts）——
// 这是有意的：边重建后近邻关系可能变了，值得按新图重判一次。
func (d *DB) NoteJudgePairs(limit int) ([]NoteJudgePair, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.R().Query(`SELECT nl.src, nl.dst, a.text, b.text, COALESCE(a.project,''), nl.weight,
		COALESCE(a.kind,''), COALESCE(b.kind,'')
		FROM note_links nl
		JOIN notes a ON a.id = nl.src
		JOIN notes b ON b.id = nl.dst
		WHERE nl.kind = 'related'
		  AND nl.src < nl.dst -- 边是双向存的，只问一个方向（否则同一对要花两次模型调用）
		  AND a.state IN ('accepted','provisional') AND a.superseded_by IS NULL
		  AND b.state IN ('accepted','provisional') AND b.superseded_by IS NULL
		  AND NOT EXISTS (SELECT 1 FROM note_links x WHERE x.src = nl.src AND x.dst = nl.dst
		                  AND x.kind IN ('contradicts','compatible'))
		ORDER BY nl.weight DESC, nl.src, nl.dst
		LIMIT ?1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NoteJudgePair
	for rows.Next() {
		var p NoteJudgePair
		if err := rows.Scan(&p.Src, &p.Dst, &p.A, &p.B, &p.Project, &p.Weight, &p.AKind, &p.BKind); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// NoteContradictPending 还有多少对没判（`mnemo llm status` 的待处理口径，与 NoteJudgePairs 一致）。
func (d *DB) NoteContradictPending() (int, error) {
	var n int
	err := d.R().QueryRow(`SELECT COUNT(*) FROM note_links nl
		JOIN notes a ON a.id = nl.src
		JOIN notes b ON b.id = nl.dst
		WHERE nl.kind = 'related'
		  AND nl.src < nl.dst
		  AND a.state IN ('accepted','provisional') AND a.superseded_by IS NULL
		  AND b.state IN ('accepted','provisional') AND b.superseded_by IS NULL
		  AND NOT EXISTS (SELECT 1 FROM note_links x WHERE x.src = nl.src AND x.dst = nl.dst
		                  AND x.kind IN ('contradicts','compatible'))`).Scan(&n)
	return n, err
}

// SetNoteContradicts 判"结论相反"：把这条 related 边**原地升级**成 contradicts
// （权重用模型给的置信，没给就用 0.9）。
//
// 为什么是升级而不是"再插一条"：一对笔记在 `mnemo note links <id>` 里该只出现一次，
// 两条行（related 0.75 + contradicts 0.9）读起来像库自己搞错了。能判成矛盾本身就说明
// 两边讲的是同一件事，"related"这个信息由 contradicts 承担。
func (d *DB) SetNoteContradicts(src, dst int64, weight float64) error {
	if d.w == nil {
		return ErrReadOnly
	}
	if weight <= 0 || weight > 1 {
		weight = 0.9
	}
	return d.replaceNoteLink(src, dst, "contradicts", math.Round(weight*1000)/1000)
}

// MarkNoteCompatible 判"不矛盾"：留一个 kind='compatible' 标记，避免下一轮再花一次模型调用。
// 原地替换 related（保留原相似度当权重，显示时还能看出"这两条有多像"）。
func (d *DB) MarkNoteCompatible(src, dst int64) error {
	if d.w == nil {
		return ErrReadOnly
	}
	var w float64
	_ = d.R().QueryRow(`SELECT weight FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = 'related'`,
		src, dst).Scan(&w)
	return d.replaceNoteLink(src, dst, "compatible", math.Round(w*1000)/1000)
}

// replaceNoteLink 把 (src,dst) 的 related 边换成新 kind（没有旧边就直接插）。
//
// **两个方向都写**：边本来就是双向存的（`note links <id>` 从哪头查都要看得见），
// 但判定只问一个方向（`NoteJudgePairs` 的 src<dst 过滤）—— 否则同一对要花两次模型调用。
func (d *DB) replaceNoteLink(src, dst int64, kind string, weight float64) error {
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := NowMS()
	for _, dir := range [][2]int64{{src, dst}, {dst, src}} {
		// v15：声明边优先。模型判出来的东西不能覆盖人的判断 —— 跳过，不动那一行。
		var declared int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM note_links
			WHERE src = ?1 AND dst = ?2 AND (origin = 'declared' OR stale = 1)`, dir[0], dir[1]).Scan(&declared); err != nil {
			return err
		}
		if declared > 0 {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = 'related'`,
			dir[0], dir[1]); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO note_links(src, dst, kind, weight, built_at, origin)
			VALUES(?1,?2,?3,?4,?5,'judged')`, dir[0], dir[1], kind, weight, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UnjudgeNotePair 撤销一对笔记的模型判定（判错了 / 结论已经被改写成不矛盾了）。
//
// 撤销后这一对回到"未判"状态：`note links --build` 会把零模型的 related 边重新建出来，
// 下一轮判定会重新问一次。为什么不直接改回 related：related 的权重是 bigram 相似度，
// 手写一个猜出来的权重会让后续判定失去依据。
func (d *DB) UnjudgeNotePair(a, b int64) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	res, err := d.w.Exec(`DELETE FROM note_links
		WHERE kind IN ('contradicts','compatible')
		  AND ((src = ?1 AND dst = ?2) OR (src = ?2 AND dst = ?1))`, a, b)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

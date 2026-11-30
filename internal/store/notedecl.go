package store

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// 笔记之间的**声明边**（v15）：关系当一等公民。
//
// 为什么单独一个文件、单独一套类型：`note_links` 里现在同时住着三种来路的边
// （declared / judged / lexical），它们的置信来源完全不同 —— 现算的相似度、模型判的
// 结论、人（或写结论那个模型）在写的时候顺手声明的关系。前两种都会被重建/重跑覆盖，
// 唯有第三种是**写时断言**，不能丢、不能被算出来的东西顶掉。
//
// 背景一句话：B2 四轮实验从摘要里挖关系全部不过门（换素材 0.35→0.10，密度崩在"素材"
// 这一步），而库里唯一那条真正声明出来的边（notes.superseded_by）成本 0、精度 100%。
// 所以关系要搬到写路径：写结论的人此刻手里就有证据，让他顺手说一句。
//
// 工程原则沿用 B2 那条：**宁可不写，不可猜** —— declared 边 evidence 必填，
// 没有证据的声明一律拒收（`note add --rel` 不写库，只打印一行提示）。

// NoteDeclRelKinds 声明边允许的 kind（闭集，按可核验性从高到低）。
//
// 顺序就是"先做哪个"的顺序：
//
//	supersedes   这条结论取代了 #N（客观可核，且顺手改 state —— 防两条矛盾结论同时进注入）
//	contradicts  与 #N 结论相反，但没定谁对（人裁决，不改状态）
//	depends_on   这条成立的前提是 #N（B2 里 67% 精度、错法集中在这里，所以排第三）
//	derived_from 由 #N 推出（弱于 supersedes）
//	related      只说相关（弱边；跟零模型算的 related 同 kind，靠 origin 区分）
var NoteDeclRelKinds = []string{"supersedes", "contradicts", "depends_on", "derived_from", "related"}

// NoteLinkOrigins 边的三种来路。
var NoteLinkOrigins = []string{"declared", "judged", "lexical"}

// ValidNoteDeclRel 是不是合法的声明边类型。
//
// duplicates / compatible 不在里面：前者是零模型"几乎同一句"的判定，后者是模型判过
// "不矛盾"的标记 —— 两者都是**派生结论**，人声明它们没有意义。
func ValidNoteDeclRel(kind string) bool { return contains(NoteDeclRelKinds, kind) }

// NoteRel 一条边（双向查询时 Src/Dst 保持库里的方向，调用方自己看 id）。
type NoteRel struct {
	Src      int64   `json:"src"`
	Dst      int64   `json:"dst"`
	Kind     string  `json:"kind"`
	Weight   float64 `json:"weight"`
	Origin   string  `json:"origin"`
	Evidence string  `json:"evidence,omitempty"`
	Why      string  `json:"why,omitempty"`
	Stale    bool    `json:"stale,omitempty"`
	BuiltAt  int64   `json:"built_at,omitempty"`
}

// DeclareNoteRel 写一条声明边。返回是否新建（覆盖同 kind 的旧声明算"改"）。
//
// 校验按"宁可不写"的顺序来，任何一条不过都直接报错、不落库：
//  1. kind 在闭集内；
//  2. src ≠ dst（自指没有信息）；
//  3. 两端都存在（note_links 没有外键，"指向一条不存在的笔记"只会让显示侧崩）；
//  4. **evidence 非空**（写时声明的全部意义就是此刻证据在手）；
//  5. supersedes 顺手把目标笔记标成被取代（与 UpdateNote 里的 superseded_by 同一套语义，
//     "两个字段分开改很容易只改一半"那条注释就是这里的历史教训）。
func (d *DB) DeclareNoteRel(r NoteRel) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	if !ValidNoteDeclRel(r.Kind) {
		return false, fmt.Errorf("关系类型 %q 不合法，可选 %s", r.Kind, strings.Join(NoteDeclRelKinds, "/"))
	}
	if r.Src == r.Dst {
		return false, fmt.Errorf("关系两端是同一篇笔记（#%d），自指没有信息", r.Src)
	}
	evidence := strings.TrimSpace(r.Evidence)
	if evidence == "" {
		return false, fmt.Errorf("声明边必须带证据（--evidence）：没有证据的关系一律不写 —— 写结论的时候证据就在手里，给不出就说明这条关系是猜的")
	}
	var n int
	if err := d.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE id IN (?1, ?2)`, r.Src, r.Dst).Scan(&n); err != nil {
		return false, err
	}
	if n != 2 {
		return false, fmt.Errorf("笔记不存在：%s", missingNotes(d, r.Src, r.Dst))
	}

	tx, err := d.w.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// 已经有一条**同一对、同一 kind** 的边吗？是 lexical/judged 的话就地升级成 declared
	// （人说的话比算出来的权重重），是 declared 的话算覆盖。
	var prevOrigin string
	err = tx.QueryRow(`SELECT origin FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = ?3`,
		r.Src, r.Dst, r.Kind).Scan(&prevOrigin)
	created := err != nil

	// 声明边权重固定 1.0：这是"人/模型在写的时候断言过"的关系，不该跟 bigram 相似度比大小。
	if _, err := tx.Exec(`INSERT OR REPLACE INTO note_links(src, dst, kind, weight, built_at, origin, evidence, why, stale)
		VALUES(?1, ?2, ?3, 1.0, ?4, 'declared', ?5, ?6, 0)`,
		r.Src, r.Dst, r.Kind, NowMS(), evidence, strings.TrimSpace(r.Why)); err != nil {
		return false, err
	}

	if r.Kind == "supersedes" {
		if _, err := tx.Exec(`UPDATE notes SET superseded_by = ?1, state = 'superseded', updated_at = ?2
			WHERE id = ?3 AND state != 'superseded'`, r.Src, NowMS(), r.Dst); err != nil {
			return false, err
		}
	}
	// 新边指向的那条如果**早就**失效了，立刻标 stale（否则“复活一条旧结论”的边会一直有效）。
	// 排除 supersedes：目标被标成 superseded 正是这种边的语义（同 StaleNoteRels）。
	if _, err := tx.Exec(`UPDATE note_links SET stale = 1
		WHERE src = ?1 AND dst = ?2 AND kind = ?3 AND kind != 'supersedes'
		  AND EXISTS (SELECT 1 FROM notes WHERE id = ?2 AND (state IN ('rejected','superseded') OR superseded_by IS NOT NULL))`,
		r.Src, r.Dst, r.Kind); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return created, nil
}

// DeleteNoteRel 删一条声明边（只删 declared 的：算出来的边重跑就能回来，删它没意义）。
func (d *DB) DeleteNoteRel(src, dst int64, kind string) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	q := `DELETE FROM note_links WHERE src = ?1 AND dst = ?2 AND origin = 'declared'`
	args := []any{src, dst}
	if kind != "" {
		q += ` AND kind = ?3`
		args = append(args, kind)
	}
	res, err := d.w.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// NoteRels 一条笔记的所有**声明边**（双向：它声明出去的 + 指向它的）。
//
// 只回 declared：`note rels` 是"人确认过的关系"清单，把 lexical 的 top-k 混进来
// 就变成又一份相似度报表了（那件事 `note links <id>` 已经在做）。
func (d *DB) NoteRels(id int64) ([]NoteRel, error) {
	rows, err := d.R().Query(`SELECT src, dst, kind, weight, origin, evidence, why, stale, built_at
		FROM note_links WHERE (src = ?1 OR dst = ?1) AND origin = 'declared'
		ORDER BY stale, dst, kind`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NoteRel
	for rows.Next() {
		var r NoteRel
		var stale int
		if err := rows.Scan(&r.Src, &r.Dst, &r.Kind, &r.Weight, &r.Origin, &r.Evidence, &r.Why, &stale, &r.BuiltAt); err != nil {
			return nil, err
		}
		r.Stale = stale == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// NoteRelCandidates 零模型给"可能该声明关系"的目标（写路径的候选，不是断言）。
//
// 口径与 BuildNoteLinks 一致（同项目或全局、bigram Jaccard），但**不写库**：
// 候选只用来把"生成关系"降成"从 3 个里选"—— 本仓库实测过这条路（note-refine：
// 零模型直抽 0.08 / 纯 LLM 0.83 / 候选+改写 1.17），候选在前的收益最大。
//
// 已经声明过关系的目标要排除（别让人重复确认同一对）。
func (d *DB) NoteRelCandidates(id int64, topK int) ([]NoteRel, error) {
	if topK <= 0 {
		topK = 3
	}
	var project, text string
	if err := d.R().QueryRow(`SELECT project, text FROM notes WHERE id = ?1`, id).Scan(&project, &text); err != nil {
		return nil, err
	}
	self := gramSet(Bigrams(Normalize(text)))

	rows, err := d.R().Query(`SELECT id, project, text FROM notes
		WHERE id != ?1 AND state IN ('accepted','provisional') AND superseded_by IS NULL
		  AND length(trim(text)) > 0
		  -- 已经声明过关系的目标不再当候选（别让人重复确认同一对）
		  AND NOT EXISTS (SELECT 1 FROM note_links nl
		        WHERE nl.origin = 'declared'
		          AND ((nl.src = ?1 AND nl.dst = notes.id) OR (nl.src = notes.id AND nl.dst = ?1)))`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NoteRel
	for rows.Next() {
		var cid int64
		var cproj, ctext string
		if err := rows.Scan(&cid, &cproj, &ctext); err != nil {
			return nil, err
		}
		if !sameScope(project, cproj) {
			continue
		}
		w := jaccard(self, gramSet(Bigrams(Normalize(ctext))))
		if w < 0.08 {
			continue
		}
		out = append(out, NoteRel{Src: id, Dst: cid, Kind: "related", Weight: math.Round(w*1000) / 1000, Origin: "candidate"})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Weight > out[j].Weight })
	if len(out) > topK {
		out = out[:topK]
	}
	return out, nil
}

// StaleNoteRels 失效传播（v15，只做一跳）。
//
// 触发点：一条笔记被标成 rejected / superseded —— 以它为一端的声明边从此不进召回。
// **不删边**：关系本身就是历史（"这条取代了那条"在两年前是真的），删掉等于把审计线烧了。
//
// 两类方向分开处理（2026-11-30 实测踩到）：
//   - 以它为 **src**（这条结论失效了）→ 它的声明全失效；
//   - 以它为 **dst** 时，`supersedes` 边**不标 stale** —— “B 已被 A 取代”正是那条边要
//     表达的事，把它标成“失效”会让 `note rels` 显示 × 并（将来）把它从召回里过滤掉。
//     其它 kind（depends_on / contradicts / derived_from）的目标作废了，边确实失去依凭。
//
// 为什么只做一跳：多跳失效在几百条笔记的库上是过度工程，而 Zep 那套双时间轴（t_valid/t_invalid）
// 的成本远高于它在这里的收益。
func (d *DB) StaleNoteRels(noteID int64) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	var total int64
	for _, q := range []string{
		`UPDATE note_links SET stale = 1 WHERE src = ?1 AND origin = 'declared' AND stale = 0`,
		`UPDATE note_links SET stale = 1 WHERE dst = ?1 AND origin = 'declared' AND stale = 0
		   AND kind != 'supersedes'`,
	} {
		res, err := d.w.Exec(q, noteID)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// NoteRelStat 声明边的覆盖口径（过门用，方案 §4.5）。
type NoteRelStat struct {
	Total     int            `json:"total"`       // 声明边总数
	ByKind    map[string]int `json:"by_kind"`     // 按类型
	Notes     int            `json:"notes"`       // 涉及的笔记数（有声明边的）
	Accepted  int            `json:"accepted"`    // 全库 accepted 笔记数（覆盖率分母）
	Stale     int            `json:"stale"`       // 已失效的边
	NoEvidenc int            `json:"no_evidence"` // 没有证据的声明边（应该永远 0）
}

// NoteRelStats 声明边的现状。覆盖率 = Notes/Accepted，门槛 15%（方案 §4.5）。
func (d *DB) NoteRelStats() (NoteRelStat, error) {
	st := NoteRelStat{ByKind: map[string]int{}}
	if err := d.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE state = 'accepted'`).Scan(&st.Accepted); err != nil {
		return st, err
	}
	rows, err := d.R().Query(`SELECT kind, COUNT(*), SUM(stale), SUM(CASE WHEN trim(evidence) = '' THEN 1 ELSE 0 END)
		FROM note_links WHERE origin = 'declared' GROUP BY kind`)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var kind string
		var n, stale, noev int
		if err := rows.Scan(&kind, &n, &stale, &noev); err != nil {
			rows.Close()
			return st, err
		}
		st.ByKind[kind] = n
		st.Total += n
		st.Stale += stale
		st.NoEvidenc += noev
	}
	rows.Close()
	if err := d.R().QueryRow(`SELECT COUNT(DISTINCT id) FROM notes WHERE id IN
		(SELECT src FROM note_links WHERE origin = 'declared' UNION SELECT dst FROM note_links WHERE origin = 'declared')`).
		Scan(&st.Notes); err != nil {
		return st, err
	}
	return st, nil
}

// NoteConflict 一条“结论相反”的声明（进注入用，v15）。
type NoteConflict struct {
	NoteID   int64  `json:"note_id"`
	Text     string `json:"text"`
	Evidence string `json:"evidence,omitempty"`
}

// NoteConflicts 批量取“与这些笔记结论相反”的声明对端（一次召回一条 SQL）。
//
// 只认 `origin='declared'`：模型判的 contradicts（judged）**不进注入** ——
// 库里真实存在的 judged 对里已经有一对是误判（legacymem 那两条其实不矛盾），
// 而“结论相反”出现在注入里会直接读成“库自己相矛盾”，代价比漏报大得多。
// 声明边是人看过证据才写的，才有资格出现在这里。
//
// 为什么它值得默认开：这不是排序增益，是正确性 —— 两条矛盾结论同时当“结论”
// 递上去，模型会拿其中一条当依据继续推。
func (d *DB) NoteConflicts(ids []int64, snippet int) (map[int64][]NoteConflict, error) {
	out := map[int64][]NoteConflict{}
	if len(ids) == 0 {
		return out, nil
	}
	if snippet <= 0 {
		snippet = 80
	}
	args := make([]any, 0, len(ids)*2)
	for _, id := range ids {
		args = append(args, id)
	}
	for _, id := range ids {
		args = append(args, id)
	}
	ph := placeholdersN(len(ids))
	rows, err := d.R().Query(`SELECT nl.src, nl.dst, nl.evidence,
		  substr(na.text, 1, ?1), substr(nb.text, 1, ?1)
		FROM note_links nl
		JOIN notes na ON na.id = nl.src
		JOIN notes nb ON nb.id = nl.dst
		WHERE nl.kind = 'contradicts' AND nl.origin = 'declared' AND nl.stale = 0
		  AND (nl.src IN (`+ph+`) OR nl.dst IN (`+ph+`))
		ORDER BY nl.built_at DESC`, append([]any{snippet}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var src, dst int64
		var evidence, srcText, dstText string
		if err := rows.Scan(&src, &dst, &evidence, &srcText, &dstText); err != nil {
			return nil, err
		}
		// 两个方向都要能看见，且**对端的正文必须是对方那句**（写反了就是“跟它相反的”指错人）：
		//   src 看到的是 dst；dst 看到的是 src。
		out[src] = append(out[src], NoteConflict{NoteID: dst, Text: dstText, Evidence: evidence})
		out[dst] = append(out[dst], NoteConflict{NoteID: src, Text: srcText, Evidence: evidence})
	}
	return out, rows.Err()
}

// NoteRelPair 一对**可能该声明关系**的笔记（候选，不是断言）。
type NoteRelPair struct {
	A, B         int64
	Jac          float64
	AText, BText string
	AProject     string
}

// NoteRelPairCandidates 列出“相似度在区间内、尚未声明关系”的笔记对（人逐条看）。
//
// 这是 M4 的**前置工具**（关系方案 §8.5）：库里的声明边只有个位数时，进排序的实验
// 无法量；而攒数据的唯一正路是人看候选、只在确实有关系时写一条 —— B2 四轮已经证明
// 让模型批量抽不行（密度 0.10~0.35、精度 38%~71%）。这个命令把人该看的那几十对排列出来，
// 省掉“我自己去两两比”那一步。
//
// 区间口径（两头的理由不同）：
//   - 上限 0.3：再像就是“重复/改写”，那要走 note dedupe，不是关系；
//   - 下限 0.08：再不像的两条，人也难看出关系（而真有的那类由人自己想起来写 --rel）。
//
// 只给 `src<dst` 的**无向对**（一对一行），且跳过已有的 declared 边（任意 kind，任意方向）。
func (d *DB) NoteRelPairCandidates(minJac, maxJac float64, limit int) ([]NoteRelPair, error) {
	if limit <= 0 {
		limit = 40
	}
	if minJac <= 0 {
		minJac = 0.08
	}
	if maxJac <= 0 {
		maxJac = 0.3
	}
	// 已有声明边的对（无向）—— 别让人重复确认同一对
	declared := map[[2]int64]bool{}
	rows, err := d.R().Query(`SELECT src, dst FROM note_links WHERE origin = 'declared'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a, b int64
		if err := rows.Scan(&a, &b); err != nil {
			rows.Close()
			return nil, err
		}
		key := [2]int64{a, b}
		if a > b {
			key = [2]int64{b, a}
		}
		declared[key] = true
	}
	rows.Close()

	// 只用“还可能进召回”的笔记：rejected/superseded 的是已作废结论，给它声明关系没意义
	type cand struct {
		id      int64
		project string
		text    string
		grams   map[string]bool
	}
	rows, err = d.R().Query(`SELECT id, project, text FROM notes
		WHERE state IN ('accepted','provisional') AND superseded_by IS NULL AND length(trim(text)) > 0
		ORDER BY updated_at DESC LIMIT 5000`)
	if err != nil {
		return nil, err
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.project, &c.text); err != nil {
			rows.Close()
			return nil, err
		}
		c.grams = gramSet(Bigrams(Normalize(c.text)))
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []NoteRelPair
	for i := 0; i < len(cands); i++ {
		for j := i + 1; j < len(cands); j++ {
			a, b := cands[i], cands[j]
			if !sameScope(a.project, b.project) {
				continue
			}
			key := [2]int64{a.id, b.id}
			if a.id > b.id {
				key = [2]int64{b.id, a.id}
			}
			if declared[key] {
				continue
			}
			w := jaccard(a.grams, b.grams)
			if w < minJac || w > maxJac {
				continue
			}
			out = append(out, NoteRelPair{A: a.id, B: b.id, Jac: math.Round(w*1000) / 1000,
				AText: a.text, BText: b.text, AProject: a.project})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Jac > out[j].Jac })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func missingNotes(d *DB, ids ...int64) string {
	var missing []string
	for _, id := range ids {
		var n int
		if err := d.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE id = ?1`, id).Scan(&n); err == nil && n == 0 {
			missing = append(missing, fmt.Sprintf("#%d", id))
		}
	}
	if len(missing) == 0 {
		return "（查询失败）"
	}
	return strings.Join(missing, ", ")
}

// NoteSessionRef 笔记的伪会话 id（`note:12`）。
//
// 召回侧用同一形态当 session id（`retrieve.NoteSessionID`）；这里导出是因为
// `bench relset` 要把对端写成评测集的真值，而 cmd 层不该自己拼这个前缀。
func NoteSessionRef(id int64) string { return fmt.Sprintf("note:%d", id) }

// NoteDeclaredPair 一条声明边的两端（评测集生成用：要文本、要 jaccard）。
type NoteDeclaredPair struct {
	Src, Dst int64
	Kind     string
	Evidence string
	SrcText  string
	DstText  string
	Jac      float64
}

// NoteDeclaredPairs 全部声明边（含两端正文与 bigram 相似度），给 `bench relset` 用。
//
// 为什么把 jaccard 一起算好：关系问题集只保留**词面不相似**的对（jac < 0.12）——
// 词面相似的对照样是词法通道本来就能连上的，考它们不说明关系通道有用。
// 判定放在调用方（阈值可调），这里只如实给数。
func (d *DB) NoteDeclaredPairs() ([]NoteDeclaredPair, error) {
	rows, err := d.R().Query(`SELECT nl.src, nl.dst, nl.kind, nl.evidence, a.text, b.text
		FROM note_links nl
		JOIN notes a ON a.id = nl.src
		JOIN notes b ON b.id = nl.dst
		WHERE nl.origin = 'declared' AND nl.stale = 0
		ORDER BY nl.src, nl.dst`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NoteDeclaredPair
	for rows.Next() {
		var p NoteDeclaredPair
		if err := rows.Scan(&p.Src, &p.Dst, &p.Kind, &p.Evidence, &p.SrcText, &p.DstText); err != nil {
			return nil, err
		}
		p.Jac = math.Round(jaccard(gramSet(Bigrams(Normalize(p.SrcText))), gramSet(Bigrams(Normalize(p.DstText))))*1000) / 1000
		out = append(out, p)
	}
	return out, rows.Err()
}

// NoteRelPartner 一条声明关系的对端（关系通道用：把对端带进候选，只做排序）。
type NoteRelPartner struct {
	NoteID   int64
	Kind     string
	Evidence string
	Text     string
}

// NoteRelPartners 批量取这些笔记的**声明对端**（M4 关系通道的原料）。
//
// 只认 declared + 未失效，且 kind 由调用方限定（默认 supersedes/depends_on）：
//   - `related` 是弱边（零模型 bigram 也在产同 kind 的边），让它进排序等于把相似度通道做第二遍；
//   - `contradicts`/`derived_from` 的方向性弱或语义不同（矛盾不是"更相关"），先不参与排名
//     —— contradicts 已经有专门的提示通道（M3），不需要再进排序。
//
// 为什么只回对端 id/文本而不回分数：分数是召回侧的坐标系（RRF + 先验），
// store 不该知道也不该决定它加多少（这是 MNEMO_PRIOR_IMPORTANCE 那条教训）。
func (d *DB) NoteRelPartners(ids []int64, kinds []string) (map[int64][]NoteRelPartner, error) {
	out := map[int64][]NoteRelPartner{}
	if len(ids) == 0 {
		return out, nil
	}
	if len(kinds) == 0 {
		kinds = []string{"supersedes", "depends_on"}
	}
	// 参数按 SQL 里占位符**出现的顺序**绑：kind IN (...) 在前，然后 src IN、dst IN。
	args := make([]any, 0, len(ids)*2+len(kinds))
	for _, k := range kinds {
		args = append(args, k)
	}
	for _, id := range ids {
		args = append(args, id)
	}
	for _, id := range ids {
		args = append(args, id)
	}
	ph := placeholdersN(len(ids))
	kph := placeholdersN(len(kinds))
	rows, err := d.R().Query(`SELECT nl.src, nl.dst, nl.kind, nl.evidence,
		  substr(na.text, 1, 120), substr(nb.text, 1, 120)
		FROM note_links nl
		JOIN notes na ON na.id = nl.src
		JOIN notes nb ON nb.id = nl.dst
		WHERE nl.origin = 'declared' AND nl.stale = 0
		  AND nl.kind IN (`+kph+`)
		  AND (nl.src IN (`+ph+`) OR nl.dst IN (`+ph+`))
		ORDER BY nl.built_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var src, dst int64
		var kind, evidence, srcText, dstText string
		if err := rows.Scan(&src, &dst, &kind, &evidence, &srcText, &dstText); err != nil {
			return nil, err
		}
		// 两个方向都补：A 命中时带上 B，B 命中时也带上 A（关系是对称可知的）
		out[src] = append(out[src], NoteRelPartner{NoteID: dst, Kind: kind, Evidence: evidence, Text: dstText})
		out[dst] = append(out[dst], NoteRelPartner{NoteID: src, Kind: kind, Evidence: evidence, Text: srcText})
	}
	return out, rows.Err()
}

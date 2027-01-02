package store

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/nekoleamo/mnemo/internal/project"
)

// 跨机器同步的读写口。
//
// 同步什么、不同步什么是**产品决定**，不是偷懒：
//
//	✅ notes        结论、约定、坑 —— 重造代价最高（要人重新想一遍）
//	✅ facts        结论的另一半：笔记是人写的，facts 是抽取的；且它带双时间轴，
//	               对端拿到的“已被推翻”也可以当墓碑用（见 ImportFact）
//	✅ pages        页 + 成员会话 id —— 同理，而且成员 id 在两边都指向“同一段历史”
//	✅ session_queries  合成问 —— 离线生成过一次就够了，另一台机器不该再花一次模型钱
//	❌ events/sessions 原始 transcript —— 几十万条、几百 MB，而它本来就在自己那台机器上
//	❌ cards        会话卡：`cards.session_id` 是外键指向本机 sessions，搬过去直接违约；
//	               卡正文离开它那个会话也没有意义（注入只给“已命中的会话”补卡摘要）
//
// 所以同步的定位是"**记忆的结论层可以搬，原始语料不搬**"。
// 这一点必须写进命令帮助里：用户以为"同步了整个库"却发现召回不全，是最糟的体验。

// SyncItem 一条待同步的记录（NDJSON 一行）。
type SyncItem struct {
	Kind      string         `json:"kind"` // note | note_rel | fact | page | query | tombstone
	Note      *Note          `json:"note,omitempty"`
	Fact      *Fact          `json:"fact,omitempty"`
	Page      *Page          `json:"page,omitempty"`
	Query     *SyncQuery     `json:"query,omitempty"`
	Rel       *SyncNoteRel   `json:"rel,omitempty"`
	Tombstone *SyncTombstone `json:"tombstone,omitempty"`
	Origin    string         `json:"origin,omitempty"` // 导出方机器名
	Version   int            `json:"v,omitempty"`      // 导出格式版本（当前 1）
}

// SyncTombstone 一条笔记删除墓碑（P5①）：认领键（project/kind/正文）+ 正文 hash + 删除时间。
//
// 导出（`kind:"tombstone"`）带出去；对端 import 见到它：
//   - 本地还有同认领键的笔记 → 删掉（删除传播）；
//   - 后续再有同认领键的 note 项进来 → 不新增/不复活（见 NoteTombstoned）。
type SyncTombstone struct {
	Project   string `json:"project"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
	TextHash  string `json:"text_hash,omitempty"`
	DeletedAt int64  `json:"deleted_at"`
}

// NodeRef/SyncNoteRel 声明边的跨机表示。
//
// 为什么不用 id：note id 是本机自增的，跨机毫无意义（同一个数字在对面是另一条记录）。
// 认领键沿用笔记导入用的那一个 —— `(project, kind, 正文)`，三端一致且人可读。
type NoteRef struct {
	Project string `json:"project"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
}

type SyncNoteRel struct {
	Src      NoteRef `json:"src"`
	Dst      NoteRef `json:"dst"`
	Kind     string  `json:"kind"`
	Evidence string  `json:"evidence"`
	Why      string  `json:"why,omitempty"`
}

// NoteRelsForSync 导出**人声明过**的边（declared）。
//
// 为什么只导 declared：lexical 是零模型算出来的、对面重跑就有；judged 是模型判的，
// 对面要复现得再花一次钱且可能判得不一样 —— 只有"人看过证据写下的"才是不可再生的资产。
// 不导出 stale 边：那是"两端之一已经作废"的痕迹，对面按自己的状态重算即可。
//
// 为什么这件事必须有（2026-12-04）：以前 sync 只搬笔记正文与状态，**边不搬** ——
// 一台机器上 `supersede` 了一条旧结论，另一台仍然把旧结论当有效结论召回，
// 而且两边各自维护一套 supersedes 链。记忆分裂比单条错更糟。
func (d *DB) NoteRelsForSync() ([]SyncNoteRel, error) {
	rows, err := d.r[0].Query(`SELECT
		a.project, a.kind, a.text, b.project, b.kind, b.text,
		l.kind, COALESCE(l.evidence,''), COALESCE(l.why,'')
		FROM note_links l
		JOIN notes a ON a.id = l.src
		JOIN notes b ON b.id = l.dst
		WHERE l.origin = 'declared' AND l.stale = 0
		ORDER BY l.built_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncNoteRel
	for rows.Next() {
		var r SyncNoteRel
		if err := rows.Scan(&r.Src.Project, &r.Src.Kind, &r.Src.Text,
			&r.Dst.Project, &r.Dst.Kind, &r.Dst.Text, &r.Kind, &r.Evidence, &r.Why); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SyncQuery 合成问（跨机器搬过去就不用再生成一次）。
type SyncQuery struct {
	SessionID string `json:"session_id"`
	Q         string `json:"q"`
	QNorm     string `json:"q_norm"`
	Source    string `json:"source"`
	Model     string `json:"model,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

// NotesForSync 导出笔记（since>0 时只导更新时间晚于它的）。
func (d *DB) NotesForSync(since int64) ([]Note, error) {
	q := `SELECT id, project, scope, kind, state, text, COALESCE(tags_json,''), pinned,
		COALESCE(source_session,''), created_at, updated_at, COALESCE(superseded_by,0),
		COALESCE(quote,''), COALESCE(verified_at,0), COALESCE(source_foreign,0)
		FROM notes WHERE 1=1`
	var args []any
	if since > 0 {
		q += ` AND updated_at > ?`
		args = append(args, since)
	}
	q += ` ORDER BY id`
	rows, err := d.r[0].Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		var n Note
		var pinned int
		var sf int
		if err := rows.Scan(&n.ID, &n.Project, &n.Scope, &n.Kind, &n.State, &n.Text, &n.Tags, &pinned,
			&n.SourceSession, &n.CreatedAt, &n.UpdatedAt, &n.SupersededBy,
			&n.Quote, &n.VerifiedAt, &sf); err != nil {
			return nil, err
		}
		n.Pinned = pinned == 1
		n.SourceForeign = sf == 1
		out = append(out, n)
	}
	return out, rows.Err()
}

// PagesForSync 导出页（含成员会话）。
//
// 页的导出**不带 id**（id 是本机自增的，两边不同）：导入侧按 (project, folder, slug) 认领。
func (d *DB) PagesForSync(since int64) ([]Page, error) {
	q := `SELECT ` + pageCols + ` FROM pages`
	var args []any
	if since > 0 {
		q += ` WHERE updated_at > ?`
		args = append(args, since)
	}
	q += ` ORDER BY id`
	rows, err := d.r[0].Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Page
	var ids []int64
	for rows.Next() {
		p, err := scanPage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
		ids = append(ids, p.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	mem, err := d.pageSessionsOf(ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Sessions = mem[out[i].ID]
	}
	return out, nil
}

// QueriesForSync 导出合成问。
func (d *DB) QueriesForSync(since int64) ([]SyncQuery, error) {
	q := `SELECT session_id, q, q_norm, source, COALESCE(model,''), created_at FROM session_queries`
	var args []any
	if since > 0 {
		q += ` WHERE created_at > ?`
		args = append(args, since)
	}
	q += ` ORDER BY session_id, id`
	rows, err := d.r[0].Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncQuery
	for rows.Next() {
		var s SyncQuery
		if err := rows.Scan(&s.SessionID, &s.Q, &s.QNorm, &s.Source, &s.Model, &s.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SyncStats 同步现状（`mnemo sync status` 用）。
type SyncStats struct {
	Notes    int
	Facts    int
	Pages    int
	Queries  int
	Sessions int
	Events   int
	LastSync int64
}

// SyncStats 统计可同步的东西。
func (d *DB) SyncStats() (SyncStats, error) {
	var s SyncStats
	for _, q := range []struct {
		sql string
		dst *int
	}{
		{`SELECT count(*) FROM notes`, &s.Notes},
		{`SELECT count(*) FROM facts`, &s.Facts},
		{`SELECT count(*) FROM pages`, &s.Pages},
		{`SELECT count(*) FROM session_queries`, &s.Queries},
		{`SELECT count(*) FROM sessions WHERE deleted_at IS NULL`, &s.Sessions},
		{`SELECT count(*) FROM events`, &s.Events},
	} {
		if err := d.r[0].QueryRow(q.sql).Scan(q.dst); err != nil && err != sql.ErrNoRows {
			return s, err
		}
	}
	last, _ := d.MetaGet("sync_last_at")
	fmt.Sscan(last, &s.LastSync)
	return s, nil
}

// MarkSynced 记下最近一次同步时间（只记录，不参与正确性判断）。
func (d *DB) MarkSynced(at int64) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`INSERT INTO meta(key, value) VALUES('sync_last_at', ?1)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, fmt.Sprintf("%d", at))
	return err
}

// NoteExistsByText 库里有没有"同项目 + 同正文"的笔记（导入去重用）。
//
// 为什么不按 (project, text) 建唯一索引：笔记是事实，允许"同一句话在两个项目都成立"
// （project='*' 与具体项目的组合是合法的）。去重放在导入路径上，用查询判断，不动约束。
func (d *DB) NoteExistsByText(project, text string) (bool, error) {
	var one int
	err := d.r[0].QueryRow(`SELECT 1 FROM notes WHERE project = ?1 AND text = ?2 LIMIT 1`,
		project, text).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil && one == 1, err
}

// NoteByTextKind 按 (project, kind, text) 取一条笔记 —— 导入时的认领键。
//
// 为什么把 kind 也带上：同一句话在别的项目里可能被归成 gotcha，而在本项目是 decision；
// 只按正文认领会让两端互相覆盖 kind（kind 决定 importance 与注入排序里的同分次序）。
func (d *DB) NoteByTextKind(project, kind, text string) (*Note, error) {
	row := d.r[0].QueryRow(`SELECT id, project, COALESCE(scope,''), COALESCE(kind,''), COALESCE(state,''), text,
		COALESCE(tags_json,''), COALESCE(pinned,0), COALESCE(source_session,''), COALESCE(created_at,0),
		COALESCE(updated_at,0), COALESCE(superseded_by,0)
		FROM notes WHERE project = ?1 AND kind = ?2 AND text = ?3 ORDER BY id LIMIT 1`,
		strings.TrimSpace(project), strings.TrimSpace(kind), strings.TrimSpace(text))
	var n Note
	var pinned int
	err := row.Scan(&n.ID, &n.Project, &n.Scope, &n.Kind, &n.State, &n.Text, &n.Tags, &pinned,
		&n.SourceSession, &n.CreatedAt, &n.UpdatedAt, &n.SupersededBy)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n.Pinned = pinned == 1
	return &n, nil
}

// UpdateNoteFromSync 用对端的更新覆盖本机同名笔记的**状态/标签**（正文不动：正文变了就是另一条）。
//
// 两条铁规：
//   - 本机 `pinned`（人编辑过）的笔记不接受对端更新 —— pinned 的意思就是"人定过，别再改"；
//   - `pinned` 只增不减：对端钉住的，导进来不钉；对端没钉的，也不能把本机钉住的解钉。
//
// P5 ④（2026-12-31）：这里再加 store 侧的双判兜底（认领比较在 cmd/mnemo/sync.go，但那是
// 先读后写、两份判断），对端时钟漂移时"旧值压新值"只能在写下去这一步被挡住：
//   - `updated_at < ?4`：只接受更新时间前进的更新（对端时间更早 = 旧副本，拒写）；
//   - `NOT (state = ?2 AND tags_json = ?3)`：状态与标签都没变 = 同一条结论的重复导入，
//     不写（不把 updated_at 推进，免得下次 --since 又把它导一遍）。
func (d *DB) UpdateNoteFromSync(id int64, state, tags string, updatedAt int64) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`UPDATE notes SET state = ?2, tags_json = NULLIF(?3,''), updated_at = ?4
		WHERE id = ?1 AND updated_at < ?4
		  AND NOT (state = ?2 AND COALESCE(tags_json,'') = ?3)`,
		id, state, tags, updatedAt)
	return err
}

// PageBySlug 按 (project, folder, slug) 取页 —— 跨机器导入时的认领键。
func (d *DB) PageBySlug(project, folder, slug string) (*Page, error) {
	row := d.r[0].QueryRow(`SELECT `+pageCols+` FROM pages WHERE project=? AND folder=? AND slug=?`,
		project, folder, slug)
	p, err := scanPage(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mem, err := d.pageSessionsOf([]int64{p.ID})
	if err != nil {
		return nil, err
	}
	p.Sessions = mem[p.ID]
	return &p, nil
}

// ImportQuery 导入一条合成问（幂等：已有 (session_id, q_norm) 就跳过）。
//
// 会话不存在时不导：合成问依附于会话，导进来一条指向不存在会话的问题，
// 召回时会把用户引到空会话（比不导更糟）。等那台机器的会话同步过来再说 —— 这也是
// "原始语料不搬"的直接后果，命令输出里会统计"因会话不存在而跳过"的条数。
func (d *DB) ImportQuery(s SyncQuery) (ImportResult, error) {
	if d.w == nil {
		return ImportFailed, ErrReadOnly
	}
	exists, err := d.SessionExists(s.SessionID)
	if err != nil {
		return ImportFailed, err
	}
	if !exists {
		return ImportNoSession, nil
	}
	res, err := d.w.Exec(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, model, created_at)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(session_id, q_norm) DO NOTHING`,
		s.SessionID, s.Q, s.QNorm, Bigrams(Normalize(s.Q)), s.Source, s.Model, s.CreatedAt)
	if err != nil {
		return ImportFailed, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return ImportNew, nil
	}
	return ImportDup, nil
}

// PreviewQuery 是 ImportQuery 的只读预演（sync import --dry）：会话存在性与
// (session_id, q_norm) 幂等口径与真跑同一份（SessionExists + 同一条唯一键），不落库。
func (d *DB) PreviewQuery(s SyncQuery) (ImportResult, error) {
	exists, err := d.SessionExists(s.SessionID)
	if err != nil {
		return ImportFailed, err
	}
	if !exists {
		return ImportNoSession, nil
	}
	var one int
	err = d.R().QueryRow(`SELECT 1 FROM session_queries WHERE session_id = ?1 AND q_norm = ?2 LIMIT 1`,
		s.SessionID, s.QNorm).Scan(&one)
	if err == sql.ErrNoRows {
		return ImportNew, nil
	}
	if err != nil {
		return ImportFailed, err
	}
	return ImportDup, nil
}

// ImportResult 导入一条记录的结果（分三态，便于命令输出说清"为什么没进去"）。
type ImportResult int

const (
	ImportNew          ImportResult = iota // 新导入
	ImportDup                              // 已存在（幂等命中）
	ImportUpdated                          // 已存在且本次更新了状态（笔记 tags/state、事实否定方向）
	ImportConflict                         // 两侧状态相反，不静默覆盖（留给人裁决）
	ImportNoSession                        // 会话不在本机（同步不含原始语料）
	ImportFactDangling                     // 事实已导入，但来源会话不在本机 ⇒ session_id 已置空
	ImportFailed
)

// NormalizeForSync 供导入侧校验：外部文件里的 q_norm 可能缺，缺了用这个补。
func NormalizeForSync(q string) string { return Normalize(q) }

// SyncOrigin 本机标识（导出时打在每行上，便于 import 侧统计"从哪台机器来"）。
func (d *DB) SyncOrigin() string {
	v, err := d.MetaGet("machine")
	if err != nil || strings.TrimSpace(v) == "" {
		return "unknown"
	}
	return v
}

// SetSyncOrigin 记录本机标识（init 时写一次，之后不再变）。
func (d *DB) SetSyncOrigin(name string) error {
	if d.w == nil {
		return ErrReadOnly
	}
	if strings.TrimSpace(name) == "" {
		return nil
	}
	_, err := d.w.Exec(`INSERT INTO meta(key, value) VALUES('machine', ?1)
		ON CONFLICT(key) DO NOTHING`, name)
	return err
}

// ---- facts：结论层的另一半（2026-12-01 补） ----
//
// 为什么要搬 facts 而不只搬 notes：notes 是**人写的**（215 条 / 604 会话），facts 是**模型
// 抽的**（991 条，覆盖 417 个会话）。换一台机器干活时，"这个决定后来被什么推翻了" 这类
// 信息只在 facts 里 —— 而它恰好是最不该重新抽一遍的东西（要重新花模型钱，还不一定抽得一样）。
//
// 三条硬规则（都是为了"不静默覆盖"）：
//  1. **来源会话不在本机 ⇒ session_id 置空**（不是丢弃）：会话 id 是各机自己的 pi uuid，
//     跨机不可能重合，硬写只会让外键违约。置空后它仍能 `mnemo fact ls` 看到、能被后续事实
//     supersede，只是不参与注入（注入只给"已命中的会话"补结论）。
//  2. **认领键 = (project, FactKey(subject), claim)**：与 UpsertFacts 的归并口径一致。
//  3. **只接受"否定"方向**：本机 active、对端 superseded/invalid ⇒ 采纳（这才是同步该干的事）；
//     反向"复活"一律不接（见 ImportFact 的 ImportConflict）—— 复活一条被推翻的结论是最贵的
//     那类错误，而它往往是"对端库旧"造成的。

// FactsForSync 导出事实（含 superseded / invalid）。
//
// 为什么要把"不成立"的也导：它们是**墓碑**。只导 active 的话，对端那条还活着的旧结论
// 会在下一次同步里被当成新事实导入回来 —— 这正是"复活"发生的路径。
func (d *DB) FactsForSync(since int64) ([]Fact, error) {
	q := `SELECT id, project, subject, COALESCE(subject_raw,''), claim, state, COALESCE(session_id,''),
		COALESCE(event_ids,''), COALESCE(superseded_by,0), COALESCE(built_at,0), COALESCE(model,''),
		COALESCE(valid_at,0), COALESCE(invalid_at,0) FROM facts WHERE 1=1`
	var args []any
	if since > 0 {
		q += ` AND built_at > ?`
		args = append(args, since)
	}
	q += ` ORDER BY id`
	rows, err := d.r[0].Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		var f Fact
		if err := rows.Scan(&f.ID, &f.Project, &f.Subject, &f.SubjectRaw, &f.Claim, &f.State, &f.SessionID,
			&f.EventIDs, &f.SupersededBy, &f.BuiltAt, &f.Model, &f.ValidAt, &f.InvalidAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// FactByClaim 按 (project, FactKey(subject), claim) 找一条事实（导出时那三种状态都会带回来）。
func (d *DB) FactByClaim(project, subject, claim string) (*Fact, error) {
	row := d.r[0].QueryRow(`SELECT id, project, subject, COALESCE(subject_raw,''), claim, state,
		COALESCE(session_id,''), COALESCE(event_ids,''), COALESCE(superseded_by,0), COALESCE(built_at,0),
		COALESCE(model,''), COALESCE(valid_at,0), COALESCE(invalid_at,0)
		FROM facts WHERE project = ?1 AND subject = ?2 AND claim = ?3 ORDER BY id LIMIT 1`,
		project, FactKey(subject), strings.TrimSpace(claim))
	var f Fact
	err := row.Scan(&f.ID, &f.Project, &f.Subject, &f.SubjectRaw, &f.Claim, &f.State, &f.SessionID,
		&f.EventIDs, &f.SupersededBy, &f.BuiltAt, &f.Model, &f.ValidAt, &f.InvalidAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// SessionExists 本机有没有这个会话（事实的来源会话要按它决定写不写）。
func (d *DB) SessionExists(id string) (bool, error) {
	var one int
	err := d.r[0].QueryRow(`SELECT 1 FROM sessions WHERE id = ?1`, id).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// FactStateOrDefault 事实 state 的缺省口径：空串视同 "active"。
// ImportFact 与 sync --dry 预演共用，避免两套口径漂移（预演说更新、真跑说冲突/重复）。
func FactStateOrDefault(state string) string {
	if state == "" {
		return "active"
	}
	return state
}

// normalizeFactForImport 事实导入的入参归一与校验（ImportFact 与 PreviewFact 共用，
// 防 dry 预演与真跑两套口径再漂移）：claim/subject trim 后必填，project 空串缺省 "*"，
// state 空串缺省 active（FactStateOrDefault）。
func normalizeFactForImport(f Fact) (Fact, error) {
	f.Claim = strings.TrimSpace(f.Claim)
	f.Subject = strings.TrimSpace(f.Subject)
	if f.Claim == "" || f.Subject == "" {
		return f, fmt.Errorf("事实缺 claim 或 subject")
	}
	if f.Project == "" {
		f.Project = "*"
	}
	f.State = FactStateOrDefault(f.State)
	return f, nil
}

// factImportClaim 归一/校验一条事实并按认领键取本机现有行（ImportFact/PreviewFact 共用）。
func (d *DB) factImportClaim(f Fact) (Fact, *Fact, error) {
	f, err := normalizeFactForImport(f)
	if err != nil {
		return f, nil, err
	}
	cur, err := d.FactByClaim(f.Project, f.Subject, f.Claim)
	if err != nil {
		return f, nil, err
	}
	return f, cur, nil
}

// factImportAction 认领命中时对现有事实的处理动作（ImportFact 与 PreviewFact 共用判定）。
type factImportAction int

const (
	factImportInsert factImportAction = iota
	factImportDup
	factImportConflict
	factImportUpdate
)

func factImportActionFor(cur *Fact, state string) factImportAction {
	if cur == nil {
		return factImportInsert
	}
	switch {
	case cur.State == state:
		return factImportDup
	case state == "active":
		// 本机已否定，对端还是 active：**不复活**，交给人裁决。
		return factImportConflict
	default:
		return factImportUpdate
	}
}

// PreviewFact 是 ImportFact 的只读预演（sync import --dry）：入参归一/校验/认领键/
// 处理判定全部与真跑共用同一份（normalizeFactForImport / FactByClaim /
// factImportActionFor），只是不落库。
func (d *DB) PreviewFact(f Fact) (ImportResult, error) {
	f, cur, err := d.factImportClaim(f)
	if err != nil {
		return ImportFailed, err
	}
	switch factImportActionFor(cur, f.State) {
	case factImportDup:
		return ImportDup, nil
	case factImportConflict:
		return ImportConflict, nil
	case factImportUpdate:
		return ImportUpdated, nil
	}
	if f.SessionID != "" {
		ok, err := d.SessionExists(f.SessionID)
		if err != nil {
			return ImportFailed, err
		}
		if !ok {
			return ImportFactDangling, nil
		}
	}
	return ImportNew, nil
}

// ImportFact 导入一条事实（按上面的三条规则）。返回 ImportFactDangling 表示
// "导进来了，但来源会话不在本机、session_id 已置空"。
func (d *DB) ImportFact(f Fact) (ImportResult, error) {
	if d.w == nil {
		return ImportFailed, ErrReadOnly
	}
	f, cur, err := d.factImportClaim(f)
	if err != nil {
		return ImportFailed, err
	}
	claim, subject, state := f.Claim, f.Subject, f.State
	switch factImportActionFor(cur, state) {
	case factImportDup:
		return ImportDup, nil
	case factImportConflict:
		return ImportConflict, nil
	case factImportUpdate:
		// 对端已否定：采纳否定方向（把失效时间也带过来，"那时是什么状态"才查得出）。
		if _, err := d.w.Exec(`UPDATE facts SET state = ?2, invalid_at = ?3 WHERE id = ?1`,
			cur.ID, state, f.InvalidAt); err != nil {
			return ImportFailed, err
		}
		return ImportUpdated, nil
	}
	dangling := false
	if f.SessionID != "" {
		ok, err := d.SessionExists(f.SessionID)
		if err != nil {
			return ImportFailed, err
		}
		if !ok {
			// 置空而不是保留：跨机的会话 id 不可能重合，留着只会让人以为
			// "这条结论在本地有出处"（而且 facts.session_id 是带级联的外键）。
			dangling = true
			f.SessionID = ""
		}
	}
	built := f.BuiltAt
	if built == 0 {
		built = NowMS()
	}
	raw := strings.TrimSpace(f.SubjectRaw)
	if raw == "" {
		raw = subject
	}
	if _, err := d.w.Exec(`INSERT INTO facts(project, subject, subject_raw, claim, state, session_id, event_ids,
		built_at, model, valid_at, invalid_at)
		VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11)`,
		f.Project, FactKey(subject), raw, claim, state, f.SessionID, f.EventIDs, built, f.Model,
		f.ValidAt, f.InvalidAt); err != nil {
		return ImportFailed, err
	}
	if dangling {
		return ImportFactDangling, nil
	}
	return ImportNew, nil
}

// ---- 墓碑（P5①，2027-01-01）：删除传播 ----
//
// 为什么需要：sync 的导入是「只增不删、复活一律不接」（见文件头），于是 A 上 `note rm`
// 删掉的结论，下一次从 C 导回来就复活了。墓碑把「这条被删过」也变成一条可同步的记录：
//
//	A 删（DeleteNote 写墓碑）→ export 带上 kind=tombstone → C import（删本地同条 + 记墓碑）
//	→ A 再 import（同认领键的 note 项被墓碑拦下，不复活、不新增）。

// NoteClaimKey 笔记的跨机认领键：`(project, kind, 正文 hash)`。
//
// 单一口径：写墓碑（DeleteNote）、查墓碑（NoteTombstoned）、导入认领（cmd sync）、
// 导出（TombstonesForSync）全部走它 —— 之前三处各自 trim / 各自归一 project，
// 结果“墓碑拦截键”与“笔记认领键”可能对不上（删了拦不住 / 拦了没删）。
// 返回值 project/kind 已 trim，hash = TombstoneTextHash(text)。
// project 为空时**不**缺省成 "*"：那会把全局墓碑放大到所有项目。
func NoteClaimKey(project, kind, text string) (string, string, string) {
	return strings.TrimSpace(project), strings.TrimSpace(kind), TombstoneTextHash(text)
}

// TombstoneTextHash 墓碑认领键的正文 hash（跨机同口径：双方都走 Normalize+Hash）。
func TombstoneTextHash(text string) string { return Hash(Normalize(strings.TrimSpace(text))) }

// NormalizeNoteProject 笔记 project 的写入口径（与 AddNote 一致）：
// 非 repo 作用域走 project.Normalize；空值落 "*"；scope='repo' 保留仓库根绝对路径。
// 导入侧用它先把 project 归一再算认领键，否则墓碑拦截键与笔记认领键对不上。
func NormalizeNoteProject(projectName, scope string) string {
	p := strings.TrimSpace(projectName)
	if p == "" {
		return "*"
	}
	if scope != "repo" {
		if n := project.Normalize(p); n != "" {
			return n
		}
		return "*"
	}
	return p
}

// tombstoneNoteTx 在事务里为被删笔记写墓碑：只落认领键 hash（正文恒为 ”），
// 删除时间只进不退（旧墓碑不把新的推回去；同认领键重删刷新成最新）。
func tombstoneNoteTx(tx *sql.Tx, projectName, kind, text string, deletedAt int64) error {
	cp, ck, ch := NoteClaimKey(projectName, kind, text)
	if cp == "" {
		return nil // 没有项目维度的认领键不写墓碑（不能放大成 "*"）
	}
	if deletedAt <= 0 {
		deletedAt = NowMS()
	}
	_, err := tx.Exec(`INSERT INTO sync_tombstones(project, kind, text, text_hash, deleted_at)
		VALUES (?1, ?2, '', ?3, ?4)
		ON CONFLICT(project, kind, text_hash) DO UPDATE SET
			text = '',
			deleted_at = MAX(sync_tombstones.deleted_at, excluded.deleted_at)`,
		cp, ck, ch, deletedAt)
	return err
}

// deleteNoteAt 硬删一条笔记 + 写墓碑（同一事务，墓碑只落 hash）；deletedAt<=0 用本机时钟。
// 删除传播要把对端的 deleted_at 原样落下（不落成本地时钟），所以单独开这一层。
func (d *DB) deleteNoteAt(id int64, deletedAt int64) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	var projectName, kind, text string
	err := d.w.QueryRow(`SELECT project, kind, text FROM notes WHERE id = ?1`, id).Scan(&projectName, &kind, &text)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := d.ensureSyncTombstones(); err != nil {
		return false, err
	}
	tx, err := d.w.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM notes WHERE id = ?1`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return n > 0, err
	}
	if err := tombstoneNoteTx(tx, projectName, kind, text, deletedAt); err != nil {
		return false, err
	}
	// 硬删留不下 superseded_by 这种“作废痕迹”，但声明边要留住（关系本身是历史）。
	// 标 stale 而不是删：悬空边保留审计，召回侧靠 stale 过滤。
	if _, err := tx.Exec(`UPDATE note_links SET stale = 1 WHERE (src = ?1 OR dst = ?1) AND origin = 'declared'`, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// queryRower 只需要 QueryRow 的连接（*sql.DB 与 *sql.Tx 都满足）。
type queryRower interface {
	QueryRow(string, ...any) *sql.Row
}

// hasSyncTombstones 库里有没有墓碑表（v26 及以前建的库没有；不是错误，是「还没有墓碑」）。
func hasSyncTombstones(q queryRower) (bool, error) {
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sync_tombstones'`).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ensureSyncTombstones 老库（v26 建的）还没有墓碑表时按 schema.sql 的差集补建一次。
//
// 墓碑表已写进 schema.sql（老库由 repairSchemaRaw 补），这里保留作为写路径的幂等自愈
// （同版本漂移 / 手改库 / 从旧备份恢复时不让 `note rm` 报 no such table）。
// 唯一 schema 真相仍是 schema.sql，这里不重复 DDL。
func (d *DB) ensureSyncTombstones() error {
	ok, err := hasSyncTombstones(d.w)
	if err != nil || ok {
		return err
	}
	_, err = repairSchemaRaw(d.w)
	return err
}

// TombstonesForSync 导出墓碑（since>0 时只导删除时间晚于它的）。
//
// 不导正文（只带 hash）：被删笔记的正文不能因为“删过”反而长期留在
// 同步通道里反复外发 —— 对端用 text_hash 认领即可（NoteTombstoned 也按 hash 查）。
func (d *DB) TombstonesForSync(since int64) ([]SyncTombstone, error) {
	ok, err := hasSyncTombstones(d.R())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil // 老库还没建表 = 还没有墓碑
	}
	q := `SELECT project, kind, text_hash, deleted_at FROM sync_tombstones`
	var args []any
	if since > 0 {
		q += ` WHERE deleted_at > ?`
		args = append(args, since)
	}
	q += ` ORDER BY deleted_at, project, kind, text_hash`
	rows, err := d.R().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncTombstone
	for rows.Next() {
		var t SyncTombstone
		if err := rows.Scan(&t.Project, &t.Kind, &t.TextHash, &t.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// NoteTombstoned 这条笔记（认领键 project/kind/正文）是不是已被墓碑标记删除。
// 导入侧见到 true 就**不新增、不复活**（只在 AddNote 之前调；AddNote 自己会清墓碑）。
func (d *DB) NoteTombstoned(project, kind, text string) (bool, error) {
	ok, err := hasSyncTombstones(d.R())
	if err != nil || !ok {
		return false, err
	}
	cp, ck, ch := NoteClaimKey(project, kind, text)
	if cp == "" {
		return false, nil // 没有项目维度就不匹配墓碑（不能放大成 "*"）
	}
	var one int
	err = d.R().QueryRow(`SELECT 1 FROM sync_tombstones WHERE project = ?1 AND kind = ?2 AND text_hash = ?3 LIMIT 1`,
		cp, ck, ch).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil && one == 1, err
}

// NoteByTextHash 按墓碑认领键 (project, kind, 正文 hash) 找本地笔记（导出侧不带正文时靠它）。
// 注：notes.text 没有 hash 列，只能扫同 project/kind 的行算 hash（笔记量级千条，且只在墓碑导入时跑）。
func (d *DB) NoteByTextHash(project, kind, hash string) (*Note, error) {
	rows, err := d.R().Query(`SELECT id, project, COALESCE(scope,''), COALESCE(kind,''), COALESCE(state,''), text,
		COALESCE(tags_json,''), COALESCE(pinned,0), COALESCE(source_session,''), COALESCE(created_at,0),
		COALESCE(updated_at,0), COALESCE(superseded_by,0), COALESCE(source_foreign,0)
		FROM notes WHERE project = ?1 AND kind = ?2 ORDER BY id`, project, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n Note
		var pinned, sf int
		if err := rows.Scan(&n.ID, &n.Project, &n.Scope, &n.Kind, &n.State, &n.Text, &n.Tags, &pinned,
			&n.SourceSession, &n.CreatedAt, &n.UpdatedAt, &n.SupersededBy, &sf); err != nil {
			return nil, err
		}
		if TombstoneTextHash(n.Text) == hash {
			n.Pinned = pinned == 1
			n.SourceForeign = sf == 1
			return &n, nil
		}
	}
	return nil, rows.Err()
}

// tombstoneClaim 归一化并校验墓碑认领键（ImportTombstone 与 PreviewTombstone 共用，
// 防 dry 预演与真跑两套口径再漂移）。
//
// 认领键可以是 (project, kind, 正文) 或 (project, kind, text_hash) —— 导出侧不导正文。
func tombstoneClaim(t SyncTombstone) (project, kind, hash string, deletedAt int64, err error) {
	text := strings.TrimSpace(t.Text)
	kind = strings.TrimSpace(t.Kind)
	project = strings.TrimSpace(t.Project)
	hash = strings.TrimSpace(t.TextHash)
	if text != "" {
		hash = TombstoneTextHash(text)
	} else if hash == "" {
		return "", "", "", 0, fmt.Errorf("墓碑缺正文或 text_hash")
	}
	if kind == "" {
		return "", "", "", 0, fmt.Errorf("墓碑缺 kind")
	}
	if project == "" {
		return "", "", "", 0, fmt.Errorf("墓碑缺 project（不能缺省成 \"*\"：会把删除放大到所有项目）")
	}
	deletedAt = t.DeletedAt
	if deletedAt <= 0 {
		deletedAt = NowMS()
	}
	return project, kind, hash, deletedAt, nil
}

// tombstoneTarget 删除传播的认领：本地同认领键的笔记。
//
// 有正文先按正文精确匹配；落空再按 hash 认领（与导出侧不带正文同一口径）：本地正文只有
// 空白/大小写差异时精确匹配会漏删。
func (d *DB) tombstoneTarget(project, kind, text, hash string) (*Note, error) {
	if text != "" {
		cur, err := d.NoteByTextKind(project, kind, text)
		if err != nil || cur != nil {
			return cur, err
		}
	}
	return d.NoteByTextHash(project, kind, hash)
}

// PreviewTombstone 是 ImportTombstone 的只读预演（sync import --dry）：校验与认领口径
// 与真跑完全同一份（tombstoneClaim / tombstoneTarget），只是不落库、不删笔记。
//
// 返回值口径同 ImportTombstone：
//   - ImportUpdated：apply=true 且本地有同认领键的笔记（真跑会做删除传播）；
//   - ImportNew：墓碑本地还没有；
//   - ImportDup：墓碑已在（删除时间只前进）。
func (d *DB) PreviewTombstone(t SyncTombstone, apply bool) (ImportResult, error) {
	project, kind, hash, _, err := tombstoneClaim(t)
	if err != nil {
		return ImportFailed, err
	}
	if apply {
		cur, err := d.tombstoneTarget(project, kind, strings.TrimSpace(t.Text), hash)
		if err != nil {
			return ImportFailed, err
		}
		if cur != nil {
			return ImportUpdated, nil
		}
	}
	ok, err := hasSyncTombstones(d.R())
	if err != nil {
		return ImportFailed, err
	}
	if !ok {
		return ImportNew, nil
	}
	var one int
	err = d.R().QueryRow(`SELECT 1 FROM sync_tombstones WHERE project = ?1 AND kind = ?2 AND text_hash = ?3 LIMIT 1`,
		project, kind, hash).Scan(&one)
	if err == sql.ErrNoRows {
		return ImportNew, nil
	}
	if err != nil {
		return ImportFailed, err
	}
	return ImportDup, nil
}

// PreviewNoteRel 是 DeclareNoteRel 的只读预演（sync import --dry）：校验与新建判定
// 与真跑同一份口径（kind 闭集 / 非自指 / evidence 必填 / 两端存在 / 同 (src,dst,kind)
// 是否已存在），只是不落库。返回 true 表示真跑会新建（已存在同边 = 覆盖，不算新建）。
func (d *DB) PreviewNoteRel(r NoteRel) (bool, error) {
	if !ValidNoteDeclRel(r.Kind) {
		return false, fmt.Errorf("关系类型 %q 不合法，可选 %s", r.Kind, strings.Join(NoteDeclRelKinds, "/"))
	}
	if r.Src == r.Dst {
		return false, fmt.Errorf("关系两端是同一篇笔记（#%d），自指没有信息", r.Src)
	}
	if strings.TrimSpace(r.Evidence) == "" {
		return false, fmt.Errorf("声明边必须带证据（--evidence）：没有证据的关系一律不写")
	}
	var n int
	if err := d.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE id IN (?1, ?2)`, r.Src, r.Dst).Scan(&n); err != nil {
		return false, err
	}
	if n != 2 {
		return false, fmt.Errorf("笔记不存在：%s", missingNotes(d, r.Src, r.Dst))
	}
	var one int
	err := d.R().QueryRow(`SELECT 1 FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = ?3`,
		r.Src, r.Dst, r.Kind).Scan(&one)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// ImportTombstone 导入一条墓碑（幂等）：记墓碑；apply=true 时额外做删除传播。
//
// 来源校验（cls-e32b0893）：外部墓碑默认**不**删本地笔记（apply=false）—— 同步通道
// 里任何人塞一条墓碑就能删本机结论，代价太高。默认只记墓碑：后续同认领键的 note 项会被
// NoteTombstoned 拦下（不复活、不新增），本地已有那条留给人裁决（`import --apply-tombstones`
// 显式开启删除传播）。
//
// 删除传播保留对端的 deleted_at（不落成本地时钟）；认领键统一走 NoteClaimKey，
// project 为空直接报错（不能缺省成 "*" 放大删除/拦截范围）。
//
// 返回值：
//   - ImportUpdated：本地有同认领键的笔记且 apply=true，已删（墓碑时间用对端 deleted_at）；
//   - ImportNew：新记了一条墓碑；
//   - ImportDup：墓碑已存在（删除时间只前进，不被更旧的覆盖）。
func (d *DB) ImportTombstone(t SyncTombstone, apply bool) (ImportResult, error) {
	if d.w == nil {
		return ImportFailed, ErrReadOnly
	}
	text := strings.TrimSpace(t.Text)
	project, kind, hash, deletedAt, err := tombstoneClaim(t)
	if err != nil {
		return ImportFailed, err
	}
	if err := d.ensureSyncTombstones(); err != nil {
		return ImportFailed, err
	}
	deleted := false
	if apply {
		// 删除传播：本地还有同认领键的笔记 → 删掉（deleteNoteAt 会写墓碑并刷声明边 stale）。
		cur, err := d.tombstoneTarget(project, kind, text, hash)
		if err != nil {
			return ImportFailed, err
		}
		if cur != nil {
			if ok, err := d.deleteNoteAt(cur.ID, deletedAt); err != nil {
				return ImportFailed, err
			} else if ok {
				deleted = true
			}
		}
	}
	res, err := d.w.Exec(`INSERT INTO sync_tombstones(project, kind, text, text_hash, deleted_at)
		VALUES (?1, ?2, '', ?3, ?4)
		ON CONFLICT(project, kind, text_hash) DO NOTHING`,
		project, kind, hash, deletedAt)
	if err != nil {
		return ImportFailed, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if deleted {
			return ImportUpdated, nil
		}
		return ImportNew, nil
	}
	// 已有墓碑：删除时间只前进（对端时钟漂移时不让更旧的墓碑把新的推回去）。
	if _, err := d.w.Exec(`UPDATE sync_tombstones SET deleted_at = ?4
		WHERE project = ?1 AND kind = ?2 AND text_hash = ?3 AND deleted_at < ?4`,
		project, kind, hash, deletedAt); err != nil {
		return ImportFailed, err
	}
	if deleted {
		return ImportUpdated, nil
	}
	return ImportDup, nil
}

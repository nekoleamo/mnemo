package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// 跨机器同步的读写口。
//
// 同步什么、不同步什么是**产品决定**，不是偷懒：
//
//	✅ notes        结论、约定、坑 —— 重造代价最高（要人重新想一遍）
//	✅ pages        页 + 成员会话 id —— 同理，而且成员 id 在两边都指向"同一段历史"
//	✅ session_queries  合成问 —— 离线生成过一次就够了，另一台机器不该再花一次模型钱
//	❌ events/sessions 原始 transcript —— 几十万条、几百 MB，而它本来就在自己那台机器上
//
// 所以同步的定位是"**记忆的结论层可以搬，原始语料不搬**"。
// 这一点必须写进命令帮助里：用户以为"同步了整个库"却发现召回不全，是最糟的体验。

// SyncItem 一条待同步的记录（NDJSON 一行）。
type SyncItem struct {
	Kind    string     `json:"kind"` // note | page | query
	Note    *Note      `json:"note,omitempty"`
	Page    *Page      `json:"page,omitempty"`
	Query   *SyncQuery `json:"query,omitempty"`
	Origin  string     `json:"origin,omitempty"` // 导出方机器名
	Version int        `json:"v,omitempty"`      // 导出格式版本（当前 1）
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
		COALESCE(source_session,''), created_at, updated_at, COALESCE(superseded_by,0)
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
		if err := rows.Scan(&n.ID, &n.Project, &n.Scope, &n.Kind, &n.State, &n.Text, &n.Tags, &pinned,
			&n.SourceSession, &n.CreatedAt, &n.UpdatedAt, &n.SupersededBy); err != nil {
			return nil, err
		}
		n.Pinned = pinned == 1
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
	var exists int
	if err := d.r[0].QueryRow(`SELECT 1 FROM sessions WHERE id = ?1`, s.SessionID).Scan(&exists); err == sql.ErrNoRows {
		return ImportNoSession, nil
	} else if err != nil {
		return ImportFailed, err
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

// ImportResult 导入一条记录的结果（分三态，便于命令输出说清"为什么没进去"）。
type ImportResult int

const (
	ImportNew       ImportResult = iota // 新导入
	ImportDup                           // 已存在（幂等命中）
	ImportNoSession                     // 会话不在本机（同步不含原始语料）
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
	if strings.TrimSpace(name) == "" {
		return nil
	}
	_, err := d.w.Exec(`INSERT INTO meta(key, value) VALUES('machine', ?1)
		ON CONFLICT(key) DO NOTHING`, name)
	return err
}

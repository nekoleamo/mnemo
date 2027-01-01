package store

import (
	"database/sql"
	"os"
	"strings"
)

// SourceHealth 采集源健康度（对应视图 v_source_health）。
type SourceHealth struct {
	ID        string
	Enabled   bool
	LastOKAt  int64
	LastError string
	ErrAt     int64
	Sessions  int64
	AvgMS     int64
	// CursorJSON 用来核对「游标里记的文件是否还在」
	CursorJSON string
}

// SourceHealthAll 读全部源的健康度。
func (d *DB) SourceHealthAll() ([]SourceHealth, error) {
	rows, err := d.r[0].Query(`SELECT s.id, s.enabled, COALESCE(s.last_ok_at,0), COALESCE(s.last_error,''),
		COALESCE(s.last_error_at,0), COALESCE(s.avg_interval_ms,0), COALESCE(s.cursor_json,'{}'),
		(SELECT COUNT(*) FROM sessions x WHERE x.source_id = s.id)
		FROM sources s ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SourceHealth
	for rows.Next() {
		var h SourceHealth
		var enabled int
		if err := rows.Scan(&h.ID, &enabled, &h.LastOKAt, &h.LastError, &h.ErrAt, &h.AvgMS, &h.CursorJSON, &h.Sessions); err != nil {
			return nil, err
		}
		h.Enabled = enabled == 1
		out = append(out, h)
	}
	return out, rows.Err()
}

// Counts 库内条数（全表 COUNT 在十几万行上是毫秒级，可接受）。
type Counts struct {
	Sessions int64
	Events   int64
	Notes    int64
	Blobs    int64
	// Summary 压缩摘要事件数（kind='summary'）：v26 起 pi compaction / claude isCompactSummary /
	// codex compacted / dsh compaction/summary 统一入库为这个 kind，status 用它对账回填结果。
	// 口径与 Events 一致：只数未删（deleted_at IS NULL）会话里的事件。
	Summary int64
}

// CountsNow 取计数。
func (d *DB) CountsNow() (Counts, error) {
	var c Counts
	for _, q := range []struct {
		sql string
		dst *int64
	}{
		{`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL`, &c.Sessions},
		{`SELECT COUNT(*) FROM events WHERE session_id IN (SELECT id FROM sessions WHERE deleted_at IS NULL)`, &c.Events},
		{`SELECT COUNT(*) FROM notes`, &c.Notes},
		{`SELECT COUNT(*) FROM event_blobs`, &c.Blobs},
		{`SELECT COUNT(*) FROM events WHERE kind = 'summary' AND session_id IN (SELECT id FROM sessions WHERE deleted_at IS NULL)`, &c.Summary},
	} {
		if err := d.r[0].QueryRow(q.sql).Scan(q.dst); err != nil {
			return c, err
		}
	}
	return c, nil
}

// Stat 库文件大小与修改时间。
func (d *DB) Stat() (size int64, modUnix int64, err error) {
	fi, err := os.Stat(d.path)
	if err != nil {
		return 0, 0, err
	}
	return fi.Size(), fi.ModTime().Unix(), nil
}

// MetaGet 读 meta 表的一个键（不存在返回空串）。
func (d *DB) MetaGet(key string) (string, error) {
	var v string
	err := d.r[0].QueryRow(`SELECT value FROM meta WHERE key = ?1`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// Tier 库的档位（默认 base）。base = 零模型；pro = 允许模型（见 internal/tier 的能力表）。
//
// 读失败/空值一律当 base：档位是"允许调模型"的许可证，许可证读不出来时不能默认发证。
func (d *DB) Tier() string {
	v, err := d.MetaGet("tier")
	if err != nil || strings.TrimSpace(v) == "" {
		return "base"
	}
	return strings.ToLower(strings.TrimSpace(v))
}

// SetTier 改档位（只写 meta，不动数据；已有派生数据保持，切回 base 只是不再调用）。
func (d *DB) SetTier(t string) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`INSERT INTO meta(key, value) VALUES('tier', ?1)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, t)
	return err
}

// MetaSet 写一个 meta 键（保鲜时间戳这类"运行状态"用它，不建新表）。
func (d *DB) MetaSet(key, value string) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`INSERT INTO meta(key, value) VALUES(?1, ?2)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// SourcesAll 列出全部采集源（维护入口用：它需要 kind/root，而 SourceHealth 只带健康度）。
func (d *DB) SourcesAll() ([]Source, error) {
	rows, err := d.r[0].Query(`SELECT id, kind, root, enabled FROM sources ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Source
	for rows.Next() {
		var s Source
		var enabled int
		if err := rows.Scan(&s.ID, &s.Kind, &s.Root, &enabled); err != nil {
			return nil, err
		}
		s.Enabled = enabled == 1
		out = append(out, s)
	}
	return out, rows.Err()
}

// SetSourceEnabled 停用/启用一个采集源。
//
// 为什么要这个开关（而不是删源）：源退役（换 harness、不再导出）时，
// 数据要留、游标要留，只是别再让索引/体检去追它 —— doctor 对 enabled=0 的源只说一句"已停用"。
// 删除源行会被 sessions 的外键挡住（历史会话还指着它），所以"停用"才是退役的正确动作。
func (d *DB) SetSourceEnabled(id string, on bool) (bool, error) {
	if d.w == nil {
		return false, ErrReadOnly
	}
	res, err := d.w.Exec(`UPDATE sources SET enabled = ? WHERE id = ?`, boolInt(on), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// TruncatedEvents 统计「正文卡在 inline 上限」的事件数（=长事件的尾巴没进 FTS）。
//
// 为什么值得单独看：`mnemo index --inline-max`（默认 2048 字节）把超长事件的尾巴剥离到
// event_blobs，而召回只用 events.text 的前缀。所以长轮次语料里，答案若在尾巴上，
// 词法路永远看不见它。
//
// ⚠️ 2026-12-01 修：早先这里用 `LENGTH(text) >= inlineMax`，两个错叠在一起 ——
//   - `LENGTH(text)` 对 TEXT 返回**字符数**，而截断是按**字节**（TruncateUTF8）。中文多字节
//     事件永远不会被数进来；
//   - 截断保证 UTF-8 边界，实际留下来的是 inlineMax−1~−3 字节，`>= inlineMax` 连 ASCII 都漏。
//
// 后果：本机报 2100，真实是 **33204**（少报 16 倍），"要不要回填"这个决策的依据一直是错的。
func (d *DB) TruncatedEvents(inlineMax int) (int64, error) {
	if inlineMax <= 0 {
		inlineMax = 2048
	}
	floor := inlineMax - 8
	if floor < 1 {
		floor = 1
	}
	var n int64
	err := d.R().QueryRow(`SELECT COUNT(*) FROM events
		WHERE LENGTH(CAST(text AS BLOB)) >= ?1 AND EXISTS (SELECT 1 FROM event_blobs b WHERE b.event_id = events.id)`,
		floor).Scan(&n)
	return n, err
}

// HasSession 这个会话在本机存在（且没被软删）。
//
// 同步导入要用它区分"来源在别的机器"（正常）与"来源被忘了"（该淘汰）——
// 两者在库里的形状一样，只有问一句才知道。
func (d *DB) HasSession(id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	_, ok := d.ResolveSessionID(id) // 前缀也认：笔记里可能写的是八位短 id
	return ok
}

// ResolveSessionID 把"可能写短的会话 id"补全成完整 id。
//
// 为什么需要：`--session 01a0004f` 是**手敲得动**的形式（八位前缀），历史上有 10 条笔记
// 就是这么写的；而 `sessions.id` 是完整 UUID。`note verify` 用精确匹配查它们，
// 于是把这 10 条报成"来源会话不存在"—— 假 orphan 比漏报更坏：它会让整张清单失去可信度
// （2026-12-04 实测，正好是这条功能自己的第一次真跑）。
//
// 规则：先精确匹配；否则按前缀找，**唯一**才算数（多义前缀宁可不认——认错就把结论挂到别人的会话上）。
func (d *DB) ResolveSessionID(maybeShort string) (string, bool) {
	s := strings.TrimSpace(maybeShort)
	if s == "" {
		return "", false
	}
	var exact int
	if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?1 AND deleted_at IS NULL`, s).Scan(&exact); err == nil && exact > 0 {
		return s, true
	}
	// 前缀匹配：长 id 才补全（太短的前缀会撞上一堆）
	if len(s) < 8 {
		return "", false
	}
	rows, err := d.r[0].Query(`SELECT id FROM sessions WHERE id LIKE ?1 || '%' AND deleted_at IS NULL LIMIT 3`, s)
	if err != nil {
		return "", false
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 1 {
		return ids[0], true
	}
	return "", false
}

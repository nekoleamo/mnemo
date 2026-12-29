package store

import (
	"fmt"
	"strings"
)

// 体积归档（P7，2026-12-26）：
//
// 归档对象只限「失效的结论」——state = rejected / superseded 且 updated_at 早于
// MNEMO_ARCHIVE_DAYS 的笔记；**原始 events / sessions / facts 一律不动**
// （它们是记忆本体，也是重建派生层的原料）。最近 MNEMO_ARCHIVE_KEEP 条失效结论留在主表里
// （人工复查/救回还来得及），更老的才进归档文件，恢复靠 `mnemo archive --restore <file>`。

// ArchiveCandidates 返回可以归档的笔记（按 updated_at 新→旧，跳过最新的 keep 条）。
// days/keep 非法直接报错，不在 store 内部静默改写成默认值（否则调用方打印的仍是原值）。
func (d *DB) ArchiveCandidates(days, keep int) ([]Note, error) {
	if days <= 0 {
		return nil, fmt.Errorf("days 必须 >= 1，拿到 %d", days)
	}
	if keep < 0 {
		return nil, fmt.Errorf("keep 必须 >= 0，拿到 %d", keep)
	}
	cutoff := NowMS() - int64(days)*86400000
	notes, err := d.scanNotes(`SELECT `+noteCols+` FROM notes
		WHERE state IN ('rejected','superseded') AND updated_at < ?
		ORDER BY updated_at DESC, id DESC`, cutoff)
	if err != nil {
		return nil, err
	}
	if keep >= len(notes) {
		return nil, nil
	}
	return notes[keep:], nil
}

// RestoreNote 把归档文件里的一条笔记写回（尽量保留原 id；id 已被占用就分配新 id）。
// 走 notes 表的 INSERT 触发器，FTS/中文索引会自动重建。
func (d *DB) RestoreNote(n Note) (int64, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	text := strings.TrimSpace(n.Text)
	if text == "" {
		return 0, fmt.Errorf("归档笔记缺正文，无法恢复")
	}
	big := NoteBigram(text)
	pinned := 0
	if n.Pinned {
		pinned = 1
	}
	sf := 0
	if n.SourceForeign {
		sf = 1
	}
	project, scope, kind, state := n.Project, n.Scope, n.Kind, n.State
	if project == "" {
		project = "*"
	}
	if scope == "" {
		scope = "local"
	}
	if kind == "" {
		kind = "decision"
	}
	if state == "" {
		state = "rejected"
	}
	created, updated := n.CreatedAt, n.UpdatedAt
	if created == 0 {
		created = NowMS()
	}
	if updated == 0 {
		updated = created
	}
	// superseded_by 只写主表里真存在的目标：悬空引用会被外键挡下（foreign_keys=1），
	// 整条笔记就恢复不了；清成 NULL 至少让它作为一条独立结论活下来。
	var superseded any
	if n.SupersededBy > 0 && d.noteRowExists(n.SupersededBy) {
		superseded = n.SupersededBy
	}
	ins := `INSERT INTO notes(id, project, scope, kind, state, text, text_bigram, tags_json, pinned,
		source_session, created_at, updated_at, superseded_by, prev_text, importance, quote, verified_at, source_foreign)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	try := func(id any) (int64, error) {
		res, err := d.w.Exec(ins, id, project, scope, kind, state, text, big, n.Tags, pinned,
			n.SourceSession, created, updated, superseded, n.PrevText, n.Importance, n.Quote, n.VerifiedAt, sf)
		if err != nil {
			return 0, err
		}
		if n.ID > 0 && id != nil {
			return n.ID, nil
		}
		return res.LastInsertId()
	}
	var id any
	if n.ID > 0 && !d.noteRowExists(n.ID) {
		id = n.ID // 原 id 空着才沿用；已被占用就分配新 id，不覆盖现有笔记
	}
	got, err := try(id)
	if err == nil {
		return got, nil
	}
	// 只有真撞了 notes.id 主键（并发写入抢先占号）才换新 id 重试；
	// 其它错误（外键/只读/盘满…）换 id 也一样失败，重试只会掩盖真因。
	if n.ID > 0 && id != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: notes.id") {
		return try(nil)
	}
	return 0, err
}

// noteRowExists 主表里 id 处是否已有笔记（走写连接，和后面的 INSERT 同一份快照）。
func (d *DB) noteRowExists(id int64) bool {
	var one int
	return d.w.QueryRow(`SELECT 1 FROM notes WHERE id = ?1`, id).Scan(&one) == nil
}

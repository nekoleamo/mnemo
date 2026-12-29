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
	var superseded any
	if n.SupersededBy > 0 {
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
	if n.ID > 0 {
		id = n.ID
	}
	got, err := try(id)
	if err == nil {
		return got, nil
	}
	if n.ID > 0 {
		return try(nil) // id 冲突：不覆盖现有笔记，分配新 id
	}
	return 0, err
}

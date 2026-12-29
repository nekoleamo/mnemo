package store

import "time"

// 会话标题伪文档（v9）：复述类召回用的独立通道的数据源。
//
// 只存标题，理由写在 schema_v9.sql 顶部（实测：加 digest/keywords/正文都不涨反降）。
// 它是**派生表**：随时可以从 sessions.title 重建，DROP 掉也不影响会话记忆。

// RebuildSessionTitles 从 sessions 重建标题伪文档（幂等；返回写入条数）。
//
// 为什么整批重建而不是增量：583 行的量级，重建一次几毫秒；而增量要处理
// "标题变了 / 会话被 forget 了 / 老库升级时表为空"三种情况，出错的代价比省下的几毫秒大。
func (d *DB) RebuildSessionTitles() (int, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	tx, err := d.w.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM session_titles`); err != nil {
		return 0, err
	}
	now := time.Now().UnixMilli()
	rows, err := tx.Query(`SELECT id, COALESCE(title,'') FROM sessions WHERE deleted_at IS NULL`)
	if err != nil {
		return 0, err
	}
	type row struct{ sid, title string }
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.sid, &r.title); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	stmt, err := tx.Prepare(`INSERT INTO session_titles(session_id, title, title_bigram, built_at)
		VALUES (?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	n := 0
	for _, r := range all {
		title := Normalize(r.title)
		if title == "" {
			continue // 没标题的会话进不了这条通道（空文档只会稀释 idf）
		}
		if _, err := stmt.Exec(r.sid, title, Bigrams(title), now); err != nil {
			return n, err
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, nil
}

// TitleCoverage 有标题伪文档的会话数 / 总会话数（doctor 用）。
func (d *DB) TitleCoverage() (with, total int, err error) {
	if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM session_titles`).Scan(&with); err != nil {
		return 0, 0, err
	}
	if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL`).Scan(&total); err != nil {
		return with, 0, err
	}
	return with, total, nil
}

// TitleBuiltAt 上次重建时间（0 = 没建过）。
func (d *DB) TitleBuiltAt() int64 {
	var at int64
	_ = d.r[0].QueryRow(`SELECT COALESCE(MAX(built_at),0) FROM session_titles`).Scan(&at)
	return at
}

// HasSessionTitles 这张表里有没有东西（进程内只查一次，给召回判断"这条通道能不能走"）。
func (d *DB) HasSessionTitles() bool {
	var one int
	if err := d.r[0].QueryRow(`SELECT 1 FROM session_titles LIMIT 1`).Scan(&one); err != nil {
		return false
	}
	return one == 1
}

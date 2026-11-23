package store

import "fmt"

// 外置正文（event_blobs）的规模统计与按龄裁剪。
//
// 为什么需要（2026-11-26 量到）：blobs 占库 81.5 MB / 26.5k 行，而**召回根本不读它** ——
// 召回用 events.text 的 2 KB 前缀，blobs 只服务 `mnemo blob <event-id>` 这一个入口。
// 同时压缩等级没什么油水（实测 default 41% / better 41% / best 39%），唯一有效的杠杆是
// "老事件的完整原文还留着吗" —— 所以做成显式命令，不动默认行为。
//
// 裁剪是**有损**的：删了之后 `mnemo blob` 对老事件会返回"没有外置正文"。
// 但这些原文在源 harness 的会话日志里还在（blobs 是缓存，不是唯一副本）。

// BlobStats 外置正文的规模；olderThanMS > 0 时同时给出"早于该时间点"的部分。
//
// 时间按**事件**的 ts 算，不是按写入时间：重索引会把旧会话重新写一遍，
// 按写入时间裁会把它们当成"新数据"永远留下来。
type BlobStats struct {
	Rows       int64 // 全部 blob 行数
	Bytes      int64 // 全部 blob 压缩后字节
	OldRows    int64 // ts < olderThanMS 的行数
	OldBytes   int64 // ts < olderThanMS 的压缩后字节
	EventsRows int64 // 事件总条数（判断占比用）
}

// BlobStatsOf 统计外置正文规模（olderThanMS=0 时只给总量）。
func (d *DB) BlobStatsOf(olderThanMS int64) (BlobStats, error) {
	var s BlobStats
	err := d.R().QueryRow(`SELECT
		(SELECT COUNT(*) FROM event_blobs),
		(SELECT COALESCE(SUM(LENGTH(data)),0) FROM event_blobs),
		(SELECT COUNT(*) FROM events)
	`).Scan(&s.Rows, &s.Bytes, &s.EventsRows)
	if err != nil {
		return s, err
	}
	if olderThanMS <= 0 {
		return s, nil
	}
	err = d.R().QueryRow(`SELECT COUNT(*), COALESCE(SUM(LENGTH(b.data)),0)
		FROM event_blobs b JOIN events e ON e.id = b.event_id
		WHERE e.ts < ?1`, olderThanMS).Scan(&s.OldRows, &s.OldBytes)
	return s, err
}

// PruneBlobs 删掉 ts 早于 olderThanMS 的外置正文，返回删掉的行数与压缩后字节数。
//
// 只删 event_blobs，**不删事件**（events.text 里的 2 KB 前缀照旧，召回一点不受影响）。
// 删完文件不会立刻变小 —— 要 `mnemo db compact --vacuum` 才把页还给磁盘。
func (d *DB) PruneBlobs(olderThanMS int64) (rows, bytes int64, err error) {
	if d.w == nil {
		return 0, 0, ErrReadOnly
	}
	if olderThanMS <= 0 {
		return 0, 0, fmt.Errorf("裁剪时间点必须 > 0（按事件 ts 算）")
	}
	sel := `SELECT COUNT(*), COALESCE(SUM(LENGTH(b.data)),0)
		FROM event_blobs b JOIN events e ON e.id = b.event_id
		WHERE e.ts < ?1`
	if err := d.R().QueryRow(sel, olderThanMS).Scan(&rows, &bytes); err != nil {
		return 0, 0, err
	}
	if rows == 0 {
		return 0, 0, nil
	}
	del := `DELETE FROM event_blobs WHERE event_id IN (SELECT id FROM events WHERE ts < ?1)`
	res, err := d.w.Exec(del, olderThanMS)
	if err != nil {
		return 0, 0, err
	}
	if n, _ := res.RowsAffected(); n != rows {
		return n, bytes, fmt.Errorf("删了 %d 行，与预算的 %d 行不一致（可能有并发写入）", n, rows)
	}
	return rows, bytes, nil
}

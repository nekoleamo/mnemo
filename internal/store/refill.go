package store

// 长事件回填（T2）：把"正文被 inline 上限截断"的事件从 event_blobs 取回完整原文，
// 截到新的上限后写回 events.text / text_norm，让尾巴**进 FTS**。
//
// 为什么需要（2026-12-01，路线图 §4-T2）：
// `InlineMax`（默认 2048 字节）决定"进 FTS 的部分"，超出的尾巴只留在 event_blobs 里。
// 长轮次语料里答案常落在尾巴上 → 词法路永远看不见它。本机 2100 条事件（0.9%）卡在上限；
// LongMemEval-S 上实测 4096 就能把收益吃满（hit@3 +2、库 +0.2%），8192 以上无额外收益。
//
// 为什么不用"改默认值 + 重建库"：改 `InlineMax` 只影响**新入库**的事件（hash 去重会跳过老事件），
// 而重建整库要重读全部 transcript 并重算派生层。这里只改事件正文与两张索引，
// 不动 hash、不动会话/笔记/页，幂等可重跑（缩短过的行再跑一次会被 `len(next) <= len(old)` 跳过）。
//
// 与 hash 的关系：`InsertEvents` 的 hash 用 `Hash(Normalize(TruncateUTF8(raw, InlineMax)))`。
// 回填**不改 InlineMax**，所以老事件重读仍会算出同一个 hash（不会被当成新事件重复入库）；
// 只有"用户手动把 --inline-max 调到 4096 再索引"这一种组合会产生新 hash，doctor 会在成绩行报口径变了。

import (
	"fmt"
)

// RefillReport 回填结果。
type RefillReport struct {
	Truncated  int64 // 正文看起来卡在旧上限的事件数（SQL 侧粗筛）
	WithBlob   int64 // 其中真的有外置正文、可回填的
	Candidates int64 // 取回后确实能加长的
	Refilled   int64 // 真正写回的条数（dry-run 时恒为 0）
	Skipped    int64 // 取回后并不更长（blob 已被 prune / 本来就完整）
	AddedBytes int64 // events.text 净增字节（dry-run 时为预估值）
}

// RefillInline 把外置正文回填进 events.text（截到 newMax 字节）。apply=false 只统计。
//
// 同步动作（照抄 redact.go 的范式）：
//   - events_fts / events_trgm 由 `events_au` 触发器负责（UPDATE OF text, text_norm）；
//   - events_cjk 是 contentless FTS5、没有触发器 → 必须手动 DELETE + INSERT。
func (d *DB) RefillInline(newMax int, apply bool) (RefillReport, error) {
	var rep RefillReport
	if newMax <= InlineMax {
		return rep, fmt.Errorf("新上限 %d 必须大于当前内联上限 %d（回填只加长，不缩短）", newMax, InlineMax)
	}
	if apply && d.w == nil {
		return rep, ErrReadOnly
	}
	// 粗筛：正文贴着旧上限的行（只有它们可能被截断过）。本机 2100/227997，全量 JOIN 太重。
	// 两个坑都踩过：
	//   - **必须按字节比**：截断是 `TruncateUTF8(text, InlineMax)`（字节），而 SQLite 的 `LENGTH(text)`
	//     对 TEXT 返回**字符数** —— 中文长事件按字符比会全部漏掉（3 字节/字，256 字节只剩 85 个字符）；
	//   - **不能写 `>= InlineMax`**：`TruncateUTF8` 保证 UTF-8 边界，实际留下的是 InlineMax−1~InlineMax−3
	//     字节（实测 256 → 255），所以往下留 8 字节余量。
	floor := InlineMax - 8
	if floor < 1 {
		floor = 1
	}
	rows, err := d.R().Query(`SELECT e.id, LENGTH(CAST(e.text AS BLOB)) FROM events e
		WHERE LENGTH(CAST(e.text AS BLOB)) >= ?1 AND EXISTS (SELECT 1 FROM event_blobs b WHERE b.event_id = e.id)
		ORDER BY e.id`, floor)
	if err != nil {
		return rep, err
	}
	type cand struct {
		id  int64
		len int64
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.len); err != nil {
			rows.Close()
			return rep, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}
	rep.Truncated = int64(len(cands))
	for _, c := range cands {
		full, err := d.BlobText(c.id)
		if err != nil {
			// blob 已被按龄 prune 掉的一部分就是这个形态：跳过，别让整轮回填失败。
			rep.Skipped++
			continue
		}
		rep.WithBlob++
		next := TruncateUTF8(full, newMax)
		if int64(len(next)) <= c.len {
			rep.Skipped++
			continue
		}
		rep.Candidates++
		rep.AddedBytes += int64(len(next)) - c.len
		if !apply {
			continue
		}
		if err := d.refillOne(c.id, next); err != nil {
			return rep, fmt.Errorf("回填事件 %d: %w", c.id, err)
		}
		rep.Refilled++
	}
	return rep, nil
}

// refillOne 写回一条事件：正文 + 归一化列 + contentless 的 cjk 索引。
func (d *DB) refillOne(id int64, text string) error {
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE events SET text=?1, text_norm=?2 WHERE id=?3`, text, Normalize(text), id); err != nil {
		return err
	}
	// contentless FTS5 不支持 UPDATE，也没有触发器 → 先删后插（见 redact.go 同款注释）。
	if _, err := tx.Exec(`DELETE FROM events_cjk WHERE rowid = ?1`, id); err != nil {
		return err
	}
	if bg := Bigrams(Normalize(text)); bg != "" {
		if _, err := tx.Exec(`INSERT INTO events_cjk(rowid, text_bigram) VALUES (?1,?2)`, id, bg); err != nil {
			return err
		}
	}
	return tx.Commit()
}

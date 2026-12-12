package store

import (
	"database/sql"
	"fmt"
	"strconv"
)

// finishTextNorm schema v6 的数据步骤：回填 `events.text_norm`（Go 归一化）并重建两张索引。
//
// 为什么必须在 Go 里做（docs/bench-tuning.md §71）：`text_norm` 的归一化是
// `unicode.ToLower` + 空白折叠 + 去零宽字符，SQLite 侧只有 `lower()`（只折 ASCII）——
// v5 用生成列 `lower(text)` 省了 119 MB，代价是全库 0.17% 的事件（含非 ASCII 大写）
// 与查询侧的归一化不再等价。v6 回滚成实体列，文本必须由 Go 算。
//
// 顺序有讲究：**先回填、再重建索引、最后补建触发器**。
//   - 回填时触发器还没建 → 不会逐行触发索引写（18 万行否则会慢一个数量级）；
//   - 索引在原表上重建，读的是回填后的 text_norm（与查询侧同一口径）；
//   - 触发器最后补（DDL 从 schema.sql 的内存副本里取，不在两处重复写）。
//
// textNormVersion 归一化实现的版本号（改 Normalize 的语义才抬它，与 SchemaVersion 无关）。
const textNormVersion = 6

// 幂等：完成后写 `meta.text_norm_version = textNormVersion`，之后的每次打开直接跳过。
//
// 标记用的是**归一化口径的版本号（6）而不是 SchemaVersion**：这两个数不是一回事。
// 2026-11-27 踩过 —— 把 SchemaVersion 从 6 抬到 7 时，若标记跟着走，所有 v6 库打开都会
// 重跑一遍 22 s 的全量回填（而且结论完全一样）。只有归一化实现本身变了才该抬这个数。
func finishTextNorm(db *sql.DB) error {
	var v string
	_ = db.QueryRow(`SELECT COALESCE((SELECT value FROM meta WHERE key = 'text_norm_version'), '')`).Scan(&v)
	if v == strconv.Itoa(textNormVersion) {
		return nil
	}

	// 1) 分批回填（LIMIT 一批一提交，避免一个巨型事务把 WAL 撑爆）
	const batch = 2000
	for {
		rows, err := db.Query(`SELECT id, text FROM events WHERE text_norm IS NULL LIMIT ` + strconv.Itoa(batch))
		if err != nil {
			return fmt.Errorf("读待回填事件: %w", err)
		}
		type ev struct {
			id   int64
			text string
		}
		var todo []ev
		for rows.Next() {
			var e ev
			if err := rows.Scan(&e.id, &e.text); err != nil {
				rows.Close()
				return err
			}
			todo = append(todo, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(todo) == 0 {
			break
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		upd, err := tx.Prepare(`UPDATE events SET text_norm = ?2 WHERE id = ?1`)
		if err != nil {
			tx.Rollback()
			return err
		}
		for _, e := range todo {
			if _, err := upd.Exec(e.id, Normalize(e.text)); err != nil {
				upd.Close()
				tx.Rollback()
				return fmt.Errorf("回填事件 %d: %w", e.id, err)
			}
		}
		upd.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// 2) 重建两张 external-content 索引（历史索引可能是 lower(text) 口径的）
	if _, err := db.Exec(`INSERT INTO events_fts(events_fts) VALUES('rebuild')`); err != nil {
		return fmt.Errorf("重建 events_fts: %w", err)
	}
	// events_trgm 是**已声明可选**的对象（SlimIndex 会删掉它，内嵌库就是这样）：瘦身库不能
	// 因为这两条硬 SQL 打不开 —— 以前直接报 "清空 events_trgm: no such table"（2026-12-12 审查）。
	// 探不到表与探失败必须分开：探失败就把错抛上去（否则会静默跳过回填，还把版本印记
	// 推进到新值 → 子串索引停在旧归一化口径、永不重试且不报错）。
	trgmOK, terr := hasTrgmTable(db)
	if terr != nil {
		return terr
	}
	if trgmOK {
		if _, err := db.Exec(`INSERT INTO events_trgm(events_trgm) VALUES('delete-all')`); err != nil {
			return fmt.Errorf("清空 events_trgm: %w", err)
		}
		if _, err := db.Exec(`INSERT INTO events_trgm(rowid, text_norm)
			SELECT id, text_norm FROM events WHERE length(text_norm) <= 500 OR kind = 'tool_result'`); err != nil {
			return fmt.Errorf("重灌 events_trgm: %w", err)
		}
	}

	// 3) 补建缺失对象（v6 脚本把触发器丢了，DDL 从 schema.sql 的内存副本取）
	if _, err := repairSchemaRaw(db); err != nil {
		return fmt.Errorf("补建触发器: %w", err)
	}

	if err := setMetaRaw(db, "text_norm_version", strconv.Itoa(textNormVersion)); err != nil {
		return err
	}
	return nil
}

// setMetaRaw 在 *sql.DB 上写一条 meta（ensureSchema 阶段还没有 *DB 包装）。
func setMetaRaw(db *sql.DB, key, value string) error {
	_, err := db.Exec(`INSERT INTO meta(key, value) VALUES (?1, ?2)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

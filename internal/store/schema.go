// Package store 负责 mnemo 的 SQLite 建库、连接与事件读写。
package store

import (
	"database/sql"
	_ "embed"
	"fmt"
)

// SchemaVersion 当前 schema 版本。
//
// **未发布前 squash 过一次**（2026-11-25）：14 个增量迁移文件 + 398 行 switch
// 换成一份完整的 schema.sql。理由是那时项目还没发布（tag v0.0.1、无 remote），
// 而迁移历史里有一半在"建表 → 又删表"（v3/v7/v11），读它的人会被误导。
// 发布之后这条路就走不了了：**从 v1 起，改 schema 必须写新的 schema_vN.sql**。
//
// v14（2026-11-29，v0.1.0 之后的第一版）：文档层 heading/text_rel、实体/提及/关系三表、
// project_raw 回滚三列 —— A/B 两条线共用的一次迁移，只加结构不改数据。
const SchemaVersion = 14

// schemaSQL 建库脚本（完整的最新版 schema，不是增量）。
//
//go:embed schema.sql
var schemaSQL string

//go:embed schema_v2.sql
var schemaV2SQL string

//go:embed schema_v3.sql
var schemaV3SQL string

//go:embed schema_v4.sql
var schemaV4SQL string

//go:embed schema_v5.sql
var schemaV5SQL string

//go:embed schema_v6.sql
var schemaV6SQL string

//go:embed schema_v7.sql
var schemaV7SQL string

//go:embed schema_v8.sql
var schemaV8SQL string

//go:embed schema_v9.sql
var schemaV9SQL string

//go:embed schema_v10.sql
var schemaV10SQL string

//go:embed schema_v11.sql
var schemaV11SQL string

//go:embed schema_v12.sql
var schemaV12SQL string

//go:embed schema_v13.sql
var schemaV13SQL string

//go:embed schema_v14.sql
var schemaV14SQL string

// SchemaSQL 返回建库脚本原文（测试与 init 命令用）。
func SchemaSQL() string { return schemaSQL }

// ensureSchema 空库建最新版；老库按迁移链升级；库比代码新时原样留着。
//
// 三条规则：
//  1. **不自动降级**：库比代码新（user_version > SchemaVersion）时什么都不做 ——
//     用户可能只是临时跑了旧二进制，动它的 schema 比不动更危险；
//  2. **缺脚本要报错**：user_version 在 1..SchemaVersion 之间却没有迁移脚本时明确报错，
//     而不是"看起来打开了、其实少一半表"；
//  3. **迁移前先快照**：真的要改库时先 VACUUM INTO 到 `.backups/`（见 backup.go），
//     快照失败就不迁移 —— 回滚能力是升级的前提。
func ensureSchema(db *sql.DB, dbPath string) error {
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("读 user_version: %w", err)
	}
	if v == 0 {
		if _, err := db.Exec(SchemaSQL()); err != nil {
			return fmt.Errorf("应用 schema: %w", err)
		}
		return nil
	}
	if v > SchemaVersion {
		return nil // 库比代码新：不动它
	}
	// 只有在**版本号确实要变**时才快照：没有任何迁移要跑的老库不该每次打开都付一次 VACUUM。
	//
	// 2026-11-29 修：这里以前是不加判断地调 —— 于是**每次写路径打开**（recall / note ls /
	// fact build / bench eval…）都对整库做一次 `VACUUM INTO`，在 879 MB 的库上每次多 ~1.6 s
	// 并写出 879 MB 的新备份、删掉旧备份。注释写的是对的、代码是错的（这个洞藏了很久，
	// 因为"慢 1.6 秒"看起来像 SQLite 打开大库的正常成本）。
	if v < SchemaVersion {
		if _, err := preMigrationBackup(db, dbPath, v); err != nil {
			return err
		}
	}
	for ; v < SchemaVersion; v++ {
		// 加列必须在**用到它的那一步之前**（v12 的 SQL 要拿 valid_at 回填），而 SQLite
		// 没有 ADD COLUMN IF NOT EXISTS —— 所以每一步前面都幂等地补一次（表不存在就跳过）。
		if err := ensureColumnSteps(db, v+1); err != nil {
			return err
		}
		stmt := MigrationSQL(v)
		if stmt == "" {
			return fmt.Errorf("缺少 v%d → v%d 的迁移脚本（schema 改了却没写迁移）", v, v+1)
		}
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("迁移 v%d→v%d: %w", v, v+1, err)
		}
	}
	// v8 的加列在 Go 里（SQLite 没有 ADD COLUMN IF NOT EXISTS，见 schema_v8.sql 顶部）。
	if err := ensureCardLead(db); err != nil {
		return fmt.Errorf("v8 加 cards.lead: %w", err)
	}

	// v6 的数据步骤在 Go 里（text_norm 必须用 unicode 归一化，SQL 做不到）。
	// 幂等：完成后写 meta.text_norm_version，后续打开直接跳过。
	if err := finishTextNorm(db); err != nil {
		return fmt.Errorf("v6 回填 text_norm: %w", err)
	}
	return nil
}

// ensureColumnSteps 跑到第 to 版为止的**Go 侧幂等加列**（SQL 迁移脚本依赖它们先就位）。
//
// 为什么单独抽出来：迁移用例（migrate_release_test 的幂等回放）也必须走同一套前置，
// 以前那里手抄了一份 `ensureV12Columns` —— 加 v13/v14 时漏改就是"测试通过、真库炸"。
func ensureColumnSteps(db *sql.DB, to int) error {
	if to >= 12 {
		if err := ensureV12Columns(db); err != nil {
			return err
		}
	}
	if to >= 13 {
		if err := ensureV13Columns(db); err != nil {
			return err
		}
	}
	if to >= 14 {
		if err := ensureV14Columns(db); err != nil {
			return err
		}
	}
	return nil
}

// ensureV14Columns v14 的五处加列：A1 的文档层两列 + B0 的三张回滚列。
//
// 必须在 schema_v14.sql 之前跑完 —— 重建的 doc_chunks_fts 直接用 heading/text_rel 当列名，
// 缺列会在 `rebuild` 那一步报 `no such column`（升级失败而不是静默降级，这点是对的）。
func ensureV14Columns(db *sql.DB) error {
	for _, c := range []struct{ table, column, ddl string }{
		{"doc_chunks", "heading", `ALTER TABLE doc_chunks ADD COLUMN heading TEXT NOT NULL DEFAULT ''`},
		{"doc_chunks", "text_rel", `ALTER TABLE doc_chunks ADD COLUMN text_rel TEXT NOT NULL DEFAULT ''`},
		{"facts", "project_raw", `ALTER TABLE facts ADD COLUMN project_raw TEXT`},
		{"notes", "project_raw", `ALTER TABLE notes ADD COLUMN project_raw TEXT`},
		{"cards", "project_raw", `ALTER TABLE cards ADD COLUMN project_raw TEXT`},
	} {
		if !tableExists(db, c.table) {
			continue
		}
		if err := ensureColumn(db, c.table, c.column, c.ddl); err != nil {
			return fmt.Errorf("v14 加 %s.%s: %w", c.table, c.column, err)
		}
	}
	return nil
}

// ensureV12Columns v12 的三处加列（表不存在或已有列都跳过 —— 迁移脚本自己会建表）。
func ensureV12Columns(db *sql.DB) error {
	for _, c := range []struct{ table, column, ddl string }{
		{"facts", "valid_at", `ALTER TABLE facts ADD COLUMN valid_at INTEGER NOT NULL DEFAULT 0`},
		{"facts", "invalid_at", `ALTER TABLE facts ADD COLUMN invalid_at INTEGER NOT NULL DEFAULT 0`},
		{"notes", "importance", `ALTER TABLE notes ADD COLUMN importance REAL NOT NULL DEFAULT 0.5`},
	} {
		if !tableExists(db, c.table) {
			continue
		}
		if err := ensureColumn(db, c.table, c.column, c.ddl); err != nil {
			return fmt.Errorf("v12 加 %s.%s: %w", c.table, c.column, err)
		}
	}
	return nil
}

// ensureV13Columns v13 的加列：sessions.facts_at（事实层"这轮跑过了"的标记）。
//
// 加完顺手回填"已经产出过事实的会话"：不回填的话升级后它们会全部掉回待处理，
// 等于让用户白花几小时重跑一遍（384 个会话的事实层就是这个量级）。
func ensureV13Columns(db *sql.DB) error {
	if !tableExists(db, "sessions") {
		return nil
	}
	if err := ensureColumn(db, "sessions", "facts_at",
		`ALTER TABLE sessions ADD COLUMN facts_at INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if !tableExists(db, "facts") {
		return nil
	}
	_, err := db.Exec(`UPDATE sessions SET facts_at = (SELECT MIN(f.built_at) FROM facts f WHERE f.session_id = sessions.id)
		WHERE COALESCE(facts_at, 0) = 0 AND EXISTS (SELECT 1 FROM facts f WHERE f.session_id = sessions.id)`)
	return err
}

func tableExists(db *sql.DB, name string) bool {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?1`, name).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// ensureColumn 幂等加列（表已有该列就跳过）。
//
// 为什么不放在 .sql 里：SQLite 没有 ADD COLUMN IF NOT EXISTS，而"表已有列、user_version 还是旧的"
// 这种状态真实存在（测试 fixture、手改过库、从备份恢复）。纯 SQL 会直接报 duplicate column。
func ensureColumn(db *sql.DB, table, column, ddl string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(ddl)
	return err
}

// ensureCardLead v8 的 DDL：cards 加 lead 列（幂等，已有就跳过）。
//
// 为什么不在 schema_v8.sql 里：SQLite 没有 `ADD COLUMN IF NOT EXISTS`，而测试（与真实的老库升级）
// 存在"表已经有这一列、版本号还是旧的"这种状态 —— 纯 SQL 会直接报 duplicate column。
func ensureCardLead(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(cards)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == "lead" {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(`ALTER TABLE cards ADD COLUMN lead TEXT NOT NULL DEFAULT ''`)
	return err
}

// MigrationSQL 返回从 v 升到 v+1 的迁移脚本（没有则返回空）。
//
// 约定（每次改 schema 都一样）：
//  1. 新写一个 `schema_vN.sql`，**它必须自己写 `PRAGMA user_version = N`** ——
//     ensureSchema 的循环只按本地变量推进，不读库里的值，漏写就会导致每次打开都重跑迁移；
//  2. 同一次改动还要更新 `schema.sql`（新建库直接落到最新版）与 `SchemaVersion`；
//  3. 迁移只做**增量**（不能依赖 schema.sql 的 drop-and-create 行为）。
func MigrationSQL(v int) string {
	switch v {
	case 1:
		return schemaV2SQL
	case 2:
		return schemaV3SQL
	case 3:
		return schemaV4SQL
	case 4:
		return schemaV5SQL
	case 5:
		return schemaV6SQL
	case 6:
		return schemaV7SQL
	case 7:
		return schemaV8SQL
	case 8:
		return schemaV9SQL
	case 9:
		return schemaV10SQL
	case 10:
		return schemaV11SQL
	case 11:
		return schemaV12SQL
	case 12:
		return schemaV13SQL
	case 13:
		return schemaV14SQL
	}
	return ""
}

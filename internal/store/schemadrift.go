package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// SchemaObject schema.sql 声明的一个对象（表 / 视图 / 索引 / 触发器）。
type SchemaObject struct {
	Type string // table | view | index | trigger
	Name string
	SQL  string
}

// objectRank 建对象顺序：表 → 视图 → 索引 → 触发器（后三类都依赖表）。
func objectRank(t string) int {
	switch t {
	case "table":
		return 1
	case "view":
		return 2
	case "index":
		return 3
	default:
		return 4
	}
}

// SchemaObjects 读出 schema.sql 声明的**全部**对象。
//
// 做法是把它应用到一次性的内存库，再问 sqlite_master —— 比正则解析 SQL 可靠
// （FTS5 的影子表、WITHOUT ROWID、生成列全由 SQLite 自己展开）。
// FTS5 的影子表（`'_data'`/`'events_fts_idx'`…）会被跳过：它们的建表语句里表名是带引号的，
// 手写建它们只会把索引搞坏（建虚拟表时会自动生成）。
func SchemaObjects() ([]SchemaObject, error) {
	mem, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer mem.Close()
	mem.SetMaxOpenConns(1)
	if _, err := mem.Exec(schemaSQL); err != nil {
		return nil, fmt.Errorf("在内存库里应用 schema.sql: %w", err)
	}
	rows, err := mem.Query(`SELECT type, name, COALESCE(sql,'') FROM sqlite_master
		WHERE name NOT LIKE 'sqlite\_%' ESCAPE '\' AND sql IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SchemaObject
	for rows.Next() {
		var o SchemaObject
		if err := rows.Scan(&o.Type, &o.Name, &o.SQL); err != nil {
			return nil, err
		}
		if isShadowTable(o) {
			continue
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 按依赖顺序排（建的时候要用）
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && objectRank(out[j].Type) < objectRank(out[j-1].Type); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// isShadowTable FTS5 的影子表：建表语句里表名是单引号包起来的。
func isShadowTable(o SchemaObject) bool {
	if o.Type != "table" {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(o.SQL), "CREATE TABLE '")
}

// MissingObjects 目标库里 missing 了 schema.sql 声明的哪些对象。
//
// 为什么需要它（2026-11-26 的事故）：`session_vectors` 这张表在真库里**不存在**，
// 而 `tier=pro` 的英文召回完全依赖它 —— en-80 从 43/51/54 掉到 7/14/20（比 base 还差），
// doctor 却报"0 问题"。根因是迁移链只升级**已有**对象，从不补 `schema.sql` 后来新增的对象，
// 而 schema.sql 与迁移链的漂移没有任何检查。
func (d *DB) MissingObjects() ([]SchemaObject, error) {
	return missingObjectsRaw(d.R())
}

// missingObjectsRaw 同上，但吃任意连接（ensureSchema 阶段只有 *sql.DB）。
func missingObjectsRaw(q interface {
	Query(string, ...any) (*sql.Rows, error)
}) ([]SchemaObject, error) {
	all, err := SchemaObjects()
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	rows, err := q.Query(`SELECT type, name FROM sqlite_master`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t, n string
		if err := rows.Scan(&t, &n); err != nil {
			return nil, err
		}
		have[t+"|"+n] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var miss []SchemaObject
	slim := hasMetaRaw(q, slimMarkerKey)
	for _, o := range all {
		if slim {
			// 瘦身库（index_slim=1）：events_trgm 是**故意**没有的，不是缺——补回来只会得到一张
			// 永远不再被喂的空表（HasTrgm 翻 true、体积收益消失且不报错）。
			if o.Name == "events_trgm" {
				continue
			}
			// 三条事件触发器要用**瘦身版**补：原版 SQL 里有 `INSERT INTO events_trgm`，
			// 装回去之后每次事件写入都报 `no such table: events_trgm`（2026-12-12 审查）。
			if ddl, ok := slimTriggersByName[o.Name]; ok && o.Type == "trigger" {
				o.SQL = ddl
			}
		}
		if !have[o.Type+"|"+o.Name] {
			miss = append(miss, o)
		}
	}
	return miss, nil
}

// hasMetaRaw 读一个 meta 开关（库还没建表/查询失败一律当"没开"）。
func hasMetaRaw(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, key string) bool {
	rows, err := q.Query(`SELECT value FROM meta WHERE key = ?1`, key)
	if err != nil {
		return false
	}
	defer rows.Close()
	if !rows.Next() {
		return false
	}
	var v string
	if rows.Scan(&v) != nil {
		return false
	}
	return v == "1"
}

// RepairSchema 把 schema.sql 里声明、但目标库缺失的对象补建出来，返回补了哪些。
//
// 只做"补缺"，不改已有对象（列级漂移不在这里：那要重建表，风险不是一个量级）。
// 顺序由 SchemaObjects 保证（表 → 视图 → 索引 → 触发器）。
func (d *DB) RepairSchema() ([]SchemaObject, error) {
	if d.w == nil {
		return nil, ErrReadOnly
	}
	return repairSchemaRaw(d.w)
}

// repairSchemaRaw 补建缺失对象（吃 *sql.DB，ensureSchema 阶段也能用）。
func repairSchemaRaw(db *sql.DB) ([]SchemaObject, error) {
	miss, err := missingObjectsRaw(db)
	if err != nil {
		return nil, err
	}
	if len(miss) == 0 {
		return nil, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	done := make([]SchemaObject, 0, len(miss))
	for _, o := range miss {
		if _, err := tx.Exec(o.SQL); err != nil {
			return done, fmt.Errorf("补建 %s %s: %w", o.Type, o.Name, err)
		}
		done = append(done, o)
	}
	if err := tx.Commit(); err != nil {
		return done, err
	}
	return done, nil
}

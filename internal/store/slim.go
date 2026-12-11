package store

import (
	"fmt"
)

// slimDDL 把 events_trgm 那一套(虚拟表 + 三条触发器里的 trgm 语句)换成只维护 events_fts 的版本。
//
// 为什么要它:内嵌方(gah)只用中文/英文的词法召回,cjk(bigram) + fts 已经覆盖;
// events_trgm 在实测全库里占 234 MiB / 19.2%,而且每条事件写入要为它多切一遍三元组。
// 用户自己的库不适用这条路径(它有 needles/xling 评测在守 trgm 的召回收益),所以做成
// **显式选择**,不是默认。
//
// 实现方式:先删触发器,再删虚拟表,最后按去掉 trgm 语句的样子重建三条触发器 ——
// 顺序不能反(触发器在表消失后仍会尝试写它,插入会直接失败)。
const slimDrops = `
DROP TRIGGER IF EXISTS events_ai;
DROP TRIGGER IF EXISTS events_ad;
DROP TRIGGER IF EXISTS events_au;
DROP TABLE IF EXISTS events_trgm;
`

// slimTriggers 与 schema.sql 里的三条触发器逐句对应,只是去掉 trgm 的 INSERT。
const slimTriggers = `
CREATE TRIGGER events_ai AFTER INSERT ON events BEGIN
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
END;
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
END;
CREATE TRIGGER events_au AFTER UPDATE OF text, text_norm ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
END;
`

// SlimIndex 删掉 events_trgm 与它的触发器,只留 events_fts + events_cjk(幂等)。
//
// 调用方必须在**每次**打开这个库之后调(或在建库那一次调),否则 schemas 会随版本修复
// 被 repairSchemaRaw 补回来 —— gah 侧在 memostore.Open 里统一调。
func (d *DB) SlimIndex() error {
	if d.ro || d.w == nil {
		return fmt.Errorf("SlimIndex: 需要读写连接")
	}
	if _, err := d.w.Exec(slimDrops); err != nil {
		return fmt.Errorf("SlimIndex 删 trgm 对象: %w", err)
	}
	if _, err := d.w.Exec(slimTriggers); err != nil {
		return fmt.Errorf("SlimIndex 重建触发器: %w", err)
	}
	// 让 FTS5 表结构自检一次:漏了触发器在这里就会炸,而不是等第一次写入才炸。
	if _, err := d.w.Exec("INSERT INTO events_fts(events_fts) VALUES('integrity-check')"); err != nil {
		return fmt.Errorf("SlimIndex 后 integrity-check: %w", err)
	}
	return nil
}

// HasTrgm 报告 events_trgm 是否还在(测试与 doctor 用)。
func (d *DB) HasTrgm() bool {
	var n int
	q := d.R()
	if q == nil {
		return false
	}
	if err := q.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='events_trgm'").Scan(&n); err != nil {
		return false
	}
	return n > 0
}

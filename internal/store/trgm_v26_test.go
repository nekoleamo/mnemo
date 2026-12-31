package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// v25 时代的三条触发器（谓词只有 ≤500 ∪ tool_result）。
const oldTrgmTriggers = `
DROP TRIGGER IF EXISTS events_ai;
DROP TRIGGER IF EXISTS events_ad;
DROP TRIGGER IF EXISTS events_au;
CREATE TRIGGER events_ai AFTER INSERT ON events BEGIN
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind = 'tool_result';
END;
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind = 'tool_result';
END;
CREATE TRIGGER events_au AFTER UPDATE OF text, text_norm ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind = 'tool_result';
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind = 'tool_result';
END;
`

// TestMigrationV26RebuildsTrgmPredicate 守 v26 的迁移：旧库的触发器定义不会自己变
// （repairSchemaRaw 只补缺），必须靠 rebuildTrgmV26 重灌 —— 否则历史长 summary 永远不在子串索引里。
func TestMigrationV26RebuildsTrgmPredicate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v25.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 把库退回 v25 的形状：旧触发器 + 版本号 25 + 去掉 v26 标记，并插一条 >500 字的 summary
	// （旧谓词不会索引它）。
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(oldTrgmTriggers); err != nil {
		t.Fatalf("装回 v25 触发器: %v", err)
	}
	if _, err := raw.Exec(`DELETE FROM meta WHERE key='trgm_summary_v26';
		UPDATE meta SET value='25' WHERE key='schema_version';
		PRAGMA user_version=25;`); err != nil {
		t.Fatal(err)
	}
	longSummary := strings.Repeat("摘", 600)
	if _, err := raw.Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('s1', 1, 1, 'system', 'summary', ?1, ?1, 'h-summary-v26')`, longSummary); err != nil {
		t.Fatalf("写旧库 summary 事件: %v", err)
	}
	var idx int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM events_trgm_docsize WHERE id = (SELECT id FROM events WHERE hash='h-summary-v26')`).Scan(&idx); err != nil {
		t.Fatal(err)
	}
	if idx != 0 {
		t.Fatal("前置条件不成立：旧谓词不该把长 summary 索引进去")
	}
	raw.Close()

	// 重新 Open → ensureSchema 走 25→26 迁移
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("升级打开失败: %v", err)
	}
	defer db2.Close()
	var v int
	if err := db2.R().QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != SchemaVersion {
		t.Fatalf("user_version = %d，期望 %d", v, SchemaVersion)
	}
	var trig string
	if err := db2.R().QueryRow(`SELECT sql FROM sqlite_master WHERE type='trigger' AND name='events_ai'`).Scan(&trig); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(trig, trgmWhere("new.text_norm", "new.kind")) {
		t.Fatalf("迁移后 events_ai 仍是旧谓词：%s", trig)
	}
	var id int64
	if err := db2.R().QueryRow(`SELECT id FROM events WHERE hash='h-summary-v26'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if !trgmHas(t, db2, id) {
		t.Fatal("迁移后长 summary 应进子串索引（rebuildTrgmV26 没重灌）")
	}
	if v, err := db2.MetaGet("trgm_summary_v26"); err != nil || v != "1" {
		t.Fatalf("meta.trgm_summary_v26 = %q err=%v，期望 1", v, err)
	}
	miss, err := db2.MissingObjects()
	if err != nil {
		t.Fatal(err)
	}
	if len(miss) > 0 {
		t.Fatalf("迁移后 MissingObjects 应归零：%v", miss)
	}
}

// TestRebuildTrgmV26SkipsSlimLibrary 瘦身库（没有 events_trgm）迁移不炸，且触发器保持瘦身版。
func TestRebuildTrgmV26SkipsSlimLibrary(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "slim.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SlimIndex(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`DELETE FROM meta WHERE key='trgm_summary_v26'`); err != nil {
		t.Fatal(err)
	}
	if err := rebuildTrgmV26(db.W()); err != nil {
		t.Fatalf("瘦身库重建 trgm 谓词失败：%v", err)
	}
	has, err := db.HasTrgm()
	if err != nil {
		t.Fatal(err)
	}
	if has {
		t.Fatal("瘦身库不该被补回 events_trgm")
	}
	intact, err := slimShapeIntact(db.W())
	if err != nil || !intact {
		t.Fatalf("瘦身触发器形状被破坏: intact=%v err=%v", intact, err)
	}
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "system", Kind: "summary", Text: "瘦身库也能写摘要"}}); err != nil {
		t.Fatalf("瘦身库写入摘要报错（触发器装回了 trgm 版？）：%v", err)
	}
}

package store

import (
	"path/filepath"
	"testing"
)

// TestSlimIndex 瘦身索引:events_trgm 消失、写入仍可用、fts/cjk 仍能召回。
//
// 反向验证(做过):把 slimTriggers 里去掉 trgm 的三条触发器还原成 schema.sql 原版
// (仍然 INSERT events_trgm) ⇒ 插入直接报 "no such table: events_trgm",本条转红。
func TestSlimIndex(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "slim.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if !db.HasTrgm() {
		t.Fatal("默认 schema 应带 events_trgm(否则这条用例测不到东西)")
	}
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("SlimIndex: %v", err)
	}
	if db.HasTrgm() {
		t.Fatal("瘦身后不该再有 events_trgm")
	}
	// 写入路径必须照常(触发器已按无 trgm 版本重建)
	if err := db.UpsertSource(Source{ID: "t", Kind: "harness", Root: t.TempDir()}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "t", StartedAt: NowMS()}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	if _, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TS: NowMS(), Role: "user", Kind: "message", Text: "沙箱校验为什么不生效"},
	}); err != nil {
		t.Fatalf("瘦身后写入失败: %v", err)
	}
	// 词法路仍可查(SQL 直验,不经过 retrieve):
	// 中文走 events_cjk(bigram 预切),英文走 events_fts(unicode61 不切中文,所以别拿中文去 MATCH fts)。
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_cjk WHERE text_bigram MATCH ?`, `"`+Bigrams("沙箱校验")+`"`).Scan(&n); err != nil {
		t.Fatalf("cjk 查询: %v", err)
	}
	if n == 0 {
		t.Fatalf("瘦身后 cjk 应仍能命中(events=%d cjk=%d)", count(t, db, "events"), count(t, db, "events_cjk"))
	}
	// 幂等:再调一次不报错
	if err := db.SlimIndex(); err != nil {
		t.Fatalf("二次 SlimIndex: %v", err)
	}
	// 只读句柄拒绝
	ro, err := OpenRead(db.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.SlimIndex(); err == nil {
		t.Fatal("只读句柄应拒绝 SlimIndex")
	}
}

func count(t *testing.T, db *DB, table string) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

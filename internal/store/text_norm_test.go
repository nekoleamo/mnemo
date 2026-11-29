package store

import (
	"strings"
	"testing"
)

// 这一组守的是 schema v6：**`events.text_norm` 是实体列，由 Go 的 Normalize 生成**（§71 回滚记录）。
//
// 为什么回滚：v5 用虚拟生成列 `lower(text)` 省了 119 MB，但 SQLite 的 lower() 只折 ASCII，
// 而 Go 的 unicode.ToLower 会折非 ASCII 大写 —— 全库 0.17% 的事件（307 条）落在差集里。
// 按"只在保证质量的前提下压缩"的口径，宁可多花这 119 MB。

// textNormHidden 生成列的 hidden 值：0=普通列，2=VIRTUAL，3=STORED。
func textNormHidden(t *testing.T, db *DB) int {
	t.Helper()
	var hidden int
	if err := db.R().QueryRow(`SELECT "hidden" FROM pragma_table_xinfo('events') WHERE name = 'text_norm'`).
		Scan(&hidden); err != nil {
		t.Fatalf("读 events.text_norm 的 hidden 失败：%v", err)
	}
	return hidden
}

// TestTextNormIsPlainColumn v6 起它是普通列；生成列那套（hidden=2）不许回来。
func TestTextNormIsPlainColumn(t *testing.T) {
	db := newEventTestDB(t) // 带一个 s1 会话（events 有外键）
	if got := textNormHidden(t, db); got != 0 {
		t.Fatalf("text_norm 应是普通列（hidden=0），实际 hidden=%d", got)
	}
	// 非 ASCII 大写：Go 归一化会折成小写，写路径必须真的写进去
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 1, TS: 1,
		Role: "assistant", Kind: "turn", Text: "Привет ÉCOLE Straße"}}); err != nil {
		t.Fatalf("写事件: %v", err)
	}
	var norm string
	if err := db.R().QueryRow(`SELECT text_norm FROM events WHERE session_id='s1'`).Scan(&norm); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(norm, "привет") || !strings.Contains(norm, "école") {
		t.Fatalf("非 ASCII 大写没被折成小写（%q）—— 这正是 v5 生成列做不到的那点", norm)
	}
	// FTS 与子串索引必须按同一口径：用归一化后的小写词能查到
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH 'привет'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("FTS 里查不到归一化后的小写词（索引与 text_norm 口径不一致）")
	}
}

// TestUpdateTextRefreshesIndexes 改 text → text_norm 与两张索引都必须跟着换词（打码走这条路）。
func TestUpdateTextRefreshesIndexes(t *testing.T) {
	db := newEventTestDB(t)
	id := insertEvent(t, db, "s1", "turn", "Hello 沙箱构建 failed")

	ftsHits := func(word string) int {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH ?1`, word).Scan(&n); err != nil {
			t.Fatalf("查 fts(%s): %v", word, err)
		}
		return n
	}
	if ftsHits("hello") == 0 {
		t.Fatal("前提没造好：hello 应能命中")
	}
	if trgmContains(t, db, "沙箱构建") == 0 {
		t.Fatal("前提没造好：中文子串应能命中")
	}

	// 打码走的是"同时改 text 与 text_norm"（实体列，两个都得写）
	if _, err := db.W().Exec(`UPDATE events SET text = ?1, text_norm = ?2 WHERE id = ?3`,
		"Goodbye 构建成功", Normalize("Goodbye 构建成功"), id); err != nil {
		t.Fatal(err)
	}
	if ftsHits("hello") != 0 {
		t.Fatal("改掉原文后 FTS 里还能查到旧词（触发器没监听 text/text_norm）")
	}
	if ftsHits("goodbye") == 0 {
		t.Fatal("新词没进 FTS")
	}
	if trgmContains(t, db, "沙箱构") != 0 || trgmContains(t, db, "构建成") == 0 {
		t.Fatal("子串索引没跟着换（旧词还在 / 新词没进）")
	}
	trgmIntegrityOk(t, db)
	if _, err := db.W().Exec(`INSERT INTO events_fts(events_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("fts integrity-check 失败：%v", err)
	}
}

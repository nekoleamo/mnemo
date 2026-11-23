package store

import (
	"strings"
	"testing"
)

// TestPruneBlobsByAge 只删"老事件"的外置正文：事件本身、召回用的前缀、新 blob 都不许动。
//
// 为什么要这条：blobs 占库可观（本机 81 MB / 26.5k 行）而召回根本不读它，
// 唯一的回收手段就是按龄裁剪 —— 但裁剪时间点必须按**事件的 ts** 算，不是写入时间
// （重索引会把旧会话重新写一遍，按写入时间裁会把它们当成新数据永远留下来）。
func TestPruneBlobsByAge(t *testing.T) {
	db := newEventTestDB(t)
	// 两个会话：老事件 ts=1000，新事件 ts=10_000；都写超长正文 → 都会外置
	oldID := insertLongEvent(t, db, "s1", 1000)
	newID := insertLongEvent(t, db, "s2", 10000)

	st, err := db.BlobStatsOf(5000)
	if err != nil {
		t.Fatal(err)
	}
	if st.Rows != 2 || st.OldRows != 1 || st.OldBytes == 0 {
		t.Fatalf("统计不对：%+v", st)
	}

	rows, bytes, err := db.PruneBlobs(5000)
	if err != nil {
		t.Fatal(err)
	}
	if rows != 1 || bytes == 0 {
		t.Fatalf("应删 1 行：rows=%d bytes=%d", rows, bytes)
	}
	if hasBlob(t, db, oldID) {
		t.Fatal("老事件的 blob 应被删")
	}
	if !hasBlob(t, db, newID) {
		t.Fatal("新事件的 blob 不该动")
	}
	// 事件与召回用的前缀都必须还在
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("裁剪不该删事件，实际只剩 %d 条", n)
	}
	if got := trgmContains(t, db, "长正文第"); got == 0 {
		t.Fatal("召回用的前缀不该受影响")
	}
	// 幂等：再裁一次零收益
	if rows, _, err := db.PruneBlobs(5000); err != nil || rows != 0 {
		t.Fatalf("第二次应零收益：rows=%d err=%v", rows, err)
	}
}

// insertLongEvent 写一条超过内联上限的事件（会自动外置到 event_blobs）。
func insertLongEvent(t *testing.T, db *DB, sid string, ts int64) int64 {
	t.Helper()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: sid, SourceID: "pi", Harness: "pi", StartedAt: ts}); err != nil {
		t.Fatal(err)
	}
	text := "长正文第 " + sid + strings.Repeat("x", InlineMax+100)
	if _, err := db.InsertEvents([]EventRow{{SessionID: sid, TurnIdx: 1, TS: ts, Role: "tool", Kind: "tool_result", Text: text}}); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := db.R().QueryRow(`SELECT id FROM events WHERE session_id = ?1`, sid).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func hasBlob(t *testing.T, db *DB, id int64) bool {
	t.Helper()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM event_blobs WHERE event_id = ?1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

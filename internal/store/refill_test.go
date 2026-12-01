package store

import (
	"strings"
	"testing"
)

// TestRefillInline 长事件回填：尾巴从 event_blobs 取回写进 events.text，
// 并同步三张索引（fts/trgm 走触发器、contentless 的 cjk 要手写）。
func TestRefillInline(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "r1")

	// 把内联上限临时压小，省得造 2 KB 以上的正文；结束时恢复（包级变量）。
	old := InlineMax
	InlineMax = 256
	t.Cleanup(func() { InlineMax = old })

	// 正文 1 KB：前 256 字节是填充，尾巴上有一个只出现在末尾的标记词。
	head := strings.Repeat("填充内容。", 40)                 // ~500 B
	tail := "尾巴标记 zzrefillmarker 只在截断后丢掉的那一半里"
	full := head + tail
	if len(full) <= InlineMax {
		t.Fatalf("用例前提不成立: %d ≤ %d", len(full), InlineMax)
	}
	if _, err := db.InsertEvents([]EventRow{
		{SessionID: "r1", TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn", Text: full},
	}); err != nil {
		t.Fatal(err)
	}

	var id int64
	var inline string
	if err := db.R().QueryRow(`SELECT id, text FROM events WHERE session_id='r1'`).Scan(&id, &inline); err != nil {
		t.Fatal(err)
	}
	if len(inline) > InlineMax {
		t.Fatalf("内联 %d 字节，超过上限 %d", len(inline), InlineMax)
	}
	if strings.Contains(inline, "zzrefillmarker") {
		t.Fatal("用例前提不成立：标记词不该出现在内联前缀里")
	}
	// 回填前：词法路看不见尾巴
	if n := ftsHits(t, db, "zzrefillmarker"); n != 0 {
		t.Fatalf("回填前 FTS 不该命中尾巴上的词，得到 %d", n)
	}

	// dry-run 只统计、不写库
	rep, err := db.RefillInline(1024, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Candidates != 1 || rep.Refilled != 0 {
		t.Fatalf("dry-run 应报 1 条候选且不写库: %+v", rep)
	}
	if n := ftsHits(t, db, "zzrefillmarker"); n != 0 {
		t.Fatal("dry-run 不该改索引")
	}

	// 真写
	rep, err = db.RefillInline(1024, true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Refilled != 1 {
		t.Fatalf("应写回 1 条: %+v", rep)
	}
	if err := db.R().QueryRow(`SELECT text FROM events WHERE id=?1`, id).Scan(&inline); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(inline, "zzrefillmarker") {
		t.Fatal("回填后正文应包含尾巴")
	}
	if n := ftsHits(t, db, "zzrefillmarker"); n != 1 {
		t.Fatalf("回填后 FTS 该命中 1 条，得到 %d", n)
	}
	// cjk 索引也要跟着换（contentless 表没有触发器，靠手写）
	if n := cjkHits(t, db, "尾巴"); n != 1 {
		t.Fatalf("回填后 events_cjk 该命中 1 条，得到 %d", n)
	}

	// 幂等：再跑一次没有可加长的
	rep, err = db.RefillInline(1024, true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Refilled != 0 {
		t.Fatalf("重跑应无可回填: %+v", rep)
	}

	// 上限不得小于当前内联上限（回填只加长）
	if _, err := db.RefillInline(InlineMax, true); err == nil {
		t.Fatal("newMax <= InlineMax 应报错")
	}
}

func ftsHits(t *testing.T, db *DB, term string) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH ?1`, term).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func cjkHits(t *testing.T, db *DB, bigram string) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_cjk WHERE events_cjk MATCH ?1`, bigram).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

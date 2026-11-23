package store

import "testing"

// TestRebuildSessionTitles 标题伪文档：只收有标题的会话、可重建、覆盖数对得上。
func TestRebuildSessionTitles(t *testing.T) {
	db := newNoteDB(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	// 造两个会话：一个带标题、一个空标题
	if err := db.UpsertSession(SessionRow{
		ID: "s-1", SourceID: "pi", Harness: "pi", Project: "demo", Title: "把召回改成两段式",
		StartedAt: 1000, EndedAt: 2000, Turns: 1,
	}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	if err := db.UpsertSession(SessionRow{
		ID: "s-2", SourceID: "pi", Harness: "pi", Project: "demo", Title: "",
		StartedAt: 3000, EndedAt: 4000, Turns: 1,
	}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	n, err := db.RebuildSessionTitles()
	if err != nil {
		t.Fatalf("RebuildSessionTitles: %v", err)
	}
	if n != 1 {
		t.Fatalf("只有 1 个会话有标题，实际写了 %d 条", n)
	}
	with, total, err := db.TitleCoverage()
	if err != nil {
		t.Fatalf("TitleCoverage: %v", err)
	}
	if with != 1 || total != 2 {
		t.Fatalf("覆盖应为 1/2，实际 %d/%d", with, total)
	}
	if !db.HasSessionTitles() {
		t.Fatal("HasSessionTitles 应为真")
	}
	// 重建幂等：再跑一次条数不变（触发器不能把 FTS 撑成两份）
	if n2, err := db.RebuildSessionTitles(); err != nil || n2 != 1 {
		t.Fatalf("重建应幂等：n=%d err=%v", n2, err)
	}
	var fts int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM session_titles_fts`).Scan(&fts); err != nil {
		t.Fatalf("查 FTS: %v", err)
	}
	if fts != 1 {
		t.Fatalf("FTS 行数应等于标题数（1），实际 %d", fts)
	}
}

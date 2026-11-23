package store

import (
	"path/filepath"
	"testing"
)

// TestNoteJudgePairs 「结论相反」的判定对象：只在 related 边里挑、跳过已判过的。
func TestNoteJudgePairs(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mk := func(text string) int64 {
		t.Helper()
		id, err := db.AddNote(Note{Project: "p", Kind: "decision", Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b, c := mk("构建走 pnpm"), mk("构建别用 pnpm，改用 bun"), mk("测试跑全部评测集")
	// 真实建边是双向的：判定只该问一个方向（src<dst）
	if _, err := db.W().Exec(`INSERT INTO note_links(src,dst,kind,weight,built_at) VALUES
		(?1,?2,'related',0.7,1), (?2,?1,'related',0.7,1), (?1,?3,'duplicates',0.9,1)`, a, b, c); err != nil {
		t.Fatal(err)
	}
	pairs, err := db.NoteJudgePairs(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 1 || pairs[0].Src != a || pairs[0].Dst != b {
		t.Fatalf("只该挑 related 边那一对：%+v", pairs)
	}
	if pairs[0].A == "" || pairs[0].B == "" {
		t.Fatalf("判定需要两边正文：%+v", pairs[0])
	}
	if n, _ := db.NoteContradictPending(); n != 1 {
		t.Fatalf("待判应为 1：%d", n)
	}
	// 判"不矛盾" → 留标记，不再出现在待判里
	if err := db.MarkNoteCompatible(a, b); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.NoteContradictPending(); n != 0 {
		t.Fatalf("判过的不该再待判：%d", n)
	}
	// 另一对：判"相反"
	d := mk("部署用 k3s 多副本")
	if _, err := db.W().Exec(`INSERT INTO note_links(src,dst,kind,weight,built_at) VALUES (?1,?2,'related',0.6,1)`, a, d); err != nil {
		t.Fatal(err)
	}
	if err := db.SetNoteContradicts(a, d, 0.95); err != nil {
		t.Fatal(err)
	}
	links, err := db.ListNoteLinks(a, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range links {
		if l.Dst == d && l.Kind == "contradicts" && l.Weight == 0.95 {
			found = true
		}
	}
	if !found {
		t.Fatalf("contradicts 边没写进去：%+v", links)
	}
	if n, _ := db.NoteContradictPending(); n != 0 {
		t.Fatalf("判过相反的也不该再待判：%d", n)
	}
	// 重建零模型边时必须保住模型判过的两种（contradicts / compatible）——
	// 否则每轮 maintain 的 --build 都会把判过的清掉（27 条判过的实跑里一次全没了）
	if _, _, err := db.BuildNoteLinks(0.8, 5); err != nil { // 阈值 0.8：让这两条不算近邻，确保不是"重算出来"的
		t.Fatal(err)
	}
	links, _ = db.ListNoteLinks(a, 10)
	kept, keptCompat := false, false
	for _, l := range links {
		if l.Dst == d && l.Kind == "contradicts" {
			kept = true
		}
		if l.Dst == b && l.Kind == "compatible" {
			keptCompat = true
		}
	}
	if !kept || !keptCompat {
		t.Fatalf("重建边把判过的边删了（contradicts=%v compatible=%v）：%+v", kept, keptCompat, links)
	}
}

// TestUnjudgeNotePair 撤销判定：两个方向的模型判定都删掉，回到"未判"（下次重判）。
func TestUnjudgeNotePair(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, err := db.AddNote(Note{Project: "p", Kind: "decision", Text: "构建走 pnpm"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.AddNote(Note{Project: "p", Kind: "decision", Text: "构建别用 pnpm"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO note_links(src,dst,kind,weight,built_at) VALUES
		(?1,?2,'related',0.7,1), (?2,?1,'related',0.7,1)`, a, b); err != nil {
		t.Fatal(err)
	}
	if err := db.SetNoteContradicts(a, b, 0.9); err != nil { // 双向写入
		t.Fatal(err)
	}
	if n, _ := db.NoteContradictPending(); n != 0 {
		t.Fatalf("判过后不该待判：%d", n)
	}
	removed, err := db.UnjudgeNotePair(a, b)
	if err != nil || removed != 2 {
		t.Fatalf("应删掉双向两条判定：removed=%d err=%v", removed, err)
	}
	links, _ := db.ListNoteLinks(a, 10)
	for _, l := range links {
		if l.Kind == "contradicts" || l.Kind == "compatible" {
			t.Fatalf("撤销后不该还有模型判定：%+v", links)
		}
	}
	// 回到待判（需要先有 related 边）
	if _, _, err := db.BuildNoteLinks(0.12, 5); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.NoteContradictPending(); n != 1 {
		t.Fatalf("撤销 + 重建后应重新待判：%d", n)
	}
}

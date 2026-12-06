package store

import (
	"testing"
	"time"
)

// 待裁决的相反结论 + 笔记层双时间轴（`note conflicts` / `note ls --at` 的数据源）。

func TestPendingConflictsOnlyAlivePairs(t *testing.T) {
	db := declTestDB(t)
	a := mkNote(t, db, "默认用 0.6B 模型")
	b := mkNote(t, db, "默认用 4B 模型")
	if _, err := db.DeclareNoteRel(NoteRel{Src: b, Dst: a, Kind: "contradicts",
		Evidence: "同一件事两种说法：默认模型。"}); err != nil {
		t.Fatal(err)
	}
	cs, err := db.PendingConflicts(50)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Src != b || cs[0].Dst != a {
		t.Fatalf("应报出这一对：%+v", cs)
	}
	if cs[0].Origin != "declared" || cs[0].Evidence == "" {
		t.Fatalf("要带来源与判据：%+v", cs[0])
	}
	if cs[0].SrcText == "" || cs[0].DstText == "" {
		t.Fatalf("两端正文都要取到：%+v", cs[0])
	}

	// 一端作废之后就不再是"待裁决"（边只剩历史价值）
	if _, err := db.UpdateNote(a, NotePatch{State: "rejected"}); err != nil {
		t.Fatal(err)
	}
	if cs, _ := db.PendingConflicts(50); len(cs) != 0 {
		t.Fatalf("一端已 rejected 不该还列出来：%+v", cs)
	}
}

func TestListNotesAt(t *testing.T) {
	db := declTestDB(t)
	nov := time.Date(2026, 11, 10, 12, 0, 0, 0, time.Local).UnixMilli()
	dec := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local).UnixMilli()

	old, err := db.AddNote(Note{Project: "p", Kind: "decision", Text: "默认用 0.6B 模型"})
	if err != nil {
		t.Fatal(err)
	}
	cur, err := db.AddNote(Note{Project: "p", Kind: "decision", Text: "默认用 4B 模型"})
	if err != nil {
		t.Fatal(err)
	}
	// 造时间线：11 月写下旧的，12 月被新的取代
	if _, err := db.W().Exec(`UPDATE notes SET created_at = ?1, updated_at = ?1 WHERE id = ?2`, nov, old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET created_at = ?1, updated_at = ?1 WHERE id = ?2`, dec, cur); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeclareNoteRel(NoteRel{Src: cur, Dst: old, Kind: "supersedes", Evidence: "换模型了"}); err != nil {
		t.Fatal(err)
	}

	// 11 月中：只有旧的生效
	mid := time.Date(2026, 11, 20, 0, 0, 0, 0, time.Local).UnixMilli()
	got, err := db.ListNotesAt(mid, "p", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != old {
		t.Fatalf("11 月应只有旧的生效：%+v", got)
	}

	// 现在：只有新的
	now := time.Now().UnixMilli()
	got, err = db.ListNotesAt(now, "p", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != cur {
		t.Fatalf("现在应只有新的生效：%+v", got)
	}
}

// TestForgetRemovesShortIDNotes 忘记一个会话时，记着它**短 id** 的笔记也要一起走。
//
// 不删的后果：那条笔记继续声称"有出处"，而出处已经不在了 —— `note verify` 报 orphan、
// 召回侧的 orphan 降权又会误伤它。同一个 id 写法引发的 bug，已经在三处反复出现过。
func TestForgetRemovesShortIDNotes(t *testing.T) {
	db := declTestDB(t)
	const full = "01a0004f-0000-0000-0000-000000000000"
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?1,'pi','pi','/tmp/p',1,'t',1)`, full); err != nil {
		t.Fatal(err)
	}
	// 直接写短 id（绕过 AddNote 的归一，模拟历史数据）
	shortID, err := db.AddNote(Note{Project: "p", Kind: "decision", Text: "短 id 结论", SourceSession: full})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET source_session = '01a0004f' WHERE id = ?1`, shortID); err != nil {
		t.Fatal(err)
	}
	// 用硬删：软删是"留着能后悔"的语义，本来就不动笔记（见 ForgetSession 的分支）
	if _, err := db.ForgetSession(full, true); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.NoteByID(shortID); n != nil {
		t.Fatalf("忘记会话后，记着它短 id 的笔记应被带走：%+v", n)
	}
}

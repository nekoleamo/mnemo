package store

import (
	"path/filepath"
	"testing"
)

func newNoteDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// ftsCount 跑一条 FTS 查询，返回命中行数（用来断言哪些通道真的建起来了）。
func ftsCount(t *testing.T, db *DB, sqlText string, args ...any) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow(sqlText, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sqlText, err)
	}
	return n
}

// TestNoteCRUDAndFTS 笔记的写入路径 + 两张 FTS 的触发器都要真的工作。
// 这是 P1 最要紧的一条：notes 表从 v1 就在，但一直没有任何写入路径，
// 触发器写错了也没人会发现。
func TestNoteCRUDAndFTS(t *testing.T) {
	db := newNoteDB(t)
	id, err := db.AddNote(Note{
		Project: "mnemo", Kind: "gotcha", State: "accepted",
		Text: "沙箱里跑 pnpm build 必失败，改用 tools/sandbox.sh", Tags: "构建,沙箱",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id == 0 {
		t.Fatal("没拿到 id")
	}
	// unicode61 路：整词命中
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_fts WHERE notes_fts MATCH ?1`, `"pnpm"`); n != 1 {
		t.Fatalf("notes_fts 未命中 pnpm（%d 条）", n)
	}
	// CJK bigram 路：unicode61 把「沙箱里跑」当一个 token，只有 bigram 才能切出「沙箱」
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_cjk WHERE notes_cjk MATCH ?1`, `"沙箱"`); n != 1 {
		t.Fatalf("notes_cjk 未命中「沙箱」（%d 条）", n)
	}

	// list + 过滤
	list, err := db.ListNotes("mnemo", "gotcha", "accepted", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListNotes: n=%d err=%v", len(list), err)
	}
	if list[0].Tags != "构建,沙箱" || list[0].Pinned {
		t.Fatalf("字段不对: %+v", list[0])
	}
	if n := len(mustList(t, db, "其他项目", "", "")); n != 0 {
		t.Fatalf("项目过滤没生效: %d 条", n)
	}

	// 改文本：两张 FTS 必须同步（这是 notes_au 触发器最容易写错的地方）
	ok, err := db.UpdateNote(id, NotePatch{Text: "改用 tools/sandbox.sh 跑 go build"})
	if err != nil || !ok {
		t.Fatalf("UpdateNote: ok=%v err=%v", ok, err)
	}
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_fts WHERE notes_fts MATCH ?1`, `"pnpm"`); n != 0 {
		t.Fatalf("旧文本仍留在 notes_fts（%d 条）", n)
	}
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_cjk WHERE notes_cjk MATCH ?1`, `"沙箱"`); n != 0 {
		t.Fatalf("旧文本仍留在 notes_cjk（%d 条）", n)
	}
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_fts WHERE notes_fts MATCH ?1`, `"build"`); n != 1 {
		t.Fatalf("新文本没进 notes_fts（%d 条）", n)
	}

	// 改状态
	if ok, err := db.UpdateNote(id, NotePatch{State: "superseded"}); err != nil || !ok {
		t.Fatalf("改 state: ok=%v err=%v", ok, err)
	}
	if n := len(mustList(t, db, "", "", "accepted")); n != 0 {
		t.Fatalf("状态过滤没生效: %d 条", n)
	}

	// 删：两张 FTS 也要一起清
	if ok, err := db.DeleteNote(id); err != nil || !ok {
		t.Fatalf("DeleteNote: ok=%v err=%v", ok, err)
	}
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_fts WHERE notes_fts MATCH ?1`, `"build"`); n != 0 {
		t.Fatalf("删了之后 notes_fts 还有 %d 条", n)
	}
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_cjk WHERE notes_cjk MATCH ?1`, `"沙箱"`); n != 0 {
		t.Fatalf("删了之后 notes_cjk 还有 %d 条", n)
	}
	if ok, err := db.DeleteNote(id); err != nil || ok {
		t.Fatalf("重复删除应返回 false: ok=%v err=%v", ok, err)
	}
	if ok, err := db.UpdateNote(9999, NotePatch{Kind: "fact"}); err != nil || ok {
		t.Fatalf("改不存在的笔记应返回 false: ok=%v err=%v", ok, err)
	}
}

func mustList(t *testing.T, db *DB, project, kind, state string) []Note {
	t.Helper()
	n, err := db.ListNotes(project, kind, state, 50)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestNoteRejectsEmpty 空文本必须挡在写入口：插一条空行只会让两张 external content FTS
// 各塞一个空 postings（events 那边已经踩过"空文本跨会话串号"的坑）。
func TestNoteRejectsEmpty(t *testing.T) {
	db := newNoteDB(t)
	if _, err := db.AddNote(Note{Kind: "fact", Text: "  \n\t "}); err == nil {
		t.Fatal("空文本应该报错")
	}
}

// TestNoteReindexBackfill text_bigram 是 Go 侧算的，SQL 算不了：
// 从备份搬回来的行 / 手工 SQL 插的行都可能没有 bigram，reindex 必须能补上。
func TestNoteReindexBackfill(t *testing.T) {
	db := newNoteDB(t)
	// 直接走 SQL：模拟"没有 bigram 的老行"（触发器把 NULL 塞进 notes_cjk，于是搜不到）
	if _, err := db.W().Exec(`INSERT INTO notes(project, kind, state, text, text_bigram, created_at, updated_at)
		VALUES ('mnemo','fact','accepted','记忆系统整合方案已退役','null' || '', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_cjk WHERE notes_cjk MATCH ?1`, `"记忆"`); n != 0 {
		t.Fatalf("前提不成立：没有 bigram 的行不该能被 bigram 搜到（%d 条）", n)
	}
	got, err := db.ReindexNotes()
	if err != nil || got != 1 {
		t.Fatalf("ReindexNotes: n=%d err=%v", got, err)
	}
	if n := ftsCount(t, db, `SELECT COUNT(*) FROM notes_cjk WHERE notes_cjk MATCH ?1`, `"记忆"`); n != 1 {
		t.Fatalf("回填后仍搜不到「记忆」（%d 条）", n)
	}
	// 空表也要能跑（doctor / 迁移都会调用）
	if _, err := db.W().Exec(`DELETE FROM notes`); err != nil {
		t.Fatal(err)
	}
	if got, err := db.ReindexNotes(); err != nil || got != 0 {
		t.Fatalf("空表 reindex: n=%d err=%v", got, err)
	}
}

// TestNoteKindStateValidation kind/state 是自由文本列，校验只在写入口做，
// 所以要确认它真的把非法值挡住了（否则 superseded 过滤会静默失效）。
func TestNoteKindStateValidation(t *testing.T) {
	if !ValidNoteKind("gotcha") || ValidNoteKind("nope") {
		t.Fatal("kind 校验不对")
	}
	if !ValidNoteState("accepted") || ValidNoteState("") {
		t.Fatal("state 校验不对")
	}
}

// TestNoteBigramMatchesEvents 笔记与事件必须用同一套 bigram：否则同一条查询
// 在两条语料上的切词不一致，召回名次无法比较。
func TestNoteBigramMatchesEvents(t *testing.T) {
	if got, want := NoteBigram("沙箱里跑 pnpm build"), Bigrams(Normalize("沙箱里跑 pnpm build")); got != want {
		t.Fatalf("NoteBigram = %q, 期望 %q", got, want)
	}
}

// TestNotesByIDs 批量取（召回侧 hydrate 用）。
func TestNotesByIDs(t *testing.T) {
	db := newNoteDB(t)
	id, err := db.AddNote(Note{Project: "pi", Kind: "decision", Text: "主模型走代理平台"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := db.NotesByIDs([]int64{id, 12345})
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := m[id]; !ok || n.Project != "pi" {
		t.Fatalf("NotesByIDs 缺行: %+v", m)
	}
	if _, ok := m[12345]; ok {
		t.Fatal("不存在的 id 不该出现")
	}
	if empty, err := db.NotesByIDs(nil); err != nil || len(empty) != 0 {
		t.Fatalf("空入参: %d/%v", len(empty), err)
	}
}

// TestNoteUpdatePinnedAndSupersede 两个"容易只改一半"的字段：
// pinned 是人工编辑标记；superseded_by 一设就必须同时把 state 改成 superseded，
// 否则库里会留一批"被取代但还是 accepted"的笔记，召回时把过时结论塞回去。
func TestNoteUpdatePinnedAndSupersede(t *testing.T) {
	db := newNoteDB(t)
	oldID, err := db.AddNote(Note{Project: "mnemo", Kind: "decision", Text: "沙箱里跑 pnpm build 必失败"})
	if err != nil {
		t.Fatal(err)
	}
	newID, err := db.AddNote(Note{Project: "mnemo", Kind: "decision", Text: "构建走 tools/sandbox.sh"})
	if err != nil {
		t.Fatal(err)
	}

	pin := true
	src := int64(newID)
	if ok, err := db.UpdateNote(oldID, NotePatch{Pinned: &pin, SupersededBy: &src}); err != nil || !ok {
		t.Fatalf("UpdateNote: ok=%v err=%v", ok, err)
	}
	list, err := db.ListNotes("mnemo", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var got Note
	for _, n := range list {
		if n.ID == oldID {
			got = n
		}
	}
	if !got.Pinned {
		t.Fatal("pinned 没写进去")
	}
	if got.State != "superseded" || got.SupersededBy != newID {
		t.Fatalf("superseded_by=%d state=%q，期望 %d/superseded（设 superseded_by 要顺手改 state）",
			got.SupersededBy, got.State, newID)
	}

	// 撤销取代关系：superseded_by 归 NULL，state 不动（要不要回 accepted 由人决定）
	zero := int64(0)
	if ok, err := db.UpdateNote(oldID, NotePatch{SupersededBy: &zero}); err != nil || !ok {
		t.Fatalf("撤销: ok=%v err=%v", ok, err)
	}
	unpin := false
	if ok, err := db.UpdateNote(oldID, NotePatch{Pinned: &unpin}); err != nil || !ok {
		t.Fatalf("取消置顶: ok=%v err=%v", ok, err)
	}
	list, _ = db.ListNotes("mnemo", "", "", 10)
	for _, n := range list {
		if n.ID == oldID && (n.SupersededBy != 0 || n.Pinned) {
			t.Fatalf("撤销后残留: %+v", n)
		}
	}
}

// TestNotesHealth 体检要能看出"有行但中文搜不到"的两种形态：
// ① text_bigram 空（写入口/迁移被绕过）② FTS 与内容表不一致（触发器被绕过改过索引）。
func TestNotesHealth(t *testing.T) {
	db := newNoteDB(t)
	if h, err := db.NotesHealth(); err != nil || h.Total != 0 {
		t.Fatalf("空库: %+v err=%v", h, err)
	}
	id, err := db.AddNote(Note{Project: "mnemo", Kind: "fact", Text: "沙箱里跑 pnpm build 必失败"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := db.NotesHealth()
	if err != nil {
		t.Fatal(err)
	}
	if h.Total != 1 || h.Accepted != 1 || h.NoBigram != 0 || len(h.FTSDesync) != 0 {
		t.Fatalf("健康态不对: %+v", h)
	}

	// ① 缺 bigram：手工 SQL 把 bigram 清空（绕过写入口），reindex 能修回来
	if _, err := db.W().Exec(`UPDATE notes SET text_bigram = '' WHERE id = ?1`, id); err != nil {
		t.Fatal(err)
	}
	if h, _ := db.NotesHealth(); h.NoBigram != 1 {
		t.Fatalf("NoBigram = %d，期望 1", h.NoBigram)
	}
	if _, err := db.ReindexNotes(); err != nil {
		t.Fatal(err)
	}
	if h, _ := db.NotesHealth(); h.NoBigram != 0 {
		t.Fatalf("reindex 之后仍缺 bigram: %+v", h)
	}

	// ② 索引与内容表不一致：用正确的旧值从索引里删掉一行（触发器没参与），
	// integrity-check（rank=1）会逐行比对内容表并报 checksum mismatch。
	text := "沙箱里跑 pnpm build 必失败"
	if _, err := db.W().Exec(`INSERT INTO notes_fts(notes_fts, rowid, text) VALUES('delete', ?1, ?2)`, id, text); err != nil {
		t.Fatal(err)
	}
	h, err = db.NotesHealth()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tbl := range h.FTSDesync {
		if tbl == "notes_fts" {
			found = true
		}
	}
	if !found {
		t.Fatalf("索引与内容表不一致却查不出来: %+v", h)
	}
}

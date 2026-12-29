package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenRead 只读打开：能读、不建库、写入一律 ErrReadOnly。
//
// 守的是 inject/mcp 的延迟与副作用：它们每轮都跑，绝不能因为"打开库"而
// 建出一个空库、跑一遍迁移、或者抢写锁。
func TestOpenRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mnemo.db")

	// 库还不存在：不能凭空建出来
	if _, err := OpenRead(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("库不存在时应返回 os.ErrNotExist，得到 %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenRead 不该建库：%v", err)
	}

	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.MetaSet("k", "v"); err != nil {
		t.Fatal(err)
	}
	w.Close()

	db, err := OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !db.ReadOnly() {
		t.Fatal("ReadOnly() 应为 true")
	}
	if v, err := db.MetaGet("k"); err != nil || v != "v" {
		t.Fatalf("只读连接应能读到 v，得到 %q %v", v, err)
	}
	if err := db.MetaSet("k", "v2"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读连接写入应报 ErrReadOnly，得到 %v", err)
	}
	if err := db.LogQuery(QueryLogRow{Mode: "inject", Q: "q"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读连接记账应报 ErrReadOnly，得到 %v", err)
	}
	// 写连接仍可正常记账（确认上面的错误来自只读，不是 SQL 写坏了）
	w2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	if err := w2.LogQuery(QueryLogRow{Mode: "inject", Q: "q"}); err != nil {
		t.Fatalf("写连接记账应成功：%v", err)
	}
	if n, err := w2.RecentQueries(10); err != nil || len(n) != 1 {
		t.Fatalf("应有 1 条记账，得到 %d %v", len(n), err)
	}
}

// TestReadOnlyWriteGuards 只读句柄（OpenRead 打开的 w 恒为 nil）上调**每一个**导出写方法
// 都必须报 ErrReadOnly，而不是 nil 解引用 panic（常驻 MCP 进程里 panic 等于整条记忆服务掉线）。
//
// 表驱动钉全量：漏一个守卫就会在这里 panic/误报，不用等下一个人踩到（2026-12-29 审查：
// 31 个写方法只有 RestoreNote 有守卫）。
func TestReadOnlyWriteGuards(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mnemo.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.MetaSet("k", "v"); err != nil {
		t.Fatal(err)
	}
	w.Close()

	db, err := OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cases := []struct {
		name string
		call func(db *DB) error
	}{
		{"RestoreNote", func(db *DB) error { _, err := db.RestoreNote(Note{}); return err }},
		{"MarkPagesStaleBySession", func(db *DB) error { _, err := db.MarkPagesStaleBySession("s"); return err }},
		{"MarkNotesVerified", func(db *DB) error { _, err := db.MarkNotesVerified([]int64{1}); return err }},
		{"SaveBenchResults", func(db *DB) error {
			err := db.SaveBenchResults("set", "pro", "", nil, 0, BenchProvenance{})
			return err
		}},
		{"PruneBlobs", func(db *DB) error { _, _, err := db.PruneBlobs(0); return err }},
		{"UpsertCard", func(db *DB) error { _, err := db.UpsertCard(Card{}); return err }},
		{"SetCardLead", func(db *DB) error { err := db.SetCardLead("s", "l"); return err }},
		{"ClearCardLeads", func(db *DB) error { _, err := db.ClearCardLeads(); return err }},
		{"ExtractCommits", func(db *DB) error { _, err := db.ExtractCommits(1); return err }},
		{"PutDeepCache", func(db *DB) error { err := db.PutDeepCache(DeepCacheEntry{}); return err }},
		{"PruneDeepCache", func(db *DB) error { _, err := db.PruneDeepCache(0); return err }},
		{"ReplaceDoc", func(db *DB) error { _, err := db.ReplaceDoc(Doc{}, nil); return err }},
		{"DeleteDoc", func(db *DB) error { _, err := db.DeleteDoc("r", "rel"); return err }},
		{"DeleteDocRoot", func(db *DB) error { _, _, err := db.DeleteDocRoot("r"); return err }},
		{"SaveDocVectors", func(db *DB) error { err := db.SaveDocVectors("m", nil, false); return err }},
		{"PruneDocVectors", func(db *DB) error { _, err := db.PruneDocVectors(); return err }},
		{"ClearDocVectors", func(db *DB) error { _, err := db.ClearDocVectors(); return err }},
		{"ResetEntities", func(db *DB) error { err := db.ResetEntities(); return err }},
		{"ExtractEntities", func(db *DB) error { _, err := db.ExtractEntities(1); return err }},
		{"UpsertFacts", func(db *DB) error { _, _, _, err := db.UpsertFacts(nil); return err }},
		{"ApplyFactChanges", func(db *DB) error { _, err := db.ApplyFactChanges(nil); return err }},
		{"DeleteFact", func(db *DB) error { _, err := db.DeleteFact(1); return err }},
		{"DeleteFactsOfSession", func(db *DB) error { _, err := db.DeleteFactsOfSession("s"); return err }},
		{"SetFactEventIDs", func(db *DB) error { err := db.SetFactEventIDs(1, ""); return err }},
		{"MarkSessionFactsRun", func(db *DB) error { err := db.MarkSessionFactsRun("s", 0); return err }},
		{"SaveFactVectors", func(db *DB) error { err := db.SaveFactVectors("m", nil, false); return err }},
		{"DrainFeedback", func(db *DB) error { _, err := db.DrainFeedback("p"); return err }},
		{"PromoteNotes", func(db *DB) error { _, err := db.PromoteNotes(nil, 1); return err }},
		{"ForgetSession", func(db *DB) error { _, err := db.ForgetSession("s", false); return err }},
		{"ForgetNote", func(db *DB) error { err := db.ForgetNote(1, false); return err }},
		{"ForgetDoc", func(db *DB) error { _, err := db.ForgetDoc(1, false); return err }},
		{"SetTier", func(db *DB) error { err := db.SetTier("pro"); return err }},
		{"MetaSet", func(db *DB) error { err := db.MetaSet("k", "v"); return err }},
		{"SetSourceEnabled", func(db *DB) error { _, err := db.SetSourceEnabled("s", true); return err }},
		{"UpsertSource", func(db *DB) error { err := db.UpsertSource(Source{}); return err }},
		{"SaveCursor", func(db *DB) error { err := db.SaveCursor("s", "{}"); return err }},
		{"FailCursor", func(db *DB) error { err := db.FailCursor("s", nil); return err }},
		{"UpsertSession", func(db *DB) error { err := db.UpsertSession(SessionRow{}); return err }},
		{"InsertEvents", func(db *DB) error { _, err := db.InsertEvents(nil); return err }},
		{"DeclareNoteRel", func(db *DB) error { _, err := db.DeclareNoteRel(NoteRel{}); return err }},
		{"DeleteNoteRel", func(db *DB) error { _, err := db.DeleteNoteRel(1, 2, "related"); return err }},
		{"StaleNoteRels", func(db *DB) error { _, err := db.StaleNoteRels(1); return err }},
		{"BuildNoteLinks", func(db *DB) error { _, _, err := db.BuildNoteLinks(0, 1); return err }},
		{"SetNoteContradicts", func(db *DB) error { err := db.SetNoteContradicts(1, 2, 0.9); return err }},
		{"MarkNoteCompatible", func(db *DB) error { err := db.MarkNoteCompatible(1, 2); return err }},
		{"UnjudgeNotePair", func(db *DB) error { _, err := db.UnjudgeNotePair(1, 2); return err }},
		{"AddNote", func(db *DB) error { _, err := db.AddNote(Note{}); return err }},
		{"UpdateNote", func(db *DB) error { _, err := db.UpdateNote(1, NotePatch{}); return err }},
		{"DeleteNote", func(db *DB) error { _, err := db.DeleteNote(1); return err }},
		{"ReindexNotes", func(db *DB) error { _, err := db.ReindexNotes(); return err }},
		{"SetPageStale", func(db *DB) error { err := db.SetPageStale(1, true); return err }},
		{"UpsertClusterPages", func(db *DB) error { _, _, _, err := db.UpsertClusterPages(nil); return err }},
		{"AddPage", func(db *DB) error { _, err := db.AddPage(Page{}); return err }},
		{"UpdatePage", func(db *DB) error { _, err := db.UpdatePage(1, PagePatch{}); return err }},
		{"DeletePage", func(db *DB) error { _, err := db.DeletePage(1); return err }},
		{"ReindexPages", func(db *DB) error { _, err := db.ReindexPages(); return err }},
		{"NormalizeProjects", func(db *DB) error { _, err := db.NormalizeProjects(false); return err }},
		{"RevertProjects", func(db *DB) error { _, err := db.RevertProjects(false); return err }},
		{"LogQuery", func(db *DB) error { err := db.LogQuery(QueryLogRow{}); return err }},
		{"PurgeQueries", func(db *DB) error { _, err := db.PurgeQueries([]string{"q"}, false); return err }},
		{"RedactScan", func(db *DB) error { _, err := db.RedactScan(true, 0, 0); return err }},
		{"RefillInline", func(db *DB) error { _, err := db.RefillInline(4096, true); return err }},
		{"BuildRuleRelations", func(db *DB) error { _, err := db.BuildRuleRelations(1); return err }},
		{"ApplyLLMRelations", func(db *DB) error { _, err := db.ApplyLLMRelations(LLMRelInput{}); return err }},
		{"RepairSchema", func(db *DB) error { _, err := db.RepairSchema(); return err }},
		{"MarkSynced", func(db *DB) error { err := db.MarkSynced(0); return err }},
		{"UpdateNoteFromSync", func(db *DB) error { err := db.UpdateNoteFromSync(1, "accepted", "", 0); return err }},
		{"ImportQuery", func(db *DB) error { _, err := db.ImportQuery(SyncQuery{}); return err }},
		{"SetSyncOrigin", func(db *DB) error { err := db.SetSyncOrigin("me"); return err }},
		{"ImportFact", func(db *DB) error { _, err := db.ImportFact(Fact{}); return err }},
		{"RebuildSessionTitles", func(db *DB) error { _, err := db.RebuildSessionTitles(); return err }},
		{"SaveVectors", func(db *DB) error { err := db.SaveVectors("m", nil); return err }},
		{"SlimIndex", func(db *DB) error { err := db.SlimIndex(); return err }},
		{"SaveVectorsPartial", func(db *DB) error { err := db.SaveVectorsPartial("m", nil, false); return err }},
	}
	for _, tc := range cases {
		if err := tc.call(db); !errors.Is(err, ErrReadOnly) {
			t.Fatalf("只读句柄上 %s 应报 ErrReadOnly，得到 %v", tc.name, err)
		}
	}
}

// TestReadOnlyReadPathsUseReadConn 读方法不许走写连接 d.w（只读句柄上它是 nil，会 panic）：
// LoadCursor / MaxTurnIdx 以前直接 d.w.QueryRow，只读句柄（MCP 常驻进程默认打开方式）一调就崩。
func TestReadOnlyReadPathsUseReadConn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mnemo.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.UpsertSource(Source{ID: "src1", Kind: "jsonl", Root: "/tmp"}); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if err := w.SaveCursor("src1", `{"cursor":"c1"}`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if err := w.UpsertSession(SessionRow{ID: "s1", SourceID: "src1", Harness: "pi", Project: "/tmp/p"}); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if _, err := w.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 3, TS: 1, Role: "user", Kind: "turn", Text: "x"}}); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()

	db, err := OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cur, err := db.LoadCursor("src1")
	if err != nil {
		t.Fatalf("只读句柄上 LoadCursor 不该 panic/报错：%v", err)
	}
	if !strings.Contains(cur, "c1") {
		t.Fatalf("LoadCursor 应读回游标，得到 %q", cur)
	}
	if n, err := db.MaxTurnIdx("s1"); err != nil || n != 3 {
		t.Fatalf("只读句柄上 MaxTurnIdx 应读回 3，得到 %d %v", n, err)
	}
}

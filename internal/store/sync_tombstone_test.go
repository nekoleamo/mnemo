package store

import (
	"path/filepath"
	"testing"
)

// TestDeleteNoteWritesTombstone P5①：note rm 写墓碑（认领键 + 正文 hash + 时间）；
// 导出不带正文（被删正文不该随 export 反复外发）。
func TestDeleteNoteWritesTombstone(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(Note{Project: "demo", Kind: "decision", Text: "  构建必须走 sandbox.sh  "})
	if err != nil {
		t.Fatal(err)
	}
	ok, err := db.DeleteNote(id)
	if err != nil || !ok {
		t.Fatalf("DeleteNote: ok=%v err=%v", ok, err)
	}
	if ok, err := db.DeleteNote(id); err != nil || ok {
		t.Fatalf("二次 DeleteNote 应返回 false：ok=%v err=%v", ok, err)
	}
	ts, err := db.TombstonesForSync(0)
	if err != nil || len(ts) != 1 {
		t.Fatalf("墓碑条数不对：%v %v", ts, err)
	}
	tb := ts[0]
	if tb.Project != "demo" || tb.Kind != "decision" {
		t.Fatalf("墓碑认领键不对：%+v", tb)
	}
	if tb.Text != "" {
		t.Fatalf("导出墓碑不该带被删正文：%q", tb.Text)
	}
	// 库里存的 text 也必须恒 ''：clearTombstoneText 的隐私不变量不能被新删除写回全文。
	var storedText string
	if err := db.R().QueryRow(`SELECT text FROM sync_tombstones WHERE project='demo' AND kind='decision'`).Scan(&storedText); err != nil {
		t.Fatalf("查墓碑行: %v", err)
	}
	if storedText != "" {
		t.Fatalf("sync_tombstones.text 必须是空串，得到 %q", storedText)
	}
	if tb.TextHash != TombstoneTextHash("构建必须走 sandbox.sh") {
		t.Fatalf("正文 hash 不对：%q", tb.TextHash)
	}
	if tb.DeletedAt <= 0 {
		t.Fatalf("deleted_at 应 > 0：%+v", tb)
	}
	if ok, err := db.NoteTombstoned("demo", "decision", "构建必须走 sandbox.sh"); err != nil || !ok {
		t.Fatalf("NoteTombstoned 应为 true：%v %v", ok, err)
	}
	if ok, err := db.NoteTombstoned("demo", "decision", "别的正文"); err != nil || ok {
		t.Fatalf("别的认领键不该命中墓碑：%v %v", ok, err)
	}
}

// TestAddNoteClearsTombstone 本地重新写回同一条结论 → 墓碑作废（活笔记与墓碑不并存）。
func TestAddNoteClearsTombstone(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(Note{Project: "demo", Kind: "decision", Text: "本地重写同一条"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteNote(id); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.NoteTombstoned("demo", "decision", "本地重写同一条"); err != nil || !ok {
		t.Fatalf("前置：删完应有墓碑：%v %v", ok, err)
	}
	if _, err := db.AddNote(Note{Project: "demo", Kind: "decision", Text: "本地重写同一条"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.NoteTombstoned("demo", "decision", "本地重写同一条"); err != nil || ok {
		t.Fatalf("AddNote 后墓碑应已清掉：%v %v", ok, err)
	}
}

// TestImportTombstoneDefaultNoDelete 外部墓碑默认只记墓碑、不删本地笔记（cls-e32b0893）。
func TestImportTombstoneDefaultNoDelete(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.AddNote(Note{Project: "demo", Kind: "decision", Text: "本地人写的结论"}); err != nil {
		t.Fatal(err)
	}
	res, err := db.ImportTombstone(SyncTombstone{Project: "demo", Kind: "decision", Text: "本地人写的结论", DeletedAt: 1000}, false)
	if err != nil || res != ImportNew {
		t.Fatalf("默认导入墓碑应只记墓碑：%v %v", res, err)
	}
	if cur, err := db.NoteByTextKind("demo", "decision", "本地人写的结论"); err != nil || cur == nil {
		t.Fatalf("默认不该删本地笔记：%v %v", cur, err)
	}
	if ok, err := db.NoteTombstoned("demo", "decision", "本地人写的结论"); err != nil || !ok {
		t.Fatalf("墓碑应已记下（拦后续复活）：%v %v", ok, err)
	}
}

// TestImportTombstoneDeletesAndBlocks 墓碑导入 --apply-tombstones：删本地同条（删除传播）；
// 幂等；since 过滤；对端 deleted_at 原样保留（不落成本地时钟）；只带 hash 也能认领。
func TestImportTombstoneDeletesAndBlocks(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.AddNote(Note{Project: "demo", Kind: "decision", Text: "会被删除传播清掉"}); err != nil {
		t.Fatal(err)
	}
	tb := SyncTombstone{Project: "demo", Kind: "decision", Text: "会被删除传播清掉", DeletedAt: 1000}
	res, err := db.ImportTombstone(tb, true)
	if err != nil || res != ImportUpdated {
		t.Fatalf("本地有同条且 apply 时应 ImportUpdated：%v %v", res, err)
	}
	if cur, err := db.NoteByTextKind("demo", "decision", "会被删除传播清掉"); err != nil || cur != nil {
		t.Fatalf("本地同条应被删掉：%v %v", cur, err)
	}
	if ok, err := db.NoteTombstoned("demo", "decision", "会被删除传播清掉"); err != nil || !ok {
		t.Fatalf("删除传播后应有墓碑：%v %v", ok, err)
	}
	// 对端 deleted_at 必须原样落库（不落成本地时钟）
	ts, err := db.TombstonesForSync(0)
	if err != nil || len(ts) != 1 {
		t.Fatalf("应只有一条墓碑：%v %v", ts, err)
	}
	if ts[0].DeletedAt != 1000 {
		t.Fatalf("应保留对端 deleted_at=1000，实际 %d", ts[0].DeletedAt)
	}
	// 幂等 + 删除时间只前进
	res, err = db.ImportTombstone(SyncTombstone{Project: "demo", Kind: "decision", Text: "会被删除传播清掉", DeletedAt: 500}, true)
	if err != nil || res != ImportDup {
		t.Fatalf("重复导入应 ImportDup：%v %v", res, err)
	}
	ts, err = db.TombstonesForSync(0)
	if err != nil || len(ts) != 1 || ts[0].DeletedAt != 1000 {
		t.Fatalf("删除时间不该被更旧的推回去：%v %v", ts, err)
	}
	// since 过滤
	if ts, err := db.TombstonesForSync(1000); err != nil || len(ts) != 0 {
		t.Fatalf("since 过滤不对：%v %v", ts, err)
	}
	// 无本地笔记的新墓碑：ImportNew；删除时间只前进
	if res, err := db.ImportTombstone(SyncTombstone{Project: "demo", Kind: "fact", Text: "只存在于对端的墓碑", DeletedAt: 7000}, true); err != nil || res != ImportNew {
		t.Fatalf("新墓碑应 ImportNew：%v %v", res, err)
	}
	if res, err := db.ImportTombstone(SyncTombstone{Project: "demo", Kind: "fact", Text: "只存在于对端的墓碑", DeletedAt: 3000}, true); err != nil || res != ImportDup {
		t.Fatalf("重复导入应 ImportDup：%v %v", res, err)
	}
	ts, err = db.TombstonesForSync(0)
	if err != nil {
		t.Fatalf("TombstonesForSync: %v", err)
	}
	var found bool
	for _, x := range ts {
		if x.Kind == "fact" {
			found = true
			if x.DeletedAt != 7000 {
				t.Fatalf("墓碑删除时间应只前进：%+v", x)
			}
		}
	}
	if !found {
		t.Fatalf("新墓碑没落库：%v", ts)
	}
	// 只带 hash（导出侧不导正文）也能认领删除本地同条
	if _, err := db.AddNote(Note{Project: "demo", Kind: "convention", Text: "只有 hash 的墓碑"}); err != nil {
		t.Fatal(err)
	}
	hashOnly := SyncTombstone{Project: "demo", Kind: "convention",
		TextHash: TombstoneTextHash("只有 hash 的墓碑"), DeletedAt: 8000}
	if res, err := db.ImportTombstone(hashOnly, true); err != nil || res != ImportUpdated {
		t.Fatalf("只带 hash 的墓碑应能删本地同条：%v %v", res, err)
	}
	if cur, err := db.NoteByTextKind("demo", "convention", "只有 hash 的墓碑"); err != nil || cur != nil {
		t.Fatalf("hash 认领应删掉本地同条：%v %v", cur, err)
	}
}

// TestImportTombstoneRejectsEmptyProject project 为空不能缺省成 "*"（会放大删除/拦截范围）。
func TestImportTombstoneRejectsEmptyProject(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if res, err := db.ImportTombstone(SyncTombstone{Kind: "fact", Text: "缺项目", DeletedAt: 1}, true); err == nil || res != ImportFailed {
		t.Fatalf("缺 project 应报错：%v %v", res, err)
	}
	if ts, err := db.TombstonesForSync(0); err != nil || len(ts) != 0 {
		t.Fatalf("缺 project 不该落墓碑：%v %v", ts, err)
	}
	if ok, err := db.NoteTombstoned("", "fact", "缺项目"); err != nil || ok {
		t.Fatalf("空 project 不该匹配任何墓碑：%v %v", ok, err)
	}
}

// TestForgetWritesTombstone 同类位置：ForgetNote(hard) 与 ForgetSession(hard) 也要写墓碑，
// 否则硬删后对端同步会把结论复活。
func TestForgetWritesTombstone(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, turn_count)
		VALUES ('s-forget','pi','pi','/p',100,1)`); err != nil {
		t.Fatal(err)
	}
	// 1) ForgetNote(hard)
	id, err := db.AddNote(Note{Project: "demo", Kind: "decision", Text: "忘掉笔记也要写墓碑"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ForgetNote(id, true); err != nil {
		t.Fatalf("ForgetNote hard: %v", err)
	}
	if ok, err := db.NoteTombstoned("demo", "decision", "忘掉笔记也要写墓碑"); err != nil || !ok {
		t.Fatalf("ForgetNote(hard) 应写墓碑：%v %v", ok, err)
	}
	// 2) ForgetSession(hard) 删掉的派生笔记
	if _, err := db.W().Exec(`INSERT INTO notes(project, kind, text, source_session, pinned, created_at, updated_at)
		VALUES ('demo','gotcha','会话派生笔记也要写墓碑','s-forget',0,100,100)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ForgetSession("s-forget", true); err != nil {
		t.Fatalf("ForgetSession hard: %v", err)
	}
	if ok, err := db.NoteTombstoned("demo", "gotcha", "会话派生笔记也要写墓碑"); err != nil || !ok {
		t.Fatalf("ForgetSession(hard) 应写墓碑：%v %v", ok, err)
	}
	// 墓碑里都不该留正文
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sync_tombstones WHERE text <> ''`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("墓碑不该留被删正文，实际 %d 条有正文", n)
	}
}

// TestTombstoneOnLegacyDB 老库（没有 sync_tombstones 表）也能 note rm：缺表时按 schema.sql 补建。
func TestTombstoneOnLegacyDB(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(Note{Project: "demo", Kind: "fact", Text: "老库也要能删"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`DROP TABLE sync_tombstones`); err != nil {
		t.Fatal(err)
	}
	// 没表时读路径当「还没有墓碑」
	if ok, err := db.NoteTombstoned("demo", "fact", "老库也要能删"); err != nil || ok {
		t.Fatalf("缺表时不该报错：%v %v", ok, err)
	}
	if ts, err := db.TombstonesForSync(0); err != nil || len(ts) != 0 {
		t.Fatalf("缺表时导出应为空：%v %v", ts, err)
	}
	if ok, err := db.DeleteNote(id); err != nil || !ok {
		t.Fatalf("缺表时 note rm 应自愈补建：ok=%v err=%v", ok, err)
	}
	if ts, err := db.TombstonesForSync(0); err != nil || len(ts) != 1 {
		t.Fatalf("补建后应有墓碑：%v %v", ts, err)
	}
}

// TestTombstoneClearsStoredText 打开库时抹掉存量墓碑里的被删笔记正文（只留 hash）。
// 导出侧已经不导正文，这一步管的是库里旧行 —— 被删的正文不该长期留库。
func TestTombstoneClearsStoredText(t *testing.T) {
	p := filepath.Join(t.TempDir(), "clear.db")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	hash := TombstoneTextHash("迁移前留下的被删正文")
	if _, err := db.W().Exec(`INSERT INTO sync_tombstones(project, kind, text, text_hash, deleted_at)
		VALUES ('demo','decision','迁移前留下的被删正文',?,500)`, hash); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// 清掉幂等标记，下一次 Open 必须把旧正文抹成 ''
	if _, err := db.W().Exec(`DELETE FROM meta WHERE key = 'tombstone_text_cleared'`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	db2, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var text string
	if err := db2.R().QueryRow(`SELECT text FROM sync_tombstones WHERE text_hash = ?`, hash).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if text != "" {
		t.Fatalf("打开库后墓碑不该留正文：%q", text)
	}
	if ok, err := db2.NoteTombstoned("demo", "decision", "迁移前留下的被删正文"); err != nil || !ok {
		t.Fatalf("抹正文后仍要能按 hash 认领：%v %v", ok, err)
	}
	if ts, err := db2.TombstonesForSync(0); err != nil || len(ts) != 1 || ts[0].DeletedAt != 500 {
		t.Fatalf("抹正文不该动 deleted_at：%v %v", ts, err)
	}
	// 导出侧也不带正文
	ts, err := db2.TombstonesForSync(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 || ts[0].Text != "" {
		t.Fatalf("导出墓碑应 1 条且不带正文：%+v", ts)
	}
}

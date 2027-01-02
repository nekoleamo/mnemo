package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestSyncRoundTrip 导出→导入的完整闭环：笔记/页搬过去，重复导入幂等。
//
// 这条守的是"同步不该改数据"：第二次导入必须什么都不改（新增 0、更新 0）。
// 跨机器同步最常见的坏味道就是"每同步一次就多一份笔记"，所以幂等是硬要求。
func TestSyncRoundTrip(t *testing.T) {
	srcPath, _ := fixtureDB(t)
	src, err := store.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.AddNote(store.Note{Project: "demo", Kind: "decision", Text: "沙箱里跑构建一律走 sandbox.sh"}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.AddPage(store.Page{
		Project: "demo", Question: "构建失败了怎么查", ContentMD: "先看 exit code，再看 stderr 首行",
		Keywords: "构建 失败", Sessions: []string{"s-not-here"}, Source: "manual", Pinned: true,
	}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, src)

	dir := t.TempDir()
	exp := filepath.Join(dir, "sync.jsonl")
	if out, err := runCLI(t, "sync", "export", "--db", srcPath, "-o", exp); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	st, err := os.Stat(exp)
	if err != nil || st.Size() == 0 {
		t.Fatalf("导出文件为空：%v", err)
	}

	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", exp)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记：新增 1") {
		t.Fatalf("笔记应新增 1 条：\n%s", out)
	}
	if !strings.Contains(out, "页：新增 1") {
		t.Fatalf("页应新增 1 条：\n%s", out)
	}

	// 目标库能查到，且 pinned 不被对端"钉"过来（别人的 pinned 不该管住我的库）
	dst, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := dst.ListNotes("demo", "", "", 10)
	if err != nil || len(notes) != 1 {
		t.Fatalf("目标库笔记数不对：%v %v", notes, err)
	}
	pages, err := dst.ListPages("demo", 10)
	if err != nil || len(pages) != 1 {
		t.Fatalf("目标库页数不对：%v %v", pages, err)
	}
	p := &pages[0]
	if p.Question != "构建失败了怎么查" {
		t.Fatalf("页的问题没搬过来：%q", p.Question)
	}
	if p.Pinned {
		t.Fatal("对端 pinned 的页导入后不该在本机也是 pinned")
	}
	if len(p.Sessions) != 1 || p.Sessions[0] != "s-not-here" {
		t.Fatalf("页的成员会话应一起搬过来：%v", p.Sessions)
	}
	closeDB(t, dst)

	// 第二次导入：必须一条都不新增（幂等）
	out, err = runCLI(t, "sync", "import", "--db", dstPath, "-i", exp)
	if err != nil {
		t.Fatalf("第二次 import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记：新增 0") || !strings.Contains(out, "页：新增 0") {
		t.Fatalf("重复导入必须幂等：\n%s", out)
	}
}

// TestSyncImportDryRun --dry 只统计不落盘。
func TestSyncImportDryRun(t *testing.T) {
	srcPath, _ := fixtureDB(t)
	src, err := store.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.AddNote(store.Note{Project: "demo", Kind: "fact", Text: "dry-run 不该写库"}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, src)
	dir := t.TempDir()
	exp := filepath.Join(dir, "s.jsonl")
	if out, err := runCLI(t, "sync", "export", "--db", srcPath, "-o", exp); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", exp, "--dry")
	if err != nil {
		t.Fatalf("dry import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "dry-run") || !strings.Contains(out, "笔记：新增 1") {
		t.Fatalf("dry-run 输出不对：\n%s", out)
	}
	dst, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupDB(t, dst)
	notes, err := dst.ListNotes("", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("dry-run 不该写库，实际有 %d 条", len(notes))
	}
}

// TestSyncRejectsUnknownKind 认识不了的行必须报错，不能静默跳过（静默跳过多半意味着格式变了）。
func TestSyncRejectsUnknownKind(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "d.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	bad := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(bad, []byte(`{"kind":"event","v":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := runCLI(t, "sync", "import", "--db", dbPath, "-i", bad)
	if err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("未知 kind 应报错，得到：%v", err)
	}
}

// syncLine 造一行 NDJSON（测试直接写文件，比导出更省事，也能造"对端状态更旧/更新"的边界）。
func syncLine(t *testing.T, it store.SyncItem) string {
	t.Helper()
	b, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// TestSyncFacts 事实层的三条硬规则（2026-12-01 补 facts 时定的）：
//
//  1. 来源会话不在本机 ⇒ **导入但 session_id 置空**（不是丢弃，也不许外键违约）；
//  2. 重复导入幂等；
//  3. **不复活**：本机已 superseded、对端还是 active ⇒ 保持 superseded 并记冲突；
//     反过来（本机 active、对端已否定）⇒ 采纳否定方向。
//
// 为什么这条测试值得写：facts 是模型抽的、带时间轴的结论，同步错了会静默改变
// "这个决定现在是什么"，而它正是注入结论行的来源。
func TestSyncFacts(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupDB(t, db)

	fresh := store.Fact{Project: "demo", Subject: "沙箱构建", SubjectRaw: "沙箱里怎么跑构建",
		Claim: "构建一律走 local/sandbox-run.sh", State: "active", SessionID: "01mac-session-not-here",
		BuiltAt: 1000, ValidAt: 1000}
	// 本机已有一条被推翻的事实（验证"不复活"）
	// 本机这条已经被新说法取代（走真实的 UpsertFacts 归并路径：旧的变 superseded）
	if _, _, _, err := db.UpsertFacts([]store.Fact{{Project: "demo", Subject: "模型档位",
		SubjectRaw: "模型档位", Claim: "主模型用 4B", BuiltAt: 500, ValidAt: 500}}); err != nil {
		t.Fatal(err)
	}
	old, err := db.FactByClaim("demo", "模型档位", "主模型用 4B")
	if err != nil || old == nil {
		t.Fatalf("本地事实没插进去：%v %v", old, err)
	}
	if _, _, _, err := db.UpsertFacts([]store.Fact{{Project: "demo", Subject: "模型档位",
		SubjectRaw: "模型档位", Claim: "主模型改用 8B", BuiltAt: 900, ValidAt: 900}}); err != nil {
		t.Fatal(err) // 新结论会把它 supersede
	}
	// 本机 active 的事实（验证"接受否定方向"）
	if _, _, _, err := db.UpsertFacts([]store.Fact{{Project: "demo", Subject: "端口", SubjectRaw: "端口",
		Claim: "重排服务在 18202", BuiltAt: 700, ValidAt: 700}}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)

	body := syncLine(t, store.SyncItem{Kind: "fact", Fact: &fresh, Origin: "mac", Version: 1})
	supersededOld := store.Fact{Project: "demo", Subject: "模型档位", SubjectRaw: "模型档位",
		Claim: "主模型用 4B", State: "active", BuiltAt: 500, ValidAt: 500} // 对端还当它有效
	body += syncLine(t, store.SyncItem{Kind: "fact", Fact: &supersededOld, Origin: "mac", Version: 1})
	neg := store.Fact{Project: "demo", Subject: "端口", SubjectRaw: "端口",
		Claim: "重排服务在 18202", State: "superseded", InvalidAt: 1900, BuiltAt: 700, ValidAt: 700}
	body += syncLine(t, store.SyncItem{Kind: "fact", Fact: &neg, Origin: "mac", Version: 1})
	file := filepath.Join(dir, "facts.jsonl")
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", file)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	// 新事实：导进来了，但来源会话不在本机 ⇒ 计入 dangling
	if !strings.Contains(out, "事实：新增 1（其中来源会话不在本机 1）") {
		t.Fatalf("新事实/悬空会话计数不对：\n%s", out)
	}
	// 不复活
	if !strings.Contains(out, "不复活 1") {
		t.Fatalf("应当拒绝复活一条已被推翻的结论：\n%s", out)
	}
	// 否定方向被采纳
	if !strings.Contains(out, "否定更新 1") {
		t.Fatalf("应采纳对端的否定：\n%s", out)
	}

	db2, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupDB(t, db2)
	got, err := db2.FactByClaim("demo", "沙箱构建", "构建一律走 local/sandbox-run.sh")
	if err != nil || got == nil {
		t.Fatalf("事实没导进来：%v %v", got, err)
	}
	if got.SessionID != "" {
		t.Fatalf("来源会话不在本机时必须置空，实际 %q", got.SessionID)
	}
	keep, err := db2.FactByClaim("demo", "模型档位", "主模型用 4B")
	if err != nil {
		t.Fatal(err)
	}
	if keep == nil || keep.State == "active" {
		t.Fatalf("被推翻的结论不该被复活：%+v", keep)
	}
	port, err := db2.FactByClaim("demo", "端口", "重排服务在 18202")
	if err != nil {
		t.Fatal(err)
	}
	if port == nil || port.State != "superseded" || port.InvalidAt != 1900 {
		t.Fatalf("对端的否定没采纳：%+v", port)
	}

	// 幂等：再导一次什么都不该动
	out, err = runCLI(t, "sync", "import", "--db", dstPath, "-i", file)
	if err != nil {
		t.Fatalf("二次 import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "事实：新增 0") || !strings.Contains(out, "否定更新 0") {
		t.Fatalf("重复导入必须幂等：\n%s", out)
	}
}

// TestSyncNoteMerge 笔记合并：正文相同则按 updated_at 取新，本机 pinned 的拒改。
func TestSyncNoteMerge(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.AddNote(store.Note{Project: "demo", Kind: "decision", State: "pending",
		Text: "构建必须走 sandbox.sh"})
	if err != nil {
		t.Fatal(err)
	}
	pinnedID, err := db.AddNote(store.Note{Project: "demo", Kind: "convention", State: "pending",
		Text: "提交前先跑 gofmt", Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)

	// 对端说这两条都 accepted，且更新时间更晚
	n1 := store.Note{Project: "demo", Kind: "decision", State: "accepted", Text: "构建必须走 sandbox.sh",
		UpdatedAt: store.NowMS() + 60_000}
	n2 := store.Note{Project: "demo", Kind: "convention", State: "accepted", Text: "提交前先跑 gofmt",
		UpdatedAt: store.NowMS() + 60_000}
	file := filepath.Join(dir, "notes.jsonl")
	body := syncLine(t, store.SyncItem{Kind: "note", Note: &n1, Origin: "mac", Version: 1}) +
		syncLine(t, store.SyncItem{Kind: "note", Note: &n2, Origin: "mac", Version: 1})
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", file)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "更新 1") || !strings.Contains(out, "pinned 拒改 1") {
		t.Fatalf("合并计数不对：\n%s", out)
	}

	db2, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupDB(t, db2)
	notes, err := db2.ListNotes("demo", "", "", 10)
	if err != nil || len(notes) != 2 {
		t.Fatalf("笔记数不该变（不能多出一条）：%d %v", len(notes), err)
	}
	for _, n := range notes {
		switch n.ID {
		case id:
			if n.State != "accepted" {
				t.Fatalf("非 pinned 笔记应采纳对端状态，实际 %s", n.State)
			}
		case pinnedID:
			if n.State != "pending" {
				t.Fatalf("pinned 笔记不该被对端改状态，实际 %s", n.State)
			}
		}
	}
}

// TestSyncPositionalPath 位置参数要当文件名用（`docs/教程.md` 一直这么写，而命令以前只认 -o，
// 位置参数被静默忽略 ⇒ 用户以为落盘了、其实写进了 stdout）。
func TestSyncPositionalPath(t *testing.T) {
	srcPath, _ := fixtureDB(t)
	src, err := store.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.AddNote(store.Note{Project: "demo", Kind: "fact", Text: "位置参数要能落盘"}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, src)
	out := filepath.Join(t.TempDir(), "sync-pos.jsonl")
	if o, err := runCLI(t, "sync", "export", "--db", srcPath, out); err != nil {
		t.Fatalf("sync export <path>: %v\n%s", err, o)
	}
	st, err := os.Stat(out)
	if err != nil || st.Size() == 0 {
		t.Fatalf("位置参数应落盘：%v", err)
	}
	// 同时给位置参数和 --out 要报错，不能悄悄选一个
	if _, err := runCLI(t, "sync", "export", "--db", srcPath, out, "-o", "/tmp/别的.jsonl"); err == nil {
		t.Fatal("位置参数与 --out 冲突时应报错")
	}
}

// TestSyncCarriesNoteRels 声明边必须跟着笔记一起搬（v19 前的最大缺口）。
//
// 为什么钉：以前 sync 只搬笔记正文与状态，**边不搬** —— 一台机器上 supersede 了一条旧结论，
// 另一台仍把旧结论当有效结论召回，两边各自维护一套 supersedes 链。记忆分裂比单条错更糟。
// 同时守 source_foreign：对面的来源会话在本机不存在，那是**正常形态**（sync 只搬结论层），
// 不许把它记成 orphan。
func TestSyncCarriesNoteRels(t *testing.T) {
	src, _ := fixtureDB(t)
	dst, _ := fixtureDB(t)
	sdb, err := store.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	oldID, err := sdb.AddNote(store.Note{Project: "demo", Kind: "decision", Text: "默认用 0.6B 模型",
		SourceSession: "session-only-on-src"})
	if err != nil {
		t.Fatal(err)
	}
	newID, err := sdb.AddNote(store.Note{Project: "demo", Kind: "decision", Text: "默认改用 4B 模型"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.DeclareNoteRel(store.NoteRel{Src: newID, Dst: oldID, Kind: "supersedes",
		Evidence: "换模型了，0.6B 不够"}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, sdb)

	out := filepath.Join(t.TempDir(), "sync.jsonl")
	if o, err := runCLI(t, "sync", "export", "--db", src, "--out", out); err != nil {
		t.Fatalf("export: %v\n%s", err, o)
	}
	if o, err := runCLI(t, "sync", "import", "--db", dst, "--in", out); err != nil {
		t.Fatalf("import: %v\n%s", err, o)
	} else if !strings.Contains(o, "声明边") {
		t.Fatalf("导入摘要要报声明边条数：\n%s", o)
	}

	ddb, err := store.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupDB(t, ddb)
	// 旧结论在对面也必须退出召回（边搬过来了 → supersedes 生效）
	notes, err := ddb.ListNotes("demo", "", "accepted", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		if n.Text == "默认用 0.6B 模型" {
			t.Fatalf("旧结论应对端也是 superseded，却在 accepted 里：%+v", n)
		}
	}
	// 来源会话在本机不存在 → source_foreign=1，且不报成 orphan
	all, err := ddb.ListNotes("demo", "", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	var sawForeign bool
	for _, n := range all {
		if n.Text == "默认用 0.6B 模型" && n.SourceForeign {
			sawForeign = true
		}
	}
	if !sawForeign {
		t.Fatalf("来源在对面机器的结论应标 source_foreign：%+v", all)
	}
	issues, err := ddb.AuditNotes(100, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range issues {
		if it.Code == "orphan" {
			t.Fatalf("跨机同步来的结论不该报 orphan：%+v", it)
		}
	}
}

// TestSyncTombstoneRoundTrip CLI 墓碑接线：export 发 kind=tombstone（不带被删正文）、
// import 记墓碑并拦下同认领键 note（不复活）、--apply-tombstones 才做删除传播。
func TestSyncTombstoneRoundTrip(t *testing.T) {
	srcPath, _ := fixtureDB(t)
	src, err := store.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	const text = "构建必须走 sandbox.sh"
	id, err := src.AddNote(store.Note{Project: "demo", Kind: "decision", Text: text})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := src.DeleteNote(id); err != nil || !ok {
		t.Fatalf("DeleteNote: ok=%v err=%v", ok, err)
	}
	closeDB(t, src)

	dir := t.TempDir()
	exp := filepath.Join(dir, "tomb.jsonl")
	if out, err := runCLI(t, "sync", "export", "--db", srcPath, "-o", exp); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	b, err := os.ReadFile(exp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"kind":"tombstone"`) {
		t.Fatalf("export 应发 kind=tombstone：\n%s", b)
	}
	if strings.Contains(string(b), text) {
		t.Fatalf("export 不该带被删正文：\n%s", b)
	}

	// 默认（无 --apply-tombstones）：只记墓碑不删本地笔记
	dstNoApply := filepath.Join(dir, "noapply.db")
	if out, err := runCLI(t, "init", "--db", dstNoApply, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstNoApply)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "demo", Kind: "decision", Text: text}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)
	out, err := runCLI(t, "sync", "import", "--db", dstNoApply, "-i", exp)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "墓碑：新增 1") || !strings.Contains(out, "删除传播 0") {
		t.Fatalf("默认只记墓碑不删本地笔记：\n%s", out)
	}
	db2, err := store.Open(dstNoApply)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := db2.ListNotes("demo", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 {
		t.Fatalf("默认导入墓碑不该删本地笔记，实际 %d 条", len(notes))
	}
	closeDB(t, db2)

	// 同认领键的 note 再进来：被墓碑拦下，不新增/不复活
	noteLine := syncLine(t, store.SyncItem{Kind: "note", Note: &store.Note{Project: "demo", Kind: "decision",
		State: "accepted", Text: text, UpdatedAt: store.NowMS() + 60_000}, Origin: "mac", Version: 1})
	nf := filepath.Join(dir, "note.jsonl")
	if err := os.WriteFile(nf, []byte(noteLine), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "sync", "import", "--db", dstNoApply, "-i", nf)
	if err != nil {
		t.Fatalf("import note: %v\n%s", err, out)
	}
	if !strings.Contains(out, "墓碑拦下 1") {
		t.Fatalf("墓碑应拦下同认领键的 note（不复活）：\n%s", out)
	}

	// --apply-tombstones：删除传播删掉本地同认领键笔记
	dstApply := filepath.Join(dir, "apply.db")
	if out, err := runCLI(t, "init", "--db", dstApply, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db3, err := store.Open(dstApply)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db3.AddNote(store.Note{Project: "demo", Kind: "decision", Text: text}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, db3)
	out, err = runCLI(t, "sync", "import", "--db", dstApply, "-i", exp, "--apply-tombstones", "--no-reindex")
	if err != nil {
		t.Fatalf("import --apply-tombstones: %v\n%s", err, out)
	}
	if !strings.Contains(out, "删除传播 1") {
		t.Fatalf("--apply-tombstones 应做删除传播 1：\n%s", out)
	}
	db4, err := store.Open(dstApply)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupDB(t, db4)
	notes, err = db4.ListNotes("demo", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("删除传播后本地同认领键笔记应已删，实际剩 %d 条", len(notes))
	}
}

// TestPrintBadFiles maintain 两个调用点用的坏文件出口：无坏文件不打印，
// 有坏文件时必须露计数与逐条路径原因（不能静默跳过）。
func TestPrintBadFiles(t *testing.T) {
	var b strings.Builder
	printBadFiles(&b, runStats{})
	if b.String() != "" {
		t.Fatalf("无坏文件不该打印：%q", b.String())
	}
	b.Reset()
	printBadFiles(&b, runStats{BadFiles: 1, BadPaths: []string{"/x/bad.jsonl: 损坏"}})
	if !strings.Contains(b.String(), "坏文件 1") || !strings.Contains(b.String(), "/x/bad.jsonl: 损坏") {
		t.Fatalf("坏文件计数与路径原因都要打印：%q", b.String())
	}
}

// closeDB 关库并断言无错：go-test-err-swallowed —— 测试里 Close 的错误也不能吞。
func closeDB(t *testing.T, db *store.DB) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
}

// cleanupDB 延迟关库（defer 里不能用 Fatalf，用 Errorf 记下）。
func cleanupDB(t *testing.T, db *store.DB) {
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
}

// TestSyncNoteEmptyStateConverges 对端 note 不带 state（老版本导出 / 手写 jsonl）时，
// 空 state 视同「没提状态」按本机 state 补齐：同一份内容重复导入必须收敛到「已存在」，
// 不能每轮都计一次「更新」（hash 永远不等 + UpdateNoteFromSync 0 行生效 = 永不收敛）。
func TestSyncNoteEmptyStateConverges(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "demo", Kind: "decision", State: "accepted",
		Text: "构建必须走 sandbox.sh", Tags: "build", UpdatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)

	// 对端：同一份内容但 state 缺省、时间更新（旧版本导出的典型形态）
	peer := store.Note{Project: "demo", Kind: "decision", Text: "构建必须走 sandbox.sh",
		Tags: "build", UpdatedAt: store.NowMS() + 60_000}
	file := filepath.Join(dir, "notes.jsonl")
	if err := os.WriteFile(file, []byte(syncLine(t, store.SyncItem{Kind: "note", Note: &peer, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 2; round++ {
		out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", file, "--no-reindex")
		if err != nil {
			t.Fatalf("第 %d 轮 import: %v\n%s", round, err, out)
		}
		if !strings.Contains(out, "笔记：新增 0、更新 0、已存在 1") {
			t.Fatalf("第 %d 轮应计已存在 1（空 state 视同未改）：\n%s", round, out)
		}
	}

	// 空 state 但内容真变了（tags 不同）：只更新一轮，第二轮必须收敛到已存在
	peer2 := peer
	peer2.Tags = "build,sandbox"
	file2 := filepath.Join(dir, "notes2.jsonl")
	if err := os.WriteFile(file2, []byte(syncLine(t, store.SyncItem{Kind: "note", Note: &peer2, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", file2, "--no-reindex")
	if err != nil {
		t.Fatalf("tags 变更 import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记：新增 0、更新 1、已存在 0") {
		t.Fatalf("tags 真变了应计更新 1：\n%s", out)
	}
	out, err = runCLI(t, "sync", "import", "--db", dstPath, "-i", file2, "--no-reindex")
	if err != nil {
		t.Fatalf("二次 import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记：新增 0、更新 0、已存在 1") {
		t.Fatalf("二次导入必须收敛到已存在：\n%s", out)
	}

	db2, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupDB(t, db2)
	notes, err := db2.ListNotes("demo", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].State != "accepted" || notes[0].Tags != "build,sandbox" {
		t.Fatalf("本地笔记应保留 accepted 且采纳新 tags：%+v", notes)
	}
}

// TestSyncFactEmptyStateDryMatchesApply 对端 fact 不带 state（空串）时，--dry 预演与真实导入
// 必须同一口径（空 state 缺省成 active）：本机 active ⇒ 都是「已存在」，本机 superseded ⇒
// 都是「不复活」。旧的 dry 直比原始空串，会把两者都算成「否定更新」，系统性误导预演。
func TestSyncFactEmptyStateDryMatchesApply(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := db.UpsertFacts([]store.Fact{
		{Project: "demo", Subject: "端口", SubjectRaw: "端口", Claim: "重排服务在 18202", BuiltAt: 700, ValidAt: 700},
		{Project: "demo", Subject: "模型档位", SubjectRaw: "模型档位", Claim: "主模型用 4B", BuiltAt: 500, ValidAt: 500},
	}); err != nil {
		t.Fatal(err)
	}
	// 后一条取代前一条，本机「模型档位/主模型用 4B」变成 superseded
	if _, _, _, err := db.UpsertFacts([]store.Fact{{Project: "demo", Subject: "模型档位",
		SubjectRaw: "模型档位", Claim: "主模型改用 8B", BuiltAt: 900, ValidAt: 900}}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)

	// 对端两条都不带 state（老版本导出 / 手写 jsonl）
	body := ""
	for _, f := range []store.Fact{
		{Project: "demo", Subject: "端口", SubjectRaw: "端口", Claim: "重排服务在 18202", BuiltAt: 700, ValidAt: 700},
		{Project: "demo", Subject: "模型档位", SubjectRaw: "模型档位", Claim: "主模型用 4B", BuiltAt: 500, ValidAt: 500},
	} {
		f := f
		body += syncLine(t, store.SyncItem{Kind: "fact", Fact: &f, Origin: "mac", Version: 1})
	}
	file := filepath.Join(dir, "facts.jsonl")
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []string{"--dry", ""} {
		args := []string{"sync", "import", "--db", dstPath, "-i", file}
		if dry != "" {
			args = append(args, dry)
		}
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("import %s: %v\n%s", dry, err, out)
		}
		if !strings.Contains(out, "事实：新增 0（其中来源会话不在本机 0）、否定更新 0、已存在 1、不复活 1") {
			t.Fatalf("import %s 事实计数不对（空 state 应缺省 active）：\n%s", dry, out)
		}
	}
}

// TestSyncDryMatchesApplyFactProjectDefault 对端 fact 不带 project（空串）时，--dry 预演
// 必须与 ImportFact 同口径（project 缺省 "*"）：本机 "*" 下已有同认领键的事实 ⇒ 两边都是
// 「已存在 1」；旧的 dry 直接拿空 project 查库认领不到，系统性误报「新增 1」。
func TestSyncDryMatchesApplyFactProjectDefault(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	// 经 ImportFact 落一条 project 缺省为 "*" 的事实
	if res, err := db.ImportFact(store.Fact{Subject: "端口", Claim: "重排服务在 18202", BuiltAt: 700}); err != nil || res != store.ImportNew {
		t.Fatalf("seed fact: %v %v", res, err)
	}
	closeDB(t, db)

	f := store.Fact{Subject: "端口", Claim: "重排服务在 18202", BuiltAt: 700}
	file := filepath.Join(dir, "fact-empty-project.jsonl")
	if err := os.WriteFile(file, []byte(syncLine(t, store.SyncItem{Kind: "fact", Fact: &f, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []string{"--dry", ""} {
		args := []string{"sync", "import", "--db", dstPath, "-i", file}
		if dry != "" {
			args = append(args, dry)
		}
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("import %s: %v\n%s", dry, err, out)
		}
		if !strings.Contains(out, "事实：新增 0（其中来源会话不在本机 0）、否定更新 0、已存在 1、不复活 0") {
			t.Fatalf("import %s 空 project 应与真跑同算已存在：\n%s", dry, out)
		}
	}
}

// TestSyncDryMatchesApplyFactInvalid 缺 claim/subject 的非法 fact：--dry 预演必须与真跑
// 一样报错（旧 dry 不校验，预演显示能进、真跑报错）。
func TestSyncDryMatchesApplyFactInvalid(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	f := store.Fact{Project: "demo", Subject: "端口"} // 缺 claim
	file := filepath.Join(dir, "fact-invalid.jsonl")
	if err := os.WriteFile(file, []byte(syncLine(t, store.SyncItem{Kind: "fact", Fact: &f, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []string{"--dry", ""} {
		args := []string{"sync", "import", "--db", dstPath, "-i", file}
		if dry != "" {
			args = append(args, dry)
		}
		if out, err := runCLI(t, args...); err == nil {
			t.Fatalf("import %s 缺 claim 应报错，得到：\n%s", dry, out)
		}
	}
}

// TestSyncDryMatchesApplyQuery 合成问的 --dry 预演必须与 ImportQuery 同口径：
// 已在的 (session_id, q_norm) 计「已存在」，会话不在本机（含空 session_id）计「会话不在本地」。
func TestSyncDryMatchesApplyQuery(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','')`); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(store.SessionRow{ID: "s-q", SourceID: "pi", Harness: "pi", Project: "demo", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)

	q := store.SyncQuery{SessionID: "s-q", Q: "怎么跑测试", CreatedAt: 1000}
	file := filepath.Join(dir, "query.jsonl")
	if err := os.WriteFile(file, []byte(syncLine(t, store.SyncItem{Kind: "query", Query: &q, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		dry  string
		want string
	}{
		{"--dry", "合成问：新增 1、已存在 0、会话不在本地 0"},
		{"", "合成问：新增 1、已存在 0、会话不在本地 0"},
		{"--dry", "合成问：新增 0、已存在 1、会话不在本地 0"},
		{"", "合成问：新增 0、已存在 1、会话不在本地 0"},
	}
	for i, st := range steps {
		args := []string{"sync", "import", "--db", dstPath, "-i", file}
		if st.dry != "" {
			args = append(args, st.dry)
		}
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("step %d (%s): %v\n%s", i, st.dry, err, out)
		}
		if !strings.Contains(out, st.want) {
			t.Fatalf("step %d (%s) 合成问计数不对，want %q：\n%s", i, st.dry, st.want, out)
		}
	}

	// 会话不在本机（含空 session_id）
	body := syncLine(t, store.SyncItem{Kind: "query", Query: &store.SyncQuery{SessionID: "s-missing", Q: "无会话", CreatedAt: 1}, Origin: "mac", Version: 1}) + syncLine(t, store.SyncItem{Kind: "query", Query: &store.SyncQuery{SessionID: "", Q: "空会话", CreatedAt: 1}, Origin: "mac", Version: 1})
	noSess := filepath.Join(dir, "query-nosession.jsonl")
	if err := os.WriteFile(noSess, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []string{"--dry", ""} {
		args := []string{"sync", "import", "--db", dstPath, "-i", noSess}
		if dry != "" {
			args = append(args, dry)
		}
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("import %s: %v\n%s", dry, err, out)
		}
		if !strings.Contains(out, "合成问：新增 0、已存在 0、会话不在本地 2") {
			t.Fatalf("import %s 会话不在本地计数不对：\n%s", dry, out)
		}
	}
}

// TestSyncDryMatchesApplyNoteRel 声明边的 --dry 预演必须与 DeclareNoteRel 同口径：
// 已存在的边计「已存在」（旧 dry 一律计「新增」），非法边（缺证据）与真跑一样报错。
func TestSyncDryMatchesApplyNoteRel(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "demo", Kind: "decision", Text: "默认用 0.6B 模型"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "demo", Kind: "decision", Text: "默认改用 4B 模型"}); err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)

	rel := store.SyncNoteRel{
		Src:      store.NoteRef{Project: "demo", Kind: "decision", Text: "默认改用 4B 模型"},
		Dst:      store.NoteRef{Project: "demo", Kind: "decision", Text: "默认用 0.6B 模型"},
		Kind:     "supersedes",
		Evidence: "换模型了，0.6B 不够",
	}
	file := filepath.Join(dir, "rel.jsonl")
	if err := os.WriteFile(file, []byte(syncLine(t, store.SyncItem{Kind: "note_rel", Rel: &rel, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		dry  string
		want string
	}{
		{"--dry", "声明边：新增 1、已存在 0、两端没都在本机 0"},
		{"", "声明边：新增 1、已存在 0、两端没都在本机 0"},
		{"--dry", "声明边：新增 0、已存在 1、两端没都在本机 0"},
		{"", "声明边：新增 0、已存在 1、两端没都在本机 0"},
	}
	for i, st := range steps {
		args := []string{"sync", "import", "--db", dstPath, "-i", file}
		if st.dry != "" {
			args = append(args, st.dry)
		}
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("step %d (%s): %v\n%s", i, st.dry, err, out)
		}
		if !strings.Contains(out, st.want) {
			t.Fatalf("step %d (%s) 声明边计数不对，want %q：\n%s", i, st.dry, st.want, out)
		}
	}

	// 非法边（缺证据）：预演与真跑一样报错
	bad := rel
	bad.Evidence = ""
	badFile := filepath.Join(dir, "rel-bad.jsonl")
	if err := os.WriteFile(badFile, []byte(syncLine(t, store.SyncItem{Kind: "note_rel", Rel: &bad, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []string{"--dry", ""} {
		args := []string{"sync", "import", "--db", dstPath, "-i", badFile}
		if dry != "" {
			args = append(args, dry)
		}
		if out, err := runCLI(t, args...); err == nil {
			t.Fatalf("import %s 缺证据的声明边应报错，得到：\n%s", dry, out)
		}
	}
}

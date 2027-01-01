package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestSyncNoteHashAndConflict P5 ②③④：认领比较双判（updatedAt + 内容 hash）、
// 冲突记账与清单、import 尾部自动重索引（--no-reindex 可关）。
func TestSyncNoteHashAndConflict(t *testing.T) {
	dir := t.TempDir()
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.AddNote(store.Note{Project: "demo", Kind: "decision", State: "accepted",
		Text: "构建必须走 sandbox.sh", Tags: "构建"})
	if err != nil {
		t.Fatal(err)
	}
	cur, err := db.NoteByTextKind("demo", "decision", "构建必须走 sandbox.sh")
	if err != nil || cur == nil {
		t.Fatalf("认领不到刚写的笔记：%v", err)
	}
	db.Close()

	// ① 内容 hash 相同（正文/状态/标签都没变），对端口径更新时间更晚 → 仍是「已存在」，不覆盖
	same := store.Note{Project: "demo", Kind: "decision", State: "accepted", Tags: "构建",
		Text: "构建必须走 sandbox.sh", UpdatedAt: cur.UpdatedAt + 60_000}
	// ② 状态相反 + 对端更旧（时钟漂移的旧副本）→ 记冲突、不覆盖
	older := store.Note{Project: "demo", Kind: "decision", State: "rejected", Tags: "构建",
		Text: "构建必须走 sandbox.sh", UpdatedAt: cur.UpdatedAt - 1_000}
	file := filepath.Join(dir, "notes.jsonl")
	body := syncLine(t, store.SyncItem{Kind: "note", Note: &same, Origin: "mac", Version: 1}) +
		syncLine(t, store.SyncItem{Kind: "note", Note: &older, Origin: "mac", Version: 1})
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", file)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已存在 1") || !strings.Contains(out, "冲突 1") {
		t.Fatalf("双判计数不对：\n%s", out)
	}
	if !strings.Contains(out, "需要人裁决") || !strings.Contains(out, "构建必须走 sandbox.sh") {
		t.Fatalf("冲突清单没输出：\n%s", out)
	}
	if !strings.Contains(out, "重索引：笔记") {
		t.Fatalf("import 尾部该自动重索引：\n%s", out)
	}

	db2, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	got, err := db2.NoteByTextKind("demo", "decision", "构建必须走 sandbox.sh")
	if err != nil || got == nil {
		t.Fatalf("认领失败：%v", err)
	}
	if got.ID != id || got.State != "accepted" || got.UpdatedAt != cur.UpdatedAt {
		t.Fatalf("冲突/重复导入不该改本机笔记：%+v（原 %+v）", got, cur)
	}

	// ③ --no-reindex 关掉尾部重索引
	one := store.Note{Project: "demo", Kind: "fact", State: "accepted",
		Text: "no-reindex 开关测试", UpdatedAt: time.Now().UnixMilli() + 5_000}
	file2 := filepath.Join(dir, "one.jsonl")
	if err := os.WriteFile(file2, []byte(syncLine(t, store.SyncItem{Kind: "note", Note: &one, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	out2, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", file2, "--no-reindex")
	if err != nil {
		t.Fatalf("import --no-reindex: %v\n%s", err, out2)
	}
	if strings.Contains(out2, "重索引") {
		t.Fatalf("--no-reindex 不该重索引：\n%s", out2)
	}
}

// TestSyncNoteTagUpdate 标签变更（正文/状态不变，hash 因标签不同而不同、时间前进）必须采纳：
// 不能按 dup 静默丢弃（2027-01-01 债务：sync-tag-dup）。
func TestSyncNoteTagUpdate(t *testing.T) {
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
		Text: "构建必须走 sandbox.sh", Tags: "构建"}); err != nil {
		t.Fatal(err)
	}
	cur, err := db.NoteByTextKind("demo", "decision", "构建必须走 sandbox.sh")
	if err != nil || cur == nil {
		t.Fatalf("认领不到刚写的笔记：%v", err)
	}
	db.Close()

	// 同正文、同状态，仅标签变更且时间前进 → 采纳（更新 1，不是已存在）
	next := store.Note{Project: "demo", Kind: "decision", State: "accepted", Tags: "构建,同步",
		Text: "构建必须走 sandbox.sh", UpdatedAt: cur.UpdatedAt + 60_000}
	file := filepath.Join(dir, "tag.jsonl")
	if err := os.WriteFile(file, []byte(syncLine(t, store.SyncItem{Kind: "note", Note: &next, Origin: "mac", Version: 1})), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", file, "--no-reindex")
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "更新 1") || strings.Contains(out, "已存在 1") {
		t.Fatalf("标签变更应计更新而不是已存在：\n%s", out)
	}
	db2, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	got, err := db2.NoteByTextKind("demo", "decision", "构建必须走 sandbox.sh")
	if err != nil || got == nil {
		t.Fatalf("认领失败：%v", err)
	}
	if got.Tags != "构建,同步" || got.UpdatedAt != next.UpdatedAt {
		t.Fatalf("标签变更应落库：%+v", got)
	}
}

// TestSyncTombstoneDryPreview dry 预演复用 ImportTombstone 的认领口径：导出侧墓碑只带
// text_hash（不带正文）时也能认出本地同认领键的笔记（2027-01-01 债务：dry-tombstone-count）。
func TestSyncTombstoneDryPreview(t *testing.T) {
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
	src.Close()

	dir := t.TempDir()
	exp := filepath.Join(dir, "tomb.jsonl")
	if out, err := runCLI(t, "sync", "export", "--db", srcPath, "-o", exp); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	b, err := os.ReadFile(exp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), text) {
		t.Fatalf("export 不该带被删正文：\n%s", b)
	}

	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "demo", Kind: "decision", Text: text}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// dry + --apply-tombstones：hash-only 墓碑认领命中 → 预演「删除传播 1」
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", exp, "--dry", "--apply-tombstones")
	if err != nil {
		t.Fatalf("import --dry --apply-tombstones: %v\n%s", err, out)
	}
	if !strings.Contains(out, "删除传播 1") || !strings.Contains(out, "墓碑：新增 0") {
		t.Fatalf("dry 预演应认出 hash-only 墓碑的删除传播：\n%s", out)
	}
	// dry 不写入：笔记还在、也没记下墓碑
	db2, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if notes, err := db2.ListNotes("demo", "", "", 10); err != nil || len(notes) != 1 {
		t.Fatalf("dry 不该删本地笔记：len=%d err=%v", len(notes), err)
	}
	if ts, err := db2.TombstonesForSync(0); err != nil || len(ts) != 0 {
		t.Fatalf("dry 不该记墓碑：%+v %v", ts, err)
	}
	db2.Close()

	// dry 不带 --apply-tombstones：只计新增、不做删除传播
	out, err = runCLI(t, "sync", "import", "--db", dstPath, "-i", exp, "--dry")
	if err != nil {
		t.Fatalf("import --dry: %v\n%s", err, out)
	}
	if !strings.Contains(out, "墓碑：新增 1") || !strings.Contains(out, "删除传播 0") {
		t.Fatalf("dry 无 --apply-tombstones 不该计删除传播：\n%s", out)
	}

	// 真跑记下墓碑后，再 dry 应计「已存在 1」（不能恒报新增）
	if out, err = runCLI(t, "sync", "import", "--db", dstPath, "-i", exp, "--no-reindex"); err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	out, err = runCLI(t, "sync", "import", "--db", dstPath, "-i", exp, "--dry")
	if err != nil {
		t.Fatalf("import --dry2: %v\n%s", err, out)
	}
	if !strings.Contains(out, "墓碑：新增 0、已存在 1") {
		t.Fatalf("dry 应认出已存在的墓碑（不能恒计新增）：\n%s", out)
	}
}

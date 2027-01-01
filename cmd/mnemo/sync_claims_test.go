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

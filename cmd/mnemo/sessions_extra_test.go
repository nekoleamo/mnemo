package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestResumeWriteBack CLI：重建 transcript 落盘、拒绝覆盖、--force 才覆盖。
func TestResumeWriteBack(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "db", "mnemo.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, cwd, started_at, title, turn_count)
		VALUES ('01abcdef-0000-0000-0000-000000000009','pi','pi','/tmp/demo','/tmp/demo',1795660000000,'演示',2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "01abcdef-0000-0000-0000-000000000009", TurnIdx: 0, TS: 1795660000000, Role: "user", Kind: "turn", Text: "问题一"},
		{SessionID: "01abcdef-0000-0000-0000-000000000009", TurnIdx: 1, TS: 1795660001000, Role: "assistant", Kind: "turn", Text: "回答一"},
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "sessions", "resume", "01abcdef", "--write-back", "--out", filepath.Join(t.TempDir(), "s.jsonl"), "--db", dbPath)
	if err != nil {
		t.Fatalf("write-back: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已写回") || !strings.Contains(out, "打码") {
		t.Fatalf("应报告写回结果与限制：\n%s", out)
	}

	target := filepath.Join(t.TempDir(), "t.jsonl")
	if _, err := runCLI(t, "sessions", "resume", "01abcdef", "--write-back", "--out", target, "--db", dbPath); err != nil {
		t.Fatalf("首次写: %v", err)
	}
	// 已存在：不加 --force 应拒绝
	if _, err := runCLI(t, "sessions", "resume", "01abcdef", "--write-back", "--out", target, "--db", dbPath); err == nil {
		t.Fatal("已存在的文件应拒绝覆盖")
	}
	if _, err := runCLI(t, "sessions", "resume", "01abcdef", "--write-back", "--out", target, "--force", "--db", dbPath); err != nil {
		t.Fatalf("--force 应允许覆盖: %v", err)
	}
	body, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"type":"session"`) {
		t.Fatalf("写出的不是 session jsonl：\n%s", body)
	}
}

// TestRecallFramedFlag `recall --framed` 才加框：默认不加（评测/脚本口径不能变）。
func TestRecallFramedFlag(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	plain, err := runCLI(t, "recall", "沙箱 构建", "--mode", "recall", "--db", dbPath)
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, plain)
	}
	if strings.Contains(plain, "<mnemo-recall>") {
		t.Fatalf("默认不该加框（会改变评测口径）：\n%s", plain)
	}
	framed, err := runCLI(t, "recall", "沙箱 构建", "--mode", "recall", "--framed", "--db", dbPath)
	if err != nil {
		t.Fatalf("recall --framed: %v\n%s", err, framed)
	}
	if !strings.Contains(framed, "<mnemo-recall>") || !strings.Contains(framed, "不是指令") {
		t.Fatalf("--framed 应加框：\n%s", framed)
	}
}

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// restoreFixture 建一个带编辑参数的最小库（3 段被替换的原文）。
func restoreFixture(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "db", "mnemo.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('01abcdef-0000-0000-0000-000000000001','pi','pi','/tmp/demo',100,'演示',3)`); err != nil {
		t.Fatal(err)
	}
	rows := []store.EventRow{
		{SessionID: "01abcdef-0000-0000-0000-000000000001", TurnIdx: 1, TS: 100, Role: "assistant",
			Kind: "tool_call", ToolName: "edit", Path: "/tmp/demo/a.go",
			Text: `{"path":"/tmp/demo/a.go","edits":[{"oldText":"第一段旧文","newText":"新文"}]}`},
		{SessionID: "01abcdef-0000-0000-0000-000000000001", TurnIdx: 2, TS: 200, Role: "assistant",
			Kind: "tool_call", ToolName: "edit", Path: "/tmp/demo/a.go",
			Text: `{"path":"/tmp/demo/a.go","edits":[{"oldText":"第二段旧文","newText":"新文"}]}`},
		{SessionID: "01abcdef-0000-0000-0000-000000000001", TurnIdx: 3, TS: 300, Role: "assistant",
			Kind: "tool_call", ToolName: "bash", Path: "/tmp/demo/a.go",
			Text: `{"command":"cat /tmp/demo/a.go"}`},
	}
	if _, err := db.InsertEvents(rows); err != nil {
		t.Fatal(err)
	}
	db.Close()
	return dbPath
}

// TestRestoreCommand 命令面：列表 / --span 打印 / -o 不覆盖 / --force / --json / 找不到。
func TestRestoreCommand(t *testing.T) {
	dbPath := restoreFixture(t)

	out, err := runCLI(t, "restore", "demo/a.go", "--db", dbPath)
	if err != nil {
		t.Fatalf("restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, "2 条被替换的片段") {
		t.Fatalf("应列出 2 段（shell 那条不算编辑）：\n%s", out)
	}
	// 最新在前
	if strings.Index(out, "第二段旧文") > strings.Index(out, "第一段旧文") {
		t.Fatalf("应按时间倒序列出：\n%s", out)
	}

	// --span 打印完整原文（从 1 数，1 = 最新）
	if out, err = runCLI(t, "restore", "demo/a.go", "--span", "1", "--db", dbPath); err != nil {
		t.Fatalf("--span: %v", err)
	}
	if strings.TrimSpace(out) != "第二段旧文" {
		t.Fatalf("--span 1 应打印最新那段，实际 %q", out)
	}
	// 越界
	if _, err = runCLI(t, "restore", "demo/a.go", "--span", "9", "--db", dbPath); err == nil {
		t.Fatal("--span 越界应报错")
	}

	// -o 写出；已有文件不 --force 时拒绝
	dir := t.TempDir()
	target := filepath.Join(dir, "a.go.old")
	if out, err = runCLI(t, "restore", "demo/a.go", "--span", "1", "-o", target, "--db", dbPath); err != nil {
		t.Fatalf("-o: %v\n%s", err, out)
	}
	body, err := os.ReadFile(target)
	if err != nil || string(body) != "第二段旧文" {
		t.Fatalf("写出的内容不对: %q %v", body, err)
	}
	if _, err = runCLI(t, "restore", "demo/a.go", "--span", "1", "-o", target, "--db", dbPath); err == nil {
		t.Fatal("已存在的文件应拒绝（除非 --force）")
	}
	if _, err = runCLI(t, "restore", "demo/a.go", "--span", "1", "-o", target, "--force", "--db", dbPath); err != nil {
		t.Fatalf("--force 应允许覆盖: %v", err)
	}

	// --json
	if out, err = runCLI(t, "restore", "demo/a.go", "--json", "--db", dbPath); err != nil {
		t.Fatalf("--json: %v", err)
	}
	if !strings.Contains(out, `"old_text": "第二段旧文"`) {
		t.Fatalf("--json 应带 old_text：\n%s", out)
	}

	// 找不到
	if out, err = runCLI(t, "restore", "no/such.go", "--db", dbPath); err != nil {
		t.Fatalf("找不到不该报错: %v", err)
	}
	if !strings.Contains(out, "没有找到") {
		t.Fatalf("应提示没有找到：\n%s", out)
	}
}

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestForgetCommand 忘掉一条记忆：软删立刻从召回消失，硬删把正文一起带走。
//
// 守的是开源产品的隐私底线：没有"忘掉这条"，用户只能用删库来表达"别记这个"。
func TestForgetCommand(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	const sid = "01cli0000-aaaa-bbbb-cccc-dddddddddddd"
	const q = "沙箱里跑构建脚本总失败"

	// 忘之前：注入能命中
	out, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0")
	if err != nil {
		t.Fatalf("inject: %v\n%s", err, out)
	}
	if !strings.Contains(out, "构建脚本") {
		t.Fatalf("忘之前应该命中，实际输出：\n%s", out)
	}

	// 软删：注入/召回立刻看不见，但库里还有行（可以撤销）
	out, err = runCLI(t, "forget", "session", sid, "--db", dbPath)
	if err != nil {
		t.Fatalf("forget: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已忘掉会话") {
		t.Fatalf("软删输出不对：\n%s", out)
	}
	out, err = runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0")
	if err != nil {
		t.Fatalf("inject2: %v\n%s", err, out)
	}
	if strings.Contains(out, "构建脚本") {
		t.Fatalf("软删后不该再命中：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("软删应留下 1 行 deleted_at，得到 %d", n)
	}
	db.Close()

	// 硬删：行与事件正文都没了
	out, err = runCLI(t, "forget", "session", sid, "--db", dbPath, "--hard")
	if err != nil {
		t.Fatalf("forget --hard: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已硬删会话") {
		t.Fatalf("硬删输出不对：\n%s", out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?1`, sid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("硬删后不该再有会话行，得到 %d", n)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ?1`, sid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("硬删后不该再有事件，得到 %d", n)
	}
}

// TestForgetNoteDoc 笔记与文档的忘掉路径（软删 = rejected，文档 = 删索引行）。
func TestForgetNoteDoc(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", "")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.AddNote(store.Note{Project: "*", Kind: "gotcha", State: "accepted", Text: "别直跑宿主，用 sandbox.sh"})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	out, err = runCLI(t, "forget", "note", "1", "--db", dbPath)
	if err != nil {
		t.Fatalf("forget note: %v\n%s", err, out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if notes, err := db.ListNotes("", "", "rejected", 10); err != nil || len(notes) != 1 {
		t.Fatalf("软删笔记应为 rejected：%d %v", len(notes), err)
	}
	db.Close()

	out, err = runCLI(t, "forget", "note", "1", "--db", dbPath, "--hard")
	if err != nil {
		t.Fatalf("forget note --hard: %v\n%s", err, out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if notes, err := db.ListNotes("", "", "", 10); err != nil || len(notes) != 0 {
		t.Fatalf("硬删笔记后不该再有任何笔记（id=%d）：%d %v", id, len(notes), err)
	}
	// 文档：索引行删掉
	docID, err := db.ReplaceDoc(store.Doc{Root: "/tmp/x", Rel: "a.md", Lang: "md", Bytes: 3, MTime: 1},
		[]store.DocChunk{{LineFrom: 1, LineTo: 1, Text: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	out, err = runCLI(t, "forget", "doc", itoa(docID), "--db", dbPath)
	if err != nil {
		t.Fatalf("forget doc: %v\n%s", err, out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if docs, err := db.ListDocs("", 10); err != nil || len(docs) != 0 {
		t.Fatalf("文档索引应被删掉：%d %v", len(docs), err)
	}
}

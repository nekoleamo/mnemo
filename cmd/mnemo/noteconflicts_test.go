package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// `note conflicts` 与 `note ls --at`：判边之后能裁决、结论能按时间回看。

func TestNoteConflictsCLI(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "默认用 0.6B 模型"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "默认用 4B 模型"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: b, Dst: a, Kind: "contradicts",
		Evidence: "同一件事两种说法：默认模型。"}); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "note", "conflicts", "--db", dbPath)
	if err != nil {
		t.Fatalf("note conflicts: %v\n%s", err, out)
	}
	if !strings.Contains(out, "1 对待裁决") || !strings.Contains(out, "supersede") {
		t.Fatalf("应给出待裁决的一对与下一步命令：\n%s", out)
	}
	// 建议的 supersede 方向必须是"新的取代旧的"
	if !strings.Contains(out, "mnemo note supersede "+itoa(b)+" "+itoa(a)) {
		t.Fatalf("supersede 方向写反了（应新的在前）：\n%s", out)
	}

	jout, err := runCLI(t, "note", "conflicts", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("--json: %v\n%s", err, jout)
	}
	var got []store.PendingConflict
	if err := json.Unmarshal([]byte(strings.TrimSpace(jout[strings.Index(jout, "["):])), &got); err != nil {
		t.Fatalf("JSON 不可解析：%v\n%s", err, jout)
	}
	if len(got) != 1 || got[0].Src != b {
		t.Fatalf("JSON 内容不对：%+v", got)
	}

	// 裁决之后就该消失
	if _, err := runCLI(t, "note", "supersede", itoa(b), itoa(a), "--db", dbPath, "--evidence", "换了 4B"); err != nil {
		t.Fatal(err)
	}
	if out, _ := runCLI(t, "note", "conflicts", "--db", dbPath); !strings.Contains(out, "没有待裁决") {
		t.Fatalf("取代之后不该再有待裁决：\n%s", out)
	}
}

func TestNoteLsAtCLI(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "默认用 0.6B 模型"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET created_at = 1770000000000, updated_at = 1770000000000 WHERE id = ?1`, id); err != nil {
		t.Fatal(err)
	}
	// 2026-02-02 前后：这条当时已经生效
	out, err := runCLI(t, "note", "ls", "--db", dbPath, "--at", "2026-12")
	if err != nil {
		t.Fatalf("note ls --at: %v\n%s", err, out)
	}
	if !strings.Contains(out, "0.6B") {
		t.Fatalf("当时生效的结论应该出现：\n%s", out)
	}
	// 更早的月份：还没写
	out, err = runCLI(t, "note", "ls", "--db", dbPath, "--at", "2025-06")
	if err != nil {
		t.Fatalf("note ls --at（早）: %v\n%s", err, out)
	}
	if strings.Contains(out, "0.6B") {
		t.Fatalf("还没写下的结论不该出现：\n%s", out)
	}
	if _, err := runCLI(t, "note", "ls", "--db", dbPath, "--at", "上个月"); err == nil {
		t.Fatal("--at 格式非法应该报错")
	}
}

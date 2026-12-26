package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestArchiveDryRunApplyRestore P7 体积归档：
//   - 默认 dry-run 不写库；--apply 把过期失效结论（rejected/superseded）搬进归档文件并从主表删
//   - 原始 events / sessions / facts 不动；accepted/pending 与最近 keep 条不受影响
//   - --restore 能按原 id 写回（FTS 触发重建）
func TestArchiveDryRunApplyRestore(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var eventsBefore int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&eventsBefore); err != nil {
		t.Fatal(err)
	}
	mk := func(state, text string, ageDays int) int64 {
		t.Helper()
		id, err := db.AddNote(store.Note{Kind: "decision", State: state, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		ms := store.NowMS() - int64(ageDays)*86400000
		if _, err := db.W().Exec(`UPDATE notes SET updated_at = ?1 WHERE id = ?2`, ms, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldRej := mk("rejected", "很久以前的被拒结论", 400)
	oldSup := mk("superseded", "很久以前的被取代结论", 400)
	oldAcc := mk("accepted", "很久以前但有效的结论", 400)
	oldPend := mk("pending", "很久以前待定结论", 400)
	recentRej := mk("rejected", "最近才被拒的结论", 1)

	t.Setenv("MNEMO_ARCHIVE_DAYS", "30")
	t.Setenv("MNEMO_ARCHIVE_KEEP", "0")

	// dry-run（默认）：只报告，不写库
	out, err := runCLI(t, "archive", "--db", dbPath)
	if err != nil {
		t.Fatalf("archive dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "归档候选 2 条") || !strings.Contains(out, "dry-run") {
		t.Fatalf("dry-run 输出不对：\n%s", out)
	}
	if n, _ := db.NoteByID(oldRej); n == nil {
		t.Fatal("dry-run 不该删笔记")
	}

	// doctor 报告归档候选
	dout, _ := runCLI(t, "doctor", "--db", dbPath)
	if !strings.Contains(dout, "归档候选") {
		t.Fatalf("doctor 应报告归档候选：\n%s", dout)
	}

	// --apply：归档两条，其它不动
	out, err = runCLI(t, "archive", "--db", dbPath, "--apply")
	if err != nil {
		t.Fatalf("archive apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已归档 2 条") {
		t.Fatalf("应归档 2 条：\n%s", out)
	}
	for _, id := range []int64{oldRej, oldSup} {
		if n, _ := db.NoteByID(id); n != nil {
			t.Fatalf("已归档的 #%d 不该还在主表", id)
		}
	}
	for _, id := range []int64{oldAcc, oldPend, recentRej} {
		if n, _ := db.NoteByID(id); n == nil {
			t.Fatalf("#%d 不该被归档（state/年龄不符）", id)
		}
	}
	var eventsAfter int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&eventsAfter); err != nil {
		t.Fatal(err)
	}
	if eventsAfter != eventsBefore {
		t.Fatalf("归档不该动原始 events：%d → %d", eventsBefore, eventsAfter)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(dbPath), "archive", "notes-*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("没找到归档文件：%v %v", files, err)
	}

	// --restore：按原 id 写回
	out, err = runCLI(t, "archive", "--db", dbPath, "--restore", files[0])
	if err != nil {
		t.Fatalf("archive restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已恢复 2 条") {
		t.Fatalf("应恢复 2 条：\n%s", out)
	}
	for _, id := range []int64{oldRej, oldSup} {
		n, _ := db.NoteByID(id)
		if n == nil {
			t.Fatalf("恢复后 #%d 应回来", id)
		}
	}
	if n, _ := db.NoteByID(oldSup); n.State != "superseded" {
		t.Fatalf("恢复后状态应保留：%s", n.State)
	}
}

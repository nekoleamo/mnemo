package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 结论层的核验与演化：`note verify`（找错）+ `note supersede`（改对）。

// TestNoteVerifyFindsOrphanOrphan 来源会话没了的笔记必须被点出来，且退出码非零（脚本能挂）。
func TestNoteVerifyFindsOrphan(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 一条好笔记（没有来源会话 → 不判 orphan）；一条来源会话不存在的
	if _, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "沙箱脚本不要直跑宿主"}); err != nil {
		t.Fatal(err)
	}
	bad, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "某个结论", SourceSession: "01gone-gone-gone"})
	if err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "note", "verify", "--db", dbPath)
	if err == nil {
		t.Fatalf("有可疑结论时退出码应非零：\n%s", out)
	}
	if !strings.Contains(out, "orphan") || !strings.Contains(out, "#"+itoa(bad)) {
		t.Fatalf("应点出 #%d 是 orphan：\n%s", bad, out)
	}

	out, err = runCLI(t, "note", "verify", "--db", dbPath, "--json")
	if err == nil {
		t.Fatalf("--json 也要保持非零退出码：\n%s", out)
	}
	var got struct {
		N      int               `json:"n"`
		Issues []store.NoteIssue `json:"issues"`
	}
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out[strings.Index(out, "{"):])), &got); jerr != nil {
		t.Fatalf("--json 输出不可解析：%v\n%s", jerr, out)
	}
	var found bool
	for _, it := range got.Issues {
		if it.NoteID == bad && it.Code == "orphan" {
			found = true
		}
	}
	if got.N == 0 || !found {
		t.Fatalf("JSON 里应含 #%d 的 orphan：%+v", bad, got)
	}
}

// TestNoteVerifyCleanExit 没有可疑项时退出码 0（脚本里 `note verify && 继续` 这写法才成立）。
func TestNoteVerifyCleanExit(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	if _, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "decision", "--", "沙箱脚本用 tools/sandbox.sh"); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "note", "verify", "--db", dbPath)
	if err != nil {
		t.Fatalf("干净的库应 exit 0：%v\n%s", err, out)
	}
	if !strings.Contains(out, "没有发现可疑结论") {
		t.Fatalf("应给一句明确的\"没有\"：\n%s", out)
	}
}

// TestNoteSupersedeTakesOldOutOfRecall 取代的三件事：旧结论退出召回、边可溯源、相关页标脏。
func TestNoteSupersedeTakesOldOutOfRecall(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 旧结论挂在库里那个 fixture 会话上，且有一页以它为成员
	sid := "01cli0000-aaaa-bbbb-cccc-dddddddddddd"
	oldID, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "沙箱里跑 pnpm build 必失败", SourceSession: sid})
	if err != nil {
		t.Fatal(err)
	}
	newID, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "沙箱里用 tools/sandbox.sh 跑构建"})
	if err != nil {
		t.Fatal(err)
	}
	pid, err := db.AddPage(store.Page{Project: "mnemo", Question: "怎么跑构建", ContentMD: "pnpm build 不行", Sessions: []string{sid}})
	if err != nil {
		t.Fatal(err)
	}

	// 没有证据必须拒绝（写结论时证据就在手里）
	if out, err := runCLI(t, "note", "supersede", itoa(newID), itoa(oldID), "--db", dbPath); err == nil {
		t.Fatalf("缺 --evidence 应报错：\n%s", out)
	}

	out, err := runCLI(t, "note", "supersede", itoa(newID), itoa(oldID),
		"--db", dbPath, "--evidence", "note:"+itoa(oldID)+" 的依据会话早已失效")
	if err != nil {
		t.Fatalf("supersede: %v\n%s", err, out)
	}
	if !strings.Contains(out, "退出召回") {
		t.Fatalf("应说清旧结论退出召回：\n%s", out)
	}
	old, err := db.NoteByID(oldID)
	if err != nil {
		t.Fatal(err)
	}
	if old.State != "superseded" || old.SupersededBy != newID {
		t.Fatalf("旧结论应被标成被 #%d 取代：state=%s by=%d", newID, old.State, old.SupersededBy)
	}
	p, err := db.PageByID(pid)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Stale {
		t.Fatal("页没被标脏：结论变了，转述它的页必须重看")
	}
	// 召回里只剩新的那条
	got, err := db.ListNotes("mnemo", "", "accepted", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range got {
		if n.ID == oldID {
			t.Fatal("被取代的结论不该还是 accepted")
		}
	}
}

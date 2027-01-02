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

// TestNoteAcceptVerifiesQuote accept 是引文核验的唯一闸口（CLI 与 GUI 共用 acceptNotes）。
//
// 守的是"把来源里的意思抽歪了"这一类错误：它写出来的句子本身很通顺、来源会话也确实在，
// 只有"结论 vs 原话"的逐字比对能发现。v18 之前这类笔记会直接被 accept、然后长期参与召回。
func TestNoteAcceptVerifiesQuote(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	var quote string
	if err := db.R().QueryRow(`SELECT text FROM events WHERE session_id = ?1 AND length(text) > 20 LIMIT 1`, sid).Scan(&quote); err != nil {
		t.Fatal(err)
	}

	// ① 引文对得上 → 接受 + 写 verified_at
	good, err := db.AddNote(store.Note{Kind: "decision", State: "pending", Text: "沙箱里构建必失败",
		SourceSession: sid, Quote: quote})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "note", "accept", itoa(good), "--db", dbPath); err != nil {
		t.Fatalf("accept: %v\n%s", err, out)
	}
	n, err := db.NoteByID(good)
	if err != nil {
		t.Fatal(err)
	}
	if n.State != "accepted" || n.VerifiedAt == 0 {
		t.Fatalf("核验通过应 accepted 且写 verified_at：state=%s verified=%d", n.State, n.VerifiedAt)
	}

	// ② 引文对不上 → 拒绝接受（这是"抽歪了"的信号）
	bad, err := db.AddNote(store.Note{Kind: "decision", State: "pending", Text: "沙箱里可以直接跑构建",
		SourceSession: sid, Quote: "这条原话根本不存在于会话里"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "note", "accept", itoa(bad), "--db", dbPath)
	if err == nil {
		t.Fatalf("引文对不上不该接受：\n%s", out)
	}
	if !strings.Contains(out, "引文对不上来源会话") {
		t.Fatalf("要说清是引文对不上：\n%s", out)
	}
	if n, err := db.NoteByID(bad); err != nil || n.State == "accepted" {
		t.Fatalf("被挡下的笔记不该变成 accepted：%+v err=%v", n, err)
	}

	// ③ --force → 接受但记成未核验
	if out, err := runCLI(t, "note", "accept", itoa(bad), "--db", dbPath, "--force"); err != nil {
		t.Fatalf("--force accept: %v\n%s", err, out)
	}
	n, err = db.NoteByID(bad)
	if err != nil {
		t.Fatalf("读笔记: %v", err)
	}
	if n.State != "accepted" || n.VerifiedAt != 0 {
		t.Fatalf("--force 应接受且不写 verified_at：state=%s verified=%d", n.State, n.VerifiedAt)
	}
	// 而它会被 verify 列进 quote-mismatch
	// verify 有发现时按约定非零退出（体检发现）：这里要求报错里就是「体检发现」
	// 而不是命令行用法/开库类的意外错误，输出里还要点出那条 quote-mismatch。
	vout, verr := runCLI(t, "note", "verify", "--db", dbPath, "--limit", "100")
	if verr == nil || !strings.Contains(verr.Error(), "体检发现") {
		t.Fatalf("verify 发现 quote-mismatch 时该报体检发现：%v\n%s", verr, vout)
	}
	if !strings.Contains(vout, "quote-mismatch") {
		t.Fatalf("verify 应报出引文对不上的那条：\n%s", vout)
	}
}

// TestNoteVerifyRecheck --recheck 只把引文逐字命中的标成已核验，不改状态。
func TestNoteVerifyRecheck(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var sid, quote string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT text FROM events WHERE session_id = ?1 AND length(text) > 20 LIMIT 1`, sid).Scan(&quote); err != nil {
		t.Fatal(err)
	}
	id, err := db.AddNote(store.Note{Kind: "decision", Text: "沙箱里构建必失败",
		SourceSession: sid, Quote: quote}) // accepted 但 verified_at=0
	if err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "note", "verify", "--db", dbPath, "--recheck")
	if err != nil {
		t.Fatalf("verify --recheck: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已核验 1 条") {
		t.Fatalf("应核验 1 条：\n%s", out)
	}
	n, err := db.NoteByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if n.VerifiedAt == 0 {
		t.Fatal("没写回 verified_at")
	}
}

// TestNoteVerifyLimitAndJSONContract three contract points of `note verify`:
//
//  1. --limit < 1 must error (not silently fall back to 200 while JSON reports checked_limit:0);
//  2. --recheck --batch --json (dry-run) must emit a parseable JSON document, not plain text;
//  3. --recheck --json stdout must be one JSON document (no prose line before it) and
//     "issues" must be [] rather than null when there is nothing suspicious.
func TestNoteVerifyLimitAndJSONContract(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	// 1) --limit < 1 直接报错，不静默回落
	for _, bad := range []string{"0", "-1"} {
		out, err := runCLI(t, "note", "verify", "--db", dbPath, "--limit", bad)
		if err == nil || !strings.Contains(err.Error(), "--limit") {
			t.Fatalf("note verify --limit %s 应报错并点出 flag：err=%v\n%s", bad, err, out)
		}
		out, err = runCLI(t, "note", "verify", "--db", dbPath, "--limit", bad, "--json")
		if err == nil {
			t.Fatalf("note verify --limit %s --json 也应报错：\n%s", bad, out)
		}
	}

	// 2) --recheck --batch --json 干跑分支必须是 JSON
	out, err := runCLI(t, "note", "verify", "--recheck", "--batch", "--json", "--db", dbPath)
	if err != nil {
		t.Fatalf("recheck --batch --json dry-run: %v\n%s", err, out)
	}
	var dry struct {
		DryRun       bool `json:"dry_run"`
		CheckedLimit int  `json:"checked_limit"`
	}
	if jerr := json.Unmarshal([]byte(out), &dry); jerr != nil {
		t.Fatalf("--recheck --batch --json 干跑输出不是单个 JSON 文档：%v\n%s", jerr, out)
	}
	if !dry.DryRun || dry.CheckedLimit < 1 {
		t.Fatalf("干跑 JSON 应含 dry_run=true 与合法 checked_limit：%+v", dry)
	}

	// 3) --recheck --json：stdout 必须整体可解析（不能先打一行中文），且 issues 不是 null
	out, err = runCLI(t, "note", "verify", "--db", dbPath, "--recheck", "--json")
	if err != nil {
		t.Fatalf("verify --recheck --json: %v\n%s", err, out)
	}
	var res struct {
		CheckedLimit int               `json:"checked_limit"`
		Rechecked    *int              `json:"rechecked"`
		Issues       []store.NoteIssue `json:"issues"`
		N            int               `json:"n"`
	}
	if jerr := json.Unmarshal([]byte(out), &res); jerr != nil {
		t.Fatalf("verify --recheck --json 应是单个可解析 JSON（不能混纯文本）：%v\n%s", jerr, out)
	}
	if res.Issues == nil {
		t.Fatalf("issues 应为 [] 而不是 null：\n%s", out)
	}
	if res.Rechecked == nil {
		t.Fatalf("--recheck 时应带出 rechecked 计数：\n%s", out)
	}
	if res.CheckedLimit < 1 {
		t.Fatalf("checked_limit 应与实际扫描条数一致（>=1）：%d", res.CheckedLimit)
	}
}

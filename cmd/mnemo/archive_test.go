package main

import (
	"encoding/json"
	"os"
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
	if n, err := db.NoteByID(oldRej); err != nil || n == nil {
		t.Fatalf("dry-run 不该删笔记：%v", err)
	}

	// doctor 报告归档候选
	dout, err := runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, dout)
	}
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
		if n, err := db.NoteByID(id); err != nil || n != nil {
			t.Fatalf("已归档的 #%d 不该还在主表：%v", id, err)
		}
	}
	for _, id := range []int64{oldAcc, oldPend, recentRej} {
		if n, err := db.NoteByID(id); err != nil || n == nil {
			t.Fatalf("#%d 不该被归档（state/年龄不符）：%v", id, err)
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
		n, err := db.NoteByID(id)
		if err != nil || n == nil {
			t.Fatalf("恢复后 #%d 应回来：%v", id, err)
		}
	}
	if n, err := db.NoteByID(oldSup); err != nil || n == nil || n.State != "superseded" {
		t.Fatalf("恢复后状态应保留 superseded：%+v %v", n, err)
	}
}

// archiveMkNote 建一条笔记并把 updated_at 调到 ageDays 天前。
func archiveMkNote(t *testing.T, db *store.DB, state, text string, ageDays int) int64 {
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

// TestArchiveApplyJSONAndPermissions `archive --apply --json` 必须真归档并输出 applied/archived；
// 归档文件 0600、目录 0700；同一秒重跑不覆盖上一份唯一副本。
func TestArchiveApplyJSONAndPermissions(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oldRej := archiveMkNote(t, db, "rejected", "很久以前的被拒结论", 400)
	oldSup := archiveMkNote(t, db, "superseded", "很久以前的被取代结论", 400)
	t.Setenv("MNEMO_ARCHIVE_DAYS", "30")
	t.Setenv("MNEMO_ARCHIVE_KEEP", "0")

	out, err := runCLI(t, "archive", "--db", dbPath, "--apply", "--json")
	if err != nil {
		t.Fatalf("archive --apply --json: %v\n%s", err, out)
	}
	var res struct {
		Applied     bool   `json:"applied"`
		Archived    int    `json:"archived"`
		Candidates  int    `json:"candidates"`
		ArchivePath string `json:"archive_path"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("--json 输出不是 JSON：%v\n%s", err, out)
	}
	if !res.Applied || res.Archived != 2 || res.Candidates != 2 || res.ArchivePath == "" {
		t.Fatalf("--apply --json 应真归档 2 条：%+v\n%s", res, out)
	}
	for _, id := range []int64{oldRej, oldSup} {
		if n, err := db.NoteByID(id); err != nil || n != nil {
			t.Fatalf("--apply --json 后 #%d 应已从主表删除：%v", id, err)
		}
	}
	fi, err := os.Stat(res.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("归档文件权限应 0600：%o", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Dir(res.ArchivePath))
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("归档目录权限应 0700：%o", di.Mode().Perm())
	}

	// 同秒重跑：createArchiveFile 独占创建，第二份不覆盖第一份
	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f1, p1, err := createArchiveFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f1.WriteString("first\n"); err != nil {
		t.Fatal(err)
	}
	f1.Close()
	f2, p2, err := createArchiveFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	f2.Close()
	if p1 == p2 {
		t.Fatalf("同秒重跑不该撞名：%s", p1)
	}
	b, err := os.ReadFile(p1)
	if err != nil || string(b) != "first\n" {
		t.Fatalf("第二份创建后不该动第一份：%q %v", b, err)
	}
}

// TestArchiveRestoreDeclaredEdgesAndSupersededRemap：
//   - 同一批归档里两端都在的声明边只写一份、恢复只计数一次；stale 0/1 按归档时原值回来
//   - 恢复时 id 冲突换了新号的笔记，其 superseded_by 按 idMap 改写（不静默指向旧 id 的新主人）
func TestArchiveRestoreDeclaredEdgesAndSupersededRemap(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := archiveMkNote(t, db, "accepted", "基线笔记", 400)       // #1 不在候选
	oldC := archiveMkNote(t, db, "accepted", "被取代的旧结论", 400)    // #2 待归档
	oldB := archiveMkNote(t, db, "rejected", "取代旧结论的中间结论", 400) // #3 待归档
	oldA := archiveMkNote(t, db, "rejected", "很久以前被拒的结论", 400)  // #4 待归档
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: oldB, Dst: oldC, Kind: "supersedes", Evidence: "旧结论被 B 取代"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: oldA, Dst: oldB, Kind: "contradicts", Evidence: "两条冲突"}); err != nil {
		t.Fatal(err)
	}
	// 一条 stale=1、一条 stale=0：恢复后按归档时的原值回来
	if _, err := db.W().Exec(`UPDATE note_links SET stale = 1 WHERE src = ?1 AND dst = ?2 AND kind = 'contradicts'`, oldA, oldB); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{oldC, oldB, oldA} {
		if _, err := db.W().Exec(`UPDATE notes SET updated_at = ?1 WHERE id = ?2`, store.NowMS()-400*86400000, id); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MNEMO_ARCHIVE_DAYS", "30")
	t.Setenv("MNEMO_ARCHIVE_KEEP", "0")

	out, err := runCLI(t, "archive", "--db", dbPath, "--apply")
	if err != nil {
		t.Fatalf("archive apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已归档 3 条") {
		t.Fatalf("应归档 3 条：\n%s", out)
	}
	if bn, err := db.NoteByID(base); err != nil || bn == nil || bn.State != "accepted" {
		t.Fatalf("基线笔记 #%d 不该被归档且 state 仍为 accepted：%+v %v", base, bn, err)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(dbPath), "archive", "notes-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("应恰好生成 1 份归档文件：%v %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), `"kind":"contradicts"`); n != 1 {
		t.Fatalf("两端都在的声明边应只写一份，得到 %d\n%s", n, raw)
	}
	// 归档后新建的笔记占住 oldC/oldB 的原 id
	fill1 := archiveMkNote(t, db, "accepted", "归档后新建的无关笔记一", 0)
	fill2 := archiveMkNote(t, db, "accepted", "归档后新建的无关笔记二", 0)
	if fill1 != oldC || fill2 != oldB {
		t.Fatalf("预期旧 id 被复用：fill=%d,%d oldC=%d oldB=%d", fill1, fill2, oldC, oldB)
	}

	out, err = runCLI(t, "archive", "--db", dbPath, "--restore", files[0])
	if err != nil {
		t.Fatalf("archive restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已恢复 3 条笔记（声明边 2 条）") || !strings.Contains(out, "声明边 0 条 ←") {
		t.Fatalf("应恢复 3 条、2 条声明边（不重复计数）且失败 0 条：\n%s", out)
	}
	if bn, err := db.NoteByID(base); err != nil || bn == nil || bn.State != "accepted" {
		t.Fatalf("恢复后基线笔记 #%d 仍应在主表且 state 为 accepted：%+v %v", base, bn, err)
	}
	noteIDByText := func(txt string) int64 {
		t.Helper()
		var id int64
		if err := db.R().QueryRow(`SELECT id FROM notes WHERE text = ?1`, txt).Scan(&id); err != nil {
			t.Fatalf("找不到笔记 %q：%v", txt, err)
		}
		return id
	}
	newA := noteIDByText("很久以前被拒的结论")
	newB := noteIDByText("取代旧结论的中间结论")
	newC := noteIDByText("被取代的旧结论")
	if newB == oldB || newC == oldC {
		t.Fatalf("撞 id 的笔记恢复后应换新号：newB=%d oldB=%d newC=%d oldC=%d", newB, oldB, newC, oldC)
	}
	nC, err := db.NoteByID(newC)
	if err != nil || nC == nil {
		t.Fatalf("恢复后的 #%d 不存在：%v", newC, err)
	}
	if nC.SupersededBy != newB {
		t.Fatalf("superseded_by 应按 idMap 指向新号 #%d，得到 #%d（旧号 #%d 现属无关笔记）", newB, nC.SupersededBy, oldB)
	}
	var stale int
	if err := db.R().QueryRow(`SELECT stale FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = 'contradicts' AND origin = 'declared'`, newA, newB).Scan(&stale); err != nil {
		t.Fatalf("contradicts 边没恢复：%v", err)
	}
	if stale != 1 {
		t.Fatalf("contradicts 边应保留 stale=1，得到 %d", stale)
	}
	if err := db.R().QueryRow(`SELECT stale FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = 'supersedes' AND origin = 'declared'`, newB, newC).Scan(&stale); err != nil {
		t.Fatalf("supersedes 边没恢复：%v", err)
	}
	if stale != 0 {
		t.Fatalf("supersedes 边应保留 stale=0，得到 %d", stale)
	}
}

// TestArchiveRestoreDanglingSuperseded：主表里保留的笔记 superseded_by 指向被归档笔记时，
// archive --apply 不应撞外键失败；引用记进归档文件，--restore 按 idMap 接回。
func TestArchiveRestoreDanglingSuperseded(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keep := archiveMkNote(t, db, "superseded", "保留在主表里的被取代结论", 1)
	oldB := archiveMkNote(t, db, "rejected", "很久以前被拒且被 X 指向的结论", 400)
	if _, err := db.W().Exec(`UPDATE notes SET superseded_by = ?1 WHERE id = ?2`, oldB, keep); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_ARCHIVE_DAYS", "30")
	t.Setenv("MNEMO_ARCHIVE_KEEP", "0")

	out, err := runCLI(t, "archive", "--db", dbPath, "--apply")
	if err != nil {
		t.Fatalf("archive --apply 不应因外键失败：%v\n%s", err, out)
	}
	if !strings.Contains(out, "已归档 1 条") {
		t.Fatalf("应归档 1 条：\n%s", out)
	}
	n, err := db.NoteByID(keep)
	if err != nil || n == nil || n.SupersededBy != 0 {
		t.Fatalf("保留笔记的 superseded_by 应临时解除：%+v %v", n, err)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(dbPath), "archive", "notes-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("应恰好生成 1 份归档文件：%v %v", files, err)
	}
	// 占住 oldB 的旧 id：恢复时应按 idMap 指向新号
	if got := archiveMkNote(t, db, "accepted", "归档后新建的无关笔记", 0); got != oldB {
		t.Fatalf("预期 oldB 的 id 被复用：got=%d oldB=%d", got, oldB)
	}
	out, err = runCLI(t, "archive", "--db", dbPath, "--restore", files[0])
	if err != nil {
		t.Fatalf("archive restore: %v\n%s", err, out)
	}
	n, err = db.NoteByID(keep)
	if err != nil || n == nil || n.SupersededBy == 0 || n.SupersededBy == oldB {
		t.Fatalf("恢复后应接回 B 的新 id（不是旧 id %d）：%+v %v", oldB, n, err)
	}
	var newB int64
	if err := db.R().QueryRow(`SELECT id FROM notes WHERE text = ?1`, "很久以前被拒且被 X 指向的结论").Scan(&newB); err != nil {
		t.Fatalf("恢复后的 B 不存在：%v", err)
	}
	if n.SupersededBy != newB {
		t.Fatalf("保留笔记应指向恢复后的 B #%d，得到 #%d", newB, n.SupersededBy)
	}
}

// TestArchiveRestoreChecksumIntegrity 归档完整性校验与旧格式放行的回归：
//   - 新格式归档文件被篡改（正文被改/校验行值被改/校验行被挪离末尾）→ --restore 直接拒绝且不写库
//   - 无校验行的旧归档默认拒绝；--allow-legacy 显式放行后恢复，并给文件补写
//     可再次校验通过的校验行（之后不再需要 --allow-legacy）
func TestArchiveRestoreChecksumIntegrity(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	archiveMkNote(t, db, "rejected", "很久以前的被拒结论", 400)
	archiveMkNote(t, db, "superseded", "很久以前的被取代结论", 400)
	t.Setenv("MNEMO_ARCHIVE_DAYS", "30")
	t.Setenv("MNEMO_ARCHIVE_KEEP", "0")
	out, err := runCLI(t, "archive", "--db", dbPath, "--apply")
	if err != nil {
		t.Fatalf("archive --apply: %v\n%s", err, out)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(dbPath), "archive", "notes-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("应恰好生成 1 份归档文件：%v %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}

	// ① 正文被篡改 → 拒绝，不写库
	tf := filepath.Join(t.TempDir(), "tampered.jsonl")
	if err := os.WriteFile(tf, []byte(strings.Replace(string(raw), "很久以前的被拒结论", "被偷换的结论", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = runCLI(t, "archive", "--db", dbPath, "--restore", tf)
	if err == nil || !strings.Contains(err.Error(), "sha256 校验失败") {
		t.Fatalf("篡改正文的新格式归档应命中 sha256 校验失败：%v", err)
	}
	var cnt int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE text = ?1`, "被偷换的结论").Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("拒绝恢复后不该写库：%d %v", cnt, err)
	}

	// ①b 校验行值被改 → 拒绝，不写库
	rawLines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	var goodCS archiveChecksum
	if err := json.Unmarshal([]byte(rawLines[len(rawLines)-1]), &goodCS); err != nil || goodCS.SHA256 == "" {
		t.Fatalf("归档末行应是 sha256 校验行：%q %v", rawLines[len(rawLines)-1], err)
	}
	badCS := archiveChecksum{SHA256: strings.Repeat("0", len(goodCS.SHA256))}
	badLine, err := json.Marshal(badCS)
	if err != nil {
		t.Fatal(err)
	}
	cf := filepath.Join(t.TempDir(), "badsum.jsonl")
	badLines := append(append([]string{}, rawLines[:len(rawLines)-1]...), string(badLine))
	if err := os.WriteFile(cf, []byte(strings.Join(badLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = runCLI(t, "archive", "--db", dbPath, "--restore", cf)
	if err == nil || !strings.Contains(err.Error(), "sha256 校验失败") {
		t.Fatalf("校验行值被改的新格式归档应命中 sha256 校验失败：%v", err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE text = ?1`, "很久以前的被拒结论").Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("校验行不符拒绝恢复后不该写库：%d %v", cnt, err)
	}

	// ①c 校验行不在末尾（末尾追加尾行）→ 拒绝，不写库
	tl := filepath.Join(t.TempDir(), "tail.jsonl")
	if err := os.WriteFile(tl, append(append([]byte{}, raw...), []byte("{\"x\":1}\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = runCLI(t, "archive", "--db", dbPath, "--restore", tl)
	if err == nil || !strings.Contains(err.Error(), "校验行不在末尾") || strings.Contains(err.Error(), "缺少 sha256 校验行") {
		t.Fatalf("校验行不在末尾应命中专用拒绝分支（不是无校验行 legacy 分支）：%v", err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE text = ?1`, "很久以前的被拒结论").Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("校验行不在末尾拒绝恢复后不该写库：%d %v", cnt, err)
	}

	// ② 手写无校验行的旧归档（剥掉末行校验行）：默认拒绝、放行后恢复并补写校验行
	body := string(raw)
	if i := strings.LastIndexByte(body[:len(body)-1], '\n'); i >= 0 {
		body = body[:i+1]
	} else {
		body = ""
	}
	lf := filepath.Join(t.TempDir(), "legacy.jsonl")
	if err := os.WriteFile(lf, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = runCLI(t, "archive", "--db", dbPath, "--restore", lf)
	if err == nil || !strings.Contains(err.Error(), "缺少 sha256 校验行") {
		t.Fatalf("无校验行的旧归档默认应命中缺校验行拒绝分支：%v", err)
	}
	if n, err := db.NoteByID(1); err != nil || n != nil {
		t.Fatalf("拒绝恢复后不该写库：%v", err)
	}
	out, err = runCLI(t, "archive", "--db", dbPath, "--restore", lf, "--allow-legacy")
	if err != nil {
		t.Fatalf("--allow-legacy 恢复失败：%v\n%s", err, out)
	}
	if !strings.Contains(out, "已为旧归档文件补写 sha256 校验行") {
		t.Fatalf("恢复后应给旧归档补写校验行：\n%s", out)
	}
	// 盖章前要把待盖章的行数与摘要打出来供人工核对（不静默盖章，2026-12-29 审查）
	if !strings.Contains(out, "待补写校验行的旧归档") || !strings.Contains(out, "sha256=") {
		t.Fatalf("补写校验行前应输出待盖章内容行数与摘要：\n%s", out)
	}
	nb, err := os.ReadFile(lf)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(nb), "\n"), "\n")
	var cs archiveChecksum
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &cs); err != nil || cs.SHA256 == "" {
		t.Fatalf("补写后末行应是 sha256 校验行：%q %v", lines[len(lines)-1], err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE text = ?1`, "很久以前的被拒结论").Scan(&cnt); err != nil || cnt == 0 {
		t.Fatalf("放行恢复后笔记应回到主表：%d %v", cnt, err)
	}
	// 补写校验行后再次恢复：不再需要 --allow-legacy 也能走可校验路径
	if _, err := runCLI(t, "archive", "--db", dbPath, "--restore", lf); err != nil {
		t.Fatalf("补写校验行后应可正常校验恢复：%v", err)
	}
}

// TestArchiveRestoreExternalIdentityMismatch 归档后外部笔记（保留在主表里、被引用/声明边
// 指向）的正文被改写：restore 应把该引用接回与声明边计入失败数，且不写回（不静默指到
// 正文对不上的行上）。
func TestArchiveRestoreExternalIdentityMismatch(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oldA := archiveMkNote(t, db, "rejected", "被拒的旧结论", 400)
	keep := archiveMkNote(t, db, "accepted", "保留在主表里的笔记", 1)
	if _, err := db.W().Exec(`UPDATE notes SET superseded_by = ?1 WHERE id = ?2`, oldA, keep); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeclareNoteRel(store.NoteRel{Src: oldA, Dst: keep, Kind: "contradicts", Evidence: "两条冲突"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_ARCHIVE_DAYS", "30")
	t.Setenv("MNEMO_ARCHIVE_KEEP", "0")
	out, err := runCLI(t, "archive", "--db", dbPath, "--apply")
	if err != nil {
		t.Fatalf("archive --apply: %v\n%s", err, out)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(dbPath), "archive", "notes-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("应恰好生成 1 份归档文件：%v %v", files, err)
	}
	// 归档后改写外部笔记正文 → 身份指纹对不上
	if _, err := db.W().Exec(`UPDATE notes SET text = ?1 WHERE id = ?2`, "被换掉的正文", keep); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "archive", "--db", dbPath, "--restore", files[0])
	if err != nil {
		t.Fatalf("archive --restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, "/ 引用接回 1 处") || !strings.Contains(out, "/ 声明边 1 条 ←") {
		t.Fatalf("外部身份不符应计入引用/声明边失败数：\n%s", out)
	}
	n, err := db.NoteByID(keep)
	if err != nil || n == nil {
		t.Fatalf("保留笔记应在主表：%v", err)
	}
	if n.SupersededBy != 0 {
		t.Fatalf("身份不符不该把 superseded_by 写回（指到正文对不上的行）：%+v", n)
	}
	var stale int
	if err := db.R().QueryRow(`SELECT stale FROM note_links WHERE src = ?1 AND dst = ?2 AND kind = 'contradicts' AND origin = 'declared'`, oldA, keep).Scan(&stale); err != nil {
		t.Fatalf("声明边应仍在库里（stale 保持 1）：%v", err)
	}
	if stale != 1 {
		t.Fatalf("身份不符不该恢复声明边（stale 应保持 1）：%d", stale)
	}
}

// TestArchiveRestoreDupEdgeFailCount 所属笔记未恢复时，旧格式里跨笔记重复写的同一条
// 声明边只计一次失败（不按 len(ar.Rels) 累加重复计数）。
func TestArchiveRestoreDupEdgeFailCount(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n1 := archiveMkNote(t, db, "rejected", "未恢复的笔记一", 400)
	n2 := archiveMkNote(t, db, "rejected", "未恢复的笔记二", 400)
	// 手写旧格式归档：只有 rels 行、没有笔记行（两条笔记都不会恢复），同一条边写两份
	rel := store.NoteRel{Src: n1, Dst: n2, Kind: "contradicts"}
	b1, err := json.Marshal(archiveRels{NoteID: n1, Rels: []store.NoteRel{rel}})
	if err != nil {
		t.Fatal(err)
	}
	b2, err := json.Marshal(archiveRels{NoteID: n2, Rels: []store.NoteRel{rel}})
	if err != nil {
		t.Fatal(err)
	}
	lf := filepath.Join(t.TempDir(), "legacy-dup.jsonl")
	if err := os.WriteFile(lf, append(append(b1, '\n'), append(b2, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "archive", "--db", dbPath, "--restore", lf, "--allow-legacy")
	if err != nil {
		t.Fatalf("archive --restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, "（声明边 0 条）") || !strings.Contains(out, "/ 声明边 1 条 ←") {
		t.Fatalf("重复边应只计一次失败：\n%s", out)
	}
}

// TestArchiveRestoreMixedEdgeFailCount 同一条声明边既挂在已恢复笔记下又挂在未恢复
// 笔记下（旧格式跨笔记重复写）：解析失败与未恢复去重不能各计一次，只能算一次失败。
func TestArchiveRestoreMixedEdgeFailCount(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n1 := archiveMkNote(t, db, "rejected", "会被恢复的笔记", 400)
	n2 := archiveMkNote(t, db, "rejected", "留在归档外的笔记", 400)
	rel := store.NoteRel{Src: n1, Dst: n2, Kind: "contradicts"}
	// 手写旧格式归档：只写 n1 的笔记行（n1 恢复，n2 不恢复），同一条边在两边各写一份
	noteLine, err := json.Marshal(store.Note{ID: n1, Kind: "decision", State: "rejected", Text: "会被恢复的笔记"})
	if err != nil {
		t.Fatal(err)
	}
	// 两条都先从主表清掉，n2 不在归档文件里也没留在主表 → 解析失败
	if _, err := db.W().Exec(`DELETE FROM notes WHERE id IN (?1, ?2)`, n1, n2); err != nil {
		t.Fatal(err)
	}
	b1, err := json.Marshal(archiveRels{NoteID: n1, Rels: []store.NoteRel{rel}})
	if err != nil {
		t.Fatal(err)
	}
	b2, err := json.Marshal(archiveRels{NoteID: n2, Rels: []store.NoteRel{rel}})
	if err != nil {
		t.Fatal(err)
	}
	lf := filepath.Join(t.TempDir(), "legacy-mixed.jsonl")
	if err := os.WriteFile(lf, []byte(string(noteLine)+"\n"+string(b1)+"\n"+string(b2)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "archive", "--db", dbPath, "--restore", lf, "--allow-legacy")
	if err != nil {
		t.Fatalf("archive --restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已恢复 1 条笔记") || !strings.Contains(out, "/ 声明边 1 条 ←") {
		t.Fatalf("混合场景下同一条边只应计一次失败：\n%s", out)
	}
}

// TestArchiveRestoreRestoredNotesDupEdgeFailCount 两条笔记都恢复时，旧格式把同一条
// 端点解析失败的原始边在两条笔记的 rels 下各写一份：restoreArchiveRels 的 attempted
// 去重必须让这条原始边只计一次失败。
func TestArchiveRestoreRestoredNotesDupEdgeFailCount(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n1 := archiveMkNote(t, db, "rejected", "会恢复的笔记一", 400)
	n2 := archiveMkNote(t, db, "rejected", "会恢复的笔记二", 400)
	// 先从主表清掉，两条都靠归档里的笔记行恢复；边的另一端指向不存在的 id → 解析失败
	if _, err := db.W().Exec(`DELETE FROM notes WHERE id IN (?1, ?2)`, n1, n2); err != nil {
		t.Fatal(err)
	}
	note1, err := json.Marshal(store.Note{ID: n1, Kind: "decision", State: "rejected", Text: "会恢复的笔记一"})
	if err != nil {
		t.Fatal(err)
	}
	note2, err := json.Marshal(store.Note{ID: n2, Kind: "decision", State: "rejected", Text: "会恢复的笔记二"})
	if err != nil {
		t.Fatal(err)
	}
	rel := store.NoteRel{Src: n1, Dst: 999999, Kind: "contradicts"}
	b1, err := json.Marshal(archiveRels{NoteID: n1, Rels: []store.NoteRel{rel}})
	if err != nil {
		t.Fatal(err)
	}
	b2, err := json.Marshal(archiveRels{NoteID: n2, Rels: []store.NoteRel{rel}})
	if err != nil {
		t.Fatal(err)
	}
	lf := filepath.Join(t.TempDir(), "legacy-dup-restored.jsonl")
	body := string(note1) + "\n" + string(note2) + "\n" + string(b1) + "\n" + string(b2) + "\n"
	if err := os.WriteFile(lf, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "archive", "--db", dbPath, "--restore", lf, "--allow-legacy")
	if err != nil {
		t.Fatalf("archive --restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已恢复 2 条笔记（声明边 0 条）") || !strings.Contains(out, "/ 声明边 1 条 ←") {
		t.Fatalf("两条笔记都恢复时，重复写的同一条失败边只应计一次：\n%s", out)
	}
}

// TestArchiveRestoreJSON --restore 也要认 --json（以前 restore 分支早于 jsonOut 判断，
// 输出人类文本，按 --json 解析的调用方会失败；2026-12-29 审查）。
func TestArchiveRestoreJSON(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(store.Note{Kind: "decision", State: "rejected", Text: "很久以前的被拒结论"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET updated_at = ?1 WHERE id = ?2`, store.NowMS()-400*86400000, id); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_ARCHIVE_DAYS", "30")
	t.Setenv("MNEMO_ARCHIVE_KEEP", "0")
	out, err := runCLI(t, "archive", "--db", dbPath, "--apply", "--json")
	if err != nil {
		t.Fatalf("archive --apply --json: %v\n%s", err, out)
	}
	var applied struct {
		ArchivePath string `json:"archive_path"`
		Archived    int    `json:"archived"`
	}
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):strings.LastIndex(out, "}")+1]), &applied); err != nil {
		t.Fatalf("解析 archive --json: %v\n%s", err, out)
	}
	if applied.Archived == 0 || applied.ArchivePath == "" {
		t.Fatalf("--apply --json 应给出归档路径与条数：%s", out)
	}
	// 恢复也要出纯 JSON（不能在人读文案后面/前面夹 JSON）
	rout, err := runCLI(t, "archive", "--db", dbPath, "--restore", applied.ArchivePath, "--json")
	if err != nil {
		t.Fatalf("archive --restore --json: %v\n%s", err, rout)
	}
	var res archiveRestoreResult
	if err := json.Unmarshal([]byte(rout), &res); err != nil {
		t.Fatalf("--restore --json 输出不是纯 JSON：%v\n%s", err, rout)
	}
	if res.Restored != 1 || res.Path != applied.ArchivePath {
		t.Fatalf("恢复结果不对：%+v", res)
	}
}

// TestArchiveEnvInvalidNotSwallowed 非法 MNEMO_ARCHIVE_DAYS/KEEP 不能被 status/doctor 静默吞掉：
// 归档参数改回 (int, int, error) 后，非法值必须报出来（以前用 0/-1 哨兵 + aerr==nil 吞掉了）。
func TestArchiveEnvInvalidNotSwallowed(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	t.Setenv("MNEMO_ARCHIVE_DAYS", "abc")
	// 报成 ⚠ 告警（算问题）→ doctor 非零退出，和别的配置错误同口径
	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("非法 MNEMO_ARCHIVE_DAYS 应让 doctor 报问题并非零退出:\n%s", out)
	}
	if !strings.Contains(out, "归档候选检查失败") || !strings.Contains(out, "MNEMO_ARCHIVE_DAYS") {
		t.Fatalf("非法 MNEMO_ARCHIVE_DAYS 应报出来（含变量名），而不是静默跳过：\n%s", out)
	}
	t.Setenv("MNEMO_ARCHIVE_DAYS", "30")
	t.Setenv("MNEMO_ARCHIVE_KEEP", "-5")
	out, err = runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("非法 MNEMO_ARCHIVE_KEEP 应让 doctor 非零退出:\n%s", out)
	}
	if !strings.Contains(out, "归档候选检查失败") || !strings.Contains(out, "MNEMO_ARCHIVE_KEEP") {
		t.Fatalf("非法 MNEMO_ARCHIVE_KEEP 应报出来（含变量名）：\n%s", out)
	}
}

// TestArchiveFlagValidationAndLegacyJSON ① --days / --keep 非法值直接报错（不静默换默认）；
// ② 旧格式归档 + --allow-legacy + --json 只出纯 JSON（restored 计数在 JSON 里，人读文案走 io.Discard）。
func TestArchiveFlagValidationAndLegacyJSON(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"archive", "--days", "0"}, "--days 必须 >= 1"},
		{[]string{"archive", "--days", "-3"}, "--days 必须 >= 1"},
		{[]string{"archive", "--keep", "-1"}, "--keep 必须 >= 0"},
	} {
		out, err := runCLI(t, append(append([]string{}, c.args...), "--db", dbPath)...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%v 应报 %q：err=%v\n%s", c.args, c.want, err, out)
		}
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(store.Note{Kind: "decision", State: "rejected", Text: "旧格式归档里的结论"})
	if err != nil {
		t.Fatal(err)
	}
	// 手写旧格式归档：只有 notes 行、没有 sha256 校验行
	line, err := json.Marshal(store.Note{ID: id, Kind: "decision", State: "rejected", Text: "旧格式归档里的结论"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`DELETE FROM notes WHERE id = ?1`, id); err != nil {
		t.Fatal(err)
	}
	lf := filepath.Join(t.TempDir(), "legacy.jsonl")
	if err := os.WriteFile(lf, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "archive", "--db", dbPath, "--restore", lf, "--allow-legacy", "--json")
	if err != nil {
		t.Fatalf("archive --restore --allow-legacy --json: %v\n%s", err, out)
	}
	var res archiveRestoreResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("--allow-legacy --json 应输出纯 JSON：%v\n%s", err, out)
	}
	if res.Restored != 1 {
		t.Fatalf("旧格式 --json 恢复应 restored=1：%+v\n%s", res, out)
	}
}

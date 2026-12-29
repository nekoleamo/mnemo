package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 结论层的机械核验：只认账（来源会话在不在、结论里的路径在不在），不猜。

func auditNote(t *testing.T, db *DB, n Note) int64 {
	t.Helper()
	n.Kind = "decision"
	id, err := db.AddNote(n)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAuditNotesFindsOrphan(t *testing.T) {
	db := declTestDB(t)
	ok := auditNote(t, db, Note{Project: "/tmp/p", Text: "沙箱脚本用 tools/sandbox.sh"})
	orphan := auditNote(t, db, Note{Project: "/tmp/p", Text: "某个结论", SourceSession: "01gone-gone-gone-gone"})

	issues, err := db.AuditNotes(100, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 {
		t.Fatalf("只该报 1 条 orphan：%+v", issues)
	}
	if issues[0].NoteID != orphan || issues[0].Code != "orphan" {
		t.Fatalf("报错了：%+v", issues[0])
	}
	if issues[0].NoteID == ok {
		t.Fatal("没有来源会话的笔记不该报 orphan")
	}
	if issues[0].Action == "" || issues[0].Detail == "" {
		t.Fatalf("可疑项必须给详情与下一步：%+v", issues[0])
	}
}

func TestAuditNotesSoftDeletedSessionIsOrphan(t *testing.T) {
	db := declTestDB(t)
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count, deleted_at)
		VALUES ('s-forgotten','pi','pi','/tmp/p',1,'x',1,1)`); err != nil {
		t.Fatal(err)
	}
	auditNote(t, db, Note{Project: "/tmp/p", Text: "结论", SourceSession: "s-forgotten"})
	issues, err := db.AuditNotes(100, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || issues[0].Code != "orphan" {
		t.Fatalf("软删的会话也该算 orphan（读路径看不见它，结论同样无从核对）：%+v", issues)
	}
}

func TestAuditNotesFindsMissingPath(t *testing.T) {
	db := declTestDB(t)
	proj := t.TempDir() // 解析根：库里的 project 是归一化短名，不能当根用
	if err := os.MkdirAll(filepath.Join(proj, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "docs", "在.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	projName := filepath.Base(proj) // 库里的 project 是归一化短名，与根目录名对得上才绑定
	auditNote(t, db, Note{Project: projName, Text: "细节在 docs/在.md 里"})
	auditNote(t, db, Note{Project: projName, Text: "细节在 docs/没了.md 里"})
	// 不该误报的：绝对路径、纯数字/端口、没有扩展名的斜杠词
	auditNote(t, db, Note{Project: projName, Text: "服务在 127.0.0.1:18201，方案 A/B 二选一，见 /tmp/x.md"})

	issues, err := db.AuditNotes(100, proj)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 {
		t.Fatalf("只该报 1 条 stale-path：%+v", issues)
	}
	if issues[0].Code != "stale-path" || issues[0].Detail == "" {
		t.Fatalf("报得不对：%+v", issues[0])
	}
}

func TestAuditNotesSkipsWhenRootMissing(t *testing.T) {
	db := declTestDB(t)
	auditNote(t, db, Note{Project: "p", Text: "见 docs/没了.md"})
	// 根目录不存在、文档层也没索引过：两条判断路都关着，此时不该报
	// （否则跨机同步过来的笔记全是假告警）
	issues, err := db.AuditNotes(100, "/tmp/这台机器上没有这个目录-"+t.Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 0 {
		t.Fatalf("无从来判断时不该报路径问题：%+v", issues)
	}
}

// TestAuditNotesPathViaDocIndex 跨机场景：根目录不在本机，但文档层索引过同一份仓库 ——
// 按 rel 后缀也算"在"，否则每台机器都会对别人的路径刷一屏 stale-path。
func TestAuditNotesPathViaDocIndex(t *testing.T) {
	db := declTestDB(t)
	for _, rel := range []string{"docs/在.md", "internal/store/notes.go"} {
		if _, err := db.W().Exec(`INSERT INTO docs(root, rel, lang, bytes, mtime, updated_at) VALUES ('/other/repo',?,'zh',1,1,1)`, rel); err != nil {
			t.Fatal(err)
		}
	}
	auditNote(t, db, Note{Project: "p", Text: "细节在 docs/在.md；实现见 internal/store/notes.go"})
	root := t.TempDir() // 根存在但不含这两个文件，靠文档层索引兜底
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	issues, err := db.AuditNotes(100, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 0 {
		t.Fatalf("文档层索引过这两份文件，不该报 stale-path：%+v", issues)
	}
}

func TestAuditNotesSkipsRetiredStates(t *testing.T) {
	db := declTestDB(t)
	id := auditNote(t, db, Note{Project: "/tmp/p", Text: "旧结论", SourceSession: "01gone"})
	if _, err := db.UpdateNote(id, NotePatch{State: "rejected"}); err != nil {
		t.Fatal(err)
	}
	issues, err := db.AuditNotes(100, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 0 {
		t.Fatalf("rejected/superseded 已经不参与召回，不该进核验清单：%+v", issues)
	}
}

func TestMarkPagesStaleBySession(t *testing.T) {
	db := declTestDB(t)
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"s1", "s2"} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p',1,'t',1)`, sid); err != nil {
			t.Fatal(err)
		}
	}
	pid, err := db.AddPage(Page{Project: "p", Question: "怎么起服务", ContentMD: "旧结论", Sessions: []string{"s1"}})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := db.MarkPagesStaleBySession("s1"); err != nil || n != 1 {
		t.Fatalf("应标脏 1 页：n=%d err=%v", n, err)
	}
	p, err := db.PageByID(pid)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Stale {
		t.Fatal("页没被标脏")
	}
	if n, _ := db.MarkPagesStaleBySession("s2"); n != 0 {
		t.Fatalf("不相关会话的页不该被动：%d", n)
	}
	if n, _ := db.MarkPagesStaleBySession(""); n != 0 {
		t.Fatalf("空会话 id 应短路：%d", n)
	}
}

// 引文核验（v18）：错误记忆里最难发现的一类是"把来源里的意思抽歪了"，
// 只有"结论 vs 原话"的逐字比对能自动抓到。

func quoteFixture(t *testing.T) (*DB, string) {
	t.Helper()
	db := declTestDB(t)
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s1','pi','pi','/tmp/p',1,'t',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn",
			Text: "决定：构建一律走 tools/sandbox.sh，\n别直跑宿主"},
	}); err != nil {
		t.Fatal(err)
	}
	return db, "s1"
}

func TestQuoteTrimAndMatch(t *testing.T) {
	// 折空白 + 截断
	if got := QuoteTrim("  决定：  构建\n一律走  "); got != "决定： 构建 一律走" {
		t.Fatalf("空白没折成单空格：%q", got)
	}
	long := strings.Repeat("字", NoteQuoteMaxRunes+10)
	if n := len([]rune(QuoteTrim(long))); n != NoteQuoteMaxRunes {
		t.Fatalf("引文没截到 %d：%d", NoteQuoteMaxRunes, n)
	}
	// 逐字命中（换行/多空格不影响）
	if !QuoteInText("构建一律走 tools/sandbox.sh， 别直跑宿主", "决定：构建一律走 tools/sandbox.sh，\n别直跑宿主") {
		t.Fatal("折空白后应判定命中")
	}
	if QuoteInText("", "任何文本") || QuoteInText("不在这句话里", "决定：构建走沙箱") {
		t.Fatal("空引文或不在文本里的引文不该命中")
	}
}

func TestNoteQuoteCheckScopedToSession(t *testing.T) {
	db, sid := quoteFixture(t)
	hit, evID, err := db.NoteQuoteCheck(sid, "构建一律走 tools/sandbox.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !hit || evID == 0 {
		t.Fatalf("应在本会话找到引文：hit=%v ev=%d", hit, evID)
	}
	// 别的会话里的同一句话不能算（否则"从哪来"就无从证明了）
	if hit, _, _ := db.NoteQuoteCheck("s-other", "构建一律走 tools/sandbox.sh"); hit {
		t.Fatal("别的会话不算命中")
	}
	if hit, _, _ := db.NoteQuoteCheck(sid, ""); hit {
		t.Fatal("空引文不算命中")
	}
}

func TestRecheckQuotes(t *testing.T) {
	db, sid := quoteFixture(t)
	good := auditNote(t, db, Note{Project: "p", Text: "构建走 sandbox.sh", SourceSession: sid, Quote: "构建一律走 tools/sandbox.sh"})
	bad := auditNote(t, db, Note{Project: "p", Text: "构建直接跑宿主", SourceSession: sid, Quote: "允许直跑宿主"})
	n, ids, err := db.RecheckQuotes(100)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || len(ids) != 1 || ids[0] != good {
		t.Fatalf("只该核验通过 good：n=%d ids=%v", n, ids)
	}
	g, _ := db.NoteByID(good)
	if g.VerifiedAt == 0 {
		t.Fatal("通过核验的笔记应写 verified_at")
	}
	b, _ := db.NoteByID(bad)
	if b.VerifiedAt != 0 {
		t.Fatal("引文对不上的不该被标成已核验")
	}
	if b.State != "accepted" {
		t.Fatal("核验失败不改状态（作废是人的决定）")
	}
}

// TestAuditResolvesShortSessionID 八位短会话 id 不算 orphan（这是 `note verify` 第一次真跑就踩的坑）。
//
// 真库实测（2026-12-04）：10 条笔记的 `source_session` 是 `01a0004f` 这种手敲得动的短写法，
// 而 `sessions.id` 是完整 UUID —— 精确匹配把它们全报成 orphan。假 orphan 比漏报更坏：
// 一张清单只要有一条假的，剩下的就没人看了。
func TestAuditResolvesShortSessionID(t *testing.T) {
	db, sid := quoteFixture(t) // sid = "s1"（短，但这里造一个长 id 更贴近真实形态）
	fullID := "01a0004f-0000-0000-0000-000000000000"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?, 'pi','pi','/tmp/p',1,'长 id',1)`, fullID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{{SessionID: fullID, TurnIdx: 1, TS: 1, Role: "assistant",
		Kind: "turn", Text: "结论在这句话里：构建一律走 sandbox.sh"}}); err != nil {
		t.Fatal(err)
	}
	// 写短 id：AddNote 会把它归一成完整 id
	id, err := db.AddNote(Note{Project: "p", Kind: "decision", Text: "构建走 sandbox.sh",
		SourceSession: "01a0004f", Quote: "构建一律走 sandbox.sh"})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := db.NoteByID(id)
	if n.SourceSession != fullID {
		t.Fatalf("写路径应把短 id 归一成完整 id：%s", n.SourceSession)
	}
	// 直接塞一条没归一的历史数据，核验也要认（前缀解析）
	if _, err := db.W().Exec(`UPDATE notes SET source_session = '01a0004f' WHERE id = ?1`, id); err != nil {
		t.Fatal(err)
	}
	issues, err := db.AuditNotes(100, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range issues {
		if it.Code == "orphan" {
			t.Fatalf("短 id 不该报 orphan：%+v", it)
		}
		if it.Code == "quote-mismatch" {
			t.Fatalf("短 id 也要能核引文：%+v", it)
		}
	}
	_ = sid
}

// TestAuditLimitRejected limit < 1 不再被静默夹成默认 200：调用方拿到错误，
// 不会出现「JSON 里 checked_limit:0、实际扫了 200 条」这种自相矛盾的输出。
func TestAuditLimitRejected(t *testing.T) {
	db := declTestDB(t)
	for _, bad := range []int{0, -1, -100} {
		if _, err := db.AuditNotes(bad, ""); err == nil || !strings.Contains(err.Error(), "limit 必须 >= 1") {
			t.Fatalf("AuditNotes(%d) 应报 limit 越界，得到 %v", bad, err)
		}
		if _, _, err := db.RecheckQuotes(bad); err == nil || !strings.Contains(err.Error(), "limit 必须 >= 1") {
			t.Fatalf("RecheckQuotes(%d) 应报 limit 越界，得到 %v", bad, err)
		}
	}
	// 合法值照常工作（确认上面的错误来自校验，不是查询坏了）
	if _, err := db.AuditNotes(1, ""); err != nil {
		t.Fatalf("AuditNotes(1) 应正常：%v", err)
	}
	if _, _, err := db.RecheckQuotes(1); err != nil {
		t.Fatalf("RecheckQuotes(1) 应正常：%v", err)
	}
}

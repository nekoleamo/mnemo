package store

import (
	"database/sql"
	"testing"
)

// TestForgetSessionHardCascade 硬删必须把**派生层**一起清掉。
//
// 守的是一次审计发现的洞（2026-11-25）：`forget --hard` 以前只删 sessions/events/blob，
// 剩下的由 FK 级联带走。但级联管不到三处：
//
//	page_sessions   没有 FK 的成员表 → 孤儿行，页"还记得"这个会话
//	pages/revisions 页正文是人能读的会话摘录 → 忘了会话，摘录还在库里
//	inject_log      记录了"哪轮注入过哪些条目"（含会话 id）
//	notes           source_session 无 FK → 从该会话提取的结论留在库里
//
// 隐私命令少清一张表，用户就得到一个"看起来忘了"的库。
func TestForgetSessionHardCascade(t *testing.T) {
	db, err := Open(t.TempDir() + "/mnemo.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.W().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// 两个会话：s1 要被忘掉，s2 留在页里（页因此只标过期、不整页删）
	mustExec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s1','pi','pi','/p',100,'沙箱构建失败','1'), ('s2','pi','pi','/p',200,'依赖升级报错','1')`)
	mustExec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('s1',1,100,'user','turn','沙箱里跑构建脚本总失败','沙箱里跑构建脚本总失败','h1'),
		       ('s2',1,200,'user','turn','依赖升级报错','依赖升级报错','h2')`)
	mustExec(`INSERT INTO event_blobs(event_id, codec, data)
		SELECT id, 'raw', x'00' FROM events WHERE session_id='s1'`)
	mustExec(`INSERT INTO cards(session_id, project, title, text, text_bigram, ts, built_at)
		VALUES ('s1','/p','沙箱构建失败','摘要','',100,100)`)
	mustExec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
		VALUES ('s1','s0','m',2,x'0000803f0000803f',100)`)
	mustExec(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, created_at)
		VALUES ('s1','怎么跑构建','怎么跑构建','', 'doc2query', 100)`)
	// 两页：p1 只有 s1（会整页删），p2 有 s1+s2（标过期）
	mustExec(`INSERT INTO pages(id, project, folder, slug, question, content_md, source, updated_at)
		VALUES (1,'/p','/','p1','p1 的问题','摘录：沙箱里跑构建脚本总失败','cluster',100),
		       (2,'/p','/','p2','p2 的问题','摘录：沙箱里跑构建脚本总失败 + 依赖升级','cluster',100)`)
	mustExec(`INSERT INTO page_sessions(page_id, session_id) VALUES (1,'s1'), (2,'s1'), (2,'s2')`)
	mustExec(`INSERT INTO page_revisions(page_id, revision, content_md, author, created_at)
		VALUES (2,1,'旧正文：沙箱里跑构建脚本总失败','human',100)`)
	mustExec(`INSERT INTO inject_log(session_id, ts, hook, bytes, items_json)
		VALUES ('s1',100,'pre_compact',120,'[{"session":"s1","text":"沙箱里跑构建脚本总失败"}]')`)
	// 派生笔记：一条非 pinned（删），一条 pinned（保留正文、断源、退回 pending）
	mustExec(`INSERT INTO notes(kind, text, source_session, pinned, created_at, updated_at)
		VALUES ('gotcha','沙箱里跑构建要先跑脚本','s1',0,100,100),
		       ('decision','构建一律走 sandbox.sh','s1',1,100,100)`)

	rep, err := db.ForgetSession("s1", true)
	if err != nil {
		t.Fatalf("硬删: %v", err)
	}
	if rep.Events != 1 || rep.Blobs != 1 || rep.Cards != 1 || rep.Queries != 1 || rep.Vectors != 1 {
		t.Fatalf("报告数目不对: %+v", rep)
	}
	if rep.PageMembers != 2 || rep.PagesDeleted != 1 || rep.PagesStale != 1 || rep.PageRevs != 1 {
		t.Fatalf("页层清理不对: %+v", rep)
	}
	if rep.InjectLogs != 1 || rep.NotesDeleted != 1 || rep.NotesPinned != 1 {
		t.Fatalf("注入/笔记清理不对: %+v", rep)
	}

	// 逐表确认「库里不再有这段文本」
	check := func(what, q string, want int) {
		t.Helper()
		var n int
		if err := db.R().QueryRow(q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if n != want {
			t.Fatalf("%s：期望 %d，实际 %d（%s）", what, want, n, q)
		}
	}
	check("会话行", `SELECT COUNT(*) FROM sessions WHERE id='s1'`, 0)
	check("事件行", `SELECT COUNT(*) FROM events WHERE session_id='s1'`, 0)
	check("blob", `SELECT COUNT(*) FROM event_blobs WHERE event_id NOT IN (SELECT id FROM events)`, 0)
	check("卡", `SELECT COUNT(*) FROM cards WHERE session_id='s1'`, 0)
	check("向量", `SELECT COUNT(*) FROM session_vectors WHERE session_id='s1'`, 0)
	check("合成问", `SELECT COUNT(*) FROM session_queries WHERE session_id='s1'`, 0)
	check("页成员孤儿", `SELECT COUNT(*) FROM page_sessions WHERE session_id='s1'`, 0)
	check("只有 s1 的页", `SELECT COUNT(*) FROM pages WHERE id=1`, 0)
	check("还留在页里的 s2", `SELECT COUNT(*) FROM page_sessions WHERE session_id='s2'`, 1)
	check("含摘录的页标过期", `SELECT COUNT(*) FROM pages WHERE id=2 AND stale=1`, 1)
	check("页历史版本", `SELECT COUNT(*) FROM page_revisions`, 0)
	check("注入记账", `SELECT COUNT(*) FROM inject_log WHERE session_id='s1'`, 0)
	check("非 pinned 派生笔记", `SELECT COUNT(*) FROM notes WHERE source_session='s1'`, 0)
	// pinned 笔记：正文留着（人确认过），但断源 + 退回待定
	var state string
	var src sql.NullString
	if err := db.R().QueryRow(`SELECT state, source_session FROM notes WHERE pinned=1`).Scan(&state, &src); err != nil {
		t.Fatal(err)
	}
	if src.Valid || state != "pending" {
		t.Fatalf("pinned 笔记应断源并退回 pending：state=%s source=%v", state, src)
	}

	// FTS 必须跟着失效（否则「忘了」之后还能被查到 —— events 的 UPDATE/DELETE 触发器兜住了这条）
	var hits int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_fts WHERE events_fts MATCH '构建脚本'`).Scan(&hits); err != nil && err != sql.ErrNoRows {
		t.Fatalf("查 FTS: %v", err)
	}
	if hits != 0 {
		t.Fatalf("硬删后 FTS 仍能命中 %d 条：索引与表不一致", hits)
	}
	_ = state
}

package store

import (
	"testing"
)

// TestPageStalenessDetectsNewEvents 成员会话在页更新之后又长出新事件 ⇒ 该页标过期。
//
// 这条守的是 B3 的核心判断：只标记、不自动改写人工页。
// pinned 的语义是"人定过"，自动重写会让人不敢再改页。
func TestPageStalenessDetectsNewEvents(t *testing.T) {
	db := newNoteDB(t)
	mustExec := func(q string, args ...any) {
		if _, err := db.W().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO sources(id, kind, root, enabled) VALUES ('pi','jsonl','/tmp',1)`)
	mustExec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s1','pi','pi','/tmp/p',1000,'会话一',3)`)
	id, err := db.AddPage(Page{Project: "demo", Question: "手动页", ContentMD: "人写的正文", Pinned: true, Sessions: []string{"s1"}})
	if err != nil {
		t.Fatal(err)
	}
	// 页更新之后才来的事件
	page, _ := db.PageByID(id)
	mustExec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('s1', 1, ?, 'assistant', 'turn', '页更新后的新内容', '页更新后的新内容', 'h1')`, page.UpdatedAt+5000)

	st, err := db.PageStaleness()
	if err != nil {
		t.Fatal(err)
	}
	if len(st) != 1 {
		t.Fatalf("应有一页，得到 %d", len(st))
	}
	if st[0].NewEvents != 1 || st[0].Stale {
		t.Fatalf("应检测到 1 条新事件且尚未标记：%+v", st[0])
	}
	if !st[0].Pinned {
		t.Fatal("pinned 应该被读出来（决定能不能自动改写）")
	}
	if err := db.SetPageStale(id, true); err != nil {
		t.Fatal(err)
	}
	st, _ = db.PageStaleness()
	if !st[0].Stale {
		t.Fatal("标记没落库")
	}
	// 标记 stale 不该动 revision（它不是一次内容修改）
	if p, _ := db.PageByID(id); p.Revision != 1 {
		t.Fatalf("打 stale 不该改 revision，得到 %d", p.Revision)
	}
}

// TestUpsertClusterPagesKeepsIDs 派生页增量更新：**页 id 必须尽量保住**，人工页不受影响。
//
// 这是 F5 的核心不变量。以前的 ReplaceClusterPages 是"删光重建"，页 id 每次都变 ——
// 于是 note→page 引用、reflect 的证据链、任何外链在每次重建后都失效。
// 现在按"成员重叠 ≥50% 就复用 id"，同一批会话重算两次 id 不变。
func TestUpsertClusterPagesKeepsIDs(t *testing.T) {
	db := newNoteDB(t)
	mustExec := func(q string, args ...any) {
		if _, err := db.W().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO sources(id, kind, root, enabled) VALUES ('pi','jsonl','/tmp',1)`)
	for _, sid := range []string{"s1", "s2", "s3"} {
		mustExec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p',1000,'会话',3)`, sid)
	}
	human, err := db.AddPage(Page{Project: "demo", Question: "人写的页", ContentMD: "人工正文", Pinned: true, Sessions: []string{"s1"}})
	if err != nil {
		t.Fatal(err)
	}

	// 第一次：两页（s1+s2 / s3）
	added, updated, removed, err := db.UpsertClusterPages([]Page{
		{Project: "demo", Question: "簇 A", ContentMD: "A", Keywords: "a", Sessions: []string{"s1", "s2"}},
		{Project: "demo", Question: "簇 B", ContentMD: "B", Keywords: "b", Sessions: []string{"s3"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if added != 2 || updated != 0 || removed != 0 {
		t.Fatalf("首次应新增 2：+%d ~%d -%d", added, updated, removed)
	}
	pages, _ := db.ListPages("demo", 10)
	byQ := map[string]int64{}
	for _, p := range pages {
		byQ[p.Question] = p.ID
	}
	idA := byQ["簇 A"]
	if idA == 0 {
		t.Fatalf("没找到簇 A：%+v", byQ)
	}

	// 第二次：成员几乎不变（s1+s2 少一个都是 ≥50% 重叠）→ 必须复用 id、revision+1
	added, updated, removed, err = db.UpsertClusterPages([]Page{
		{Project: "demo", Question: "簇 A（改名）", ContentMD: "A2", Keywords: "a", Sessions: []string{"s1", "s2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if added != 0 || updated != 1 || removed != 1 {
		t.Fatalf("第二次应更新 1、删除 1（簇 B 消失）：+%d ~%d -%d", added, updated, removed)
	}
	if p, _ := db.PageByID(idA); p == nil || p.Question != "簇 A（改名）" || p.Revision != 2 {
		t.Fatalf("页 id 应被复用且 revision+1：%+v", p)
	}
	if p, _ := db.PageByID(human); p == nil || p.Question != "人写的页" {
		t.Fatal("人工页不该被派生页更新动到")
	}
	// 成员关系也要跟着更新（删掉的簇 B 的成员不该还挂着）
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM page_sessions WHERE page_id = ?`, idA).Scan(&n); err != nil || n != 2 {
		t.Fatalf("簇 A 的成员应剩 2 个：%d %v", n, err)
	}
	if pages, _ := db.ListPages("demo", 10); len(pages) != 2 {
		t.Fatalf("最终应有 2 页（1 人工 + 1 派生），得到 %d", len(pages))
	}
}

// TestUpsertClusterPagesSlugCollision slug 唯一约束撞车不能把整批更新搞挂。
//
// 真实踩到的坑：pages 上有 UNIQUE(project, folder, slug)，而"改名"时新 slug 可能
// 正好等于另一张也参与更新的旧页的 slug —— 一段式更新时谁先谁后决定成败，
// 实测直接报 UNIQUE constraint failed，然后整批回滚（派生页原地不动，还看不出原因）。
func TestUpsertClusterPagesSlugCollision(t *testing.T) {
	db := newNoteDB(t)
	mustExec := func(q string, args ...any) {
		if _, err := db.W().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO sources(id, kind, root, enabled) VALUES ('pi','jsonl','/tmp',1)`)
	for _, sid := range []string{"s1", "s2"} {
		mustExec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p',1000,'会话',3)`, sid)
	}
	// 两张旧派生页，slug 分别是 a / b
	if _, _, _, err := db.UpsertClusterPages([]Page{
		{Project: "demo", Question: "A", ContentMD: "a", Sessions: []string{"s1"}},
		{Project: "demo", Question: "B", ContentMD: "b", Sessions: []string{"s2"}},
	}); err != nil {
		t.Fatal(err)
	}
	// 第二轮：两页互换"名字"（A 的内容变成 B 的 slug，反之亦然）
	added, updated, removed, err := db.UpsertClusterPages([]Page{
		{Project: "demo", Question: "B", ContentMD: "a2", Sessions: []string{"s1"}},
		{Project: "demo", Question: "A", ContentMD: "b2", Sessions: []string{"s2"}},
	})
	if err != nil {
		t.Fatalf("互换 slug 时不该报错：%v", err)
	}
	if added != 0 || updated != 2 || removed != 0 {
		t.Fatalf("应只更新 2 页：+%d ~%d -%d", added, updated, removed)
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM pages WHERE source='cluster'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("派生页数应稳定在 2：%d %v", n, err)
	}
	// 不能出现 slug 重复（唯一约束本身也保证了，但先把话说清楚）
	var dup int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM (SELECT project, folder, slug FROM pages
		GROUP BY 1,2,3 HAVING COUNT(*) > 1)`).Scan(&dup); err != nil || dup != 0 {
		t.Fatalf("不该有重复 slug：%d %v", dup, err)
	}
}

package store

import (
	"strings"
	"testing"
)

// TestPagesCRUDAndMembers 页层的最小闭环：建页 → 读回成员 → 改（rev+1 并留历史）→ 删。
func TestPagesCRUDAndMembers(t *testing.T) {
	db := newNoteDB(t)
	id, err := db.AddPage(Page{
		Project: "demo", Question: "这个项目的构建惯例是什么",
		ContentMD: "go build ./... + go test ./...",
		Keywords:  "构建 测试 惯例",
		Source:    "manual",
		Sessions:  []string{"s1", "s2", "s1"}, // 重复成员要被去重
	})
	if err != nil {
		t.Fatalf("AddPage: %v", err)
	}
	p, err := db.PageByID(id)
	if err != nil || p == nil {
		t.Fatalf("PageByID: %v %v", err, p)
	}
	if len(p.Sessions) != 2 {
		t.Fatalf("成员应去重为 2，得到 %v", p.Sessions)
	}
	if p.Revision != 1 || p.Source != "manual" {
		t.Fatalf("初始 rev/source 不对：%d %q", p.Revision, p.Source)
	}
	if p.Slug == "" || p.Folder != "/" {
		t.Fatalf("slug/folder 没兜底：%q %q", p.Slug, p.Folder)
	}

	// 改一次：revision 必须 +1，且 page_revisions 留两行（v1 的设计终于有写入路径了）
	ok, err := db.UpdatePage(id, PagePatch{ContentMD: "新的答案", Sessions: []string{"s3"}})
	if err != nil || !ok {
		t.Fatalf("UpdatePage: %v %v", err, ok)
	}
	p, _ = db.PageByID(id)
	if p.Revision != 2 || p.ContentMD != "新的答案" || len(p.Sessions) != 1 {
		t.Fatalf("更新后不对：rev=%d content=%q members=%v", p.Revision, p.ContentMD, p.Sessions)
	}
	var revs int
	if err := db.R().QueryRow(`SELECT count(*) FROM page_revisions WHERE page_id = ?`, id).Scan(&revs); err != nil {
		t.Fatal(err)
	}
	if revs != 2 {
		t.Fatalf("修订历史应有 2 条，得到 %d", revs)
	}

	// slug 冲突要自动追加序号，而不是插入失败或覆盖
	id2, err := db.AddPage(Page{Project: "demo", Question: "这个项目的构建惯例是什么", ContentMD: "x"})
	if err != nil {
		t.Fatalf("同名页 AddPage: %v", err)
	}
	p2, _ := db.PageByID(id2)
	if p2.Slug == "" || p2.Slug == p.Slug && false {
		t.Fatalf("同名页 slug 应不同：%q vs %q", p2.Slug, p.Slug)
	}
	if p2.Slug == p.Slug {
		t.Fatalf("同名页 slug 撞了：%q", p2.Slug)
	}

	// 删页要把成员与修订一起删掉，但不能动会话本身
	if ok, err := db.DeletePage(id); err != nil || !ok {
		t.Fatalf("DeletePage: %v %v", err, ok)
	}
	var left int
	if err := db.R().QueryRow(`SELECT count(*) FROM page_sessions WHERE page_id = ?`, id).Scan(&left); err != nil {
		t.Fatalf("查询 page_sessions 失败（断言不能吞掉 err）：%v", err)
	}
	if left != 0 {
		t.Fatalf("删页后成员残留 %d 条", left)
	}
	if p, _ := db.PageByID(id); p != nil {
		t.Fatal("删页后还能读到")
	}
}

// TestPagesBigramAndSearch 页的中文召回：bigram 必须能被 FTS 命中（与 notes 同一套坑）。
func TestPagesBigramAndSearch(t *testing.T) {
	db := newNoteDB(t)
	if _, err := db.AddPage(Page{
		Project: "demo", Question: "换向量模型后向量表要重建吗",
		ContentMD: "要重建：同维度不等于同向量空间",
		Keywords:  "向量 重建 embedding",
	}); err != nil {
		t.Fatal(err)
	}
	// 直接查 FTS：中文 bigram 命中（unicode61 把连续汉字当一个 token，靠 bigram 列绕开）
	var n int
	err := db.R().QueryRow(`SELECT count(*) FROM pages_fts WHERE pages_fts MATCH ?`, "向量").Scan(&n)
	if err != nil {
		t.Fatalf("pages_fts 查询失败（可能没建 bigram 索引）：%v", err)
	}
	if n == 0 {
		t.Fatal("`向量` 没命中页：bigram 预切或 FTS 列没接上")
	}
	// 重算 bigram 不该改变命中数
	if _, err := db.ReindexPages(); err != nil {
		t.Fatal(err)
	}
	db.R().QueryRow(`SELECT count(*) FROM pages_fts WHERE pages_fts MATCH ?`, "重建").Scan(&n)
	if n == 0 {
		t.Fatal("reindex 后 `重建` 命中不到页")
	}
}

// TestPagesHealthCounts stale 成员必须被报出来（页指向已清理的会话 = 静默失效）。
func TestPagesHealthCounts(t *testing.T) {
	db := newNoteDB(t)
	id, err := db.AddPage(Page{Project: "demo", Question: "孤儿页", ContentMD: "x"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := db.PagesHealth()
	if err != nil {
		t.Fatal(err)
	}
	if h.Total != 1 || h.NoSessions != 1 {
		t.Fatalf("健康度不对：%+v", h)
	}
	if _, err := db.UpdatePage(id, PagePatch{Sessions: []string{"不存在的会话"}}); err != nil {
		t.Fatal(err)
	}
	h, _ = db.PagesHealth()
	if len(h.StaleSession) != 1 || h.StaleSession[0] != id {
		t.Fatalf("应报出 1 个失效成员页，得到 %+v", h.StaleSession)
	}
}

// TestSlugifyDeterministic slug 是跨机器同步的认领键：同一句话在两台机器上必须生成同一个 slug。
//
// 第一版对纯中文问题回落成 `p<时间戳>` —— 同步时两台机器互相认不出来，页会重复出现。
func TestSlugifyDeterministic(t *testing.T) {
	a := slugify("换向量模型后向量表要重建吗")
	b := slugify("换向量模型后向量表要重建吗")
	if a != b {
		t.Fatalf("同一问题两次生成不同 slug：%q vs %q", a, b)
	}
	if len(a) < 3 {
		t.Fatalf("slug 太短：%q", a)
	}
	if a == slugify("另一个完全不同的问题") {
		t.Fatal("不同问题撞了同一个 slug（哈希/截断有问题）")
	}
	// 有 ASCII 的问题仍用可读形式（人看得懂）
	if got := slugify("Fix recall latency in vector.go"); !strings.HasPrefix(got, "fix-recall") {
		t.Fatalf("ASCII 问题应生成可读 slug，得到 %q", got)
	}
}

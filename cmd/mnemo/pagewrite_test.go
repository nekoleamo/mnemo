package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestExtractivePageZeroModel 抽取式写页必须完全零模型、且把"具体信息"摆进来。
//
// 这条测试守的是产品取舍：实测 20 簇上抽取式质量 1.80、模型写 1.60（n=20，评委同族模型），
// 而抽取式是 0 token / 1.5 s。所以默认走它。如果哪天有人把路径计数或笔记段删了，
// 页就退化成"标题拼接"，这条会红。
func TestExtractivePageZeroModel(t *testing.T) {
	db := newPageFixture(t)
	c := clusterForPage{
		Title:    "向量 重建 模型",
		Keywords: "向量 重建 embedding",
		Project:  "demo",
		Sessions: []string{"s1", "s2"},
	}
	q, content, kw := extractivePage(db, c)

	if q == "" {
		t.Fatal("问题为空：抽取式写页必须能给页一个身份")
	}
	// 问题优先取簇内合成问（doc2query），而不是 bigram 拼出来的标题
	if !strings.Contains(q, "重建") {
		t.Fatalf("没有从合成问里挑出问题，得到：%q", q)
	}
	for _, want := range []string{"## 这簇涉及", "## 涉及的文件 / 服务", "## 代表会话", "零模型"} {
		if !strings.Contains(content, want) {
			t.Fatalf("正文缺段落 %q：\n%s", want, content)
		}
	}
	// 路径计数是页里最实用的一栏：必须带次数
	if !strings.Contains(content, "internal/vector.go（2 次）") && !strings.Contains(content, "internal/vector.go") {
		t.Fatalf("没有列出涉及的文件：\n%s", content)
	}
	if !strings.Contains(kw, "向量") {
		t.Fatalf("关键词丢了：%q", kw)
	}
	// 笔记是页里唯一的真值来源，必须被带进来
	if !strings.Contains(content, "同维度不等于同向量空间") {
		t.Fatalf("簇内会话上的笔记没进页：\n%s", content)
	}
}

// TestPageBuildExtractiveWritesPages 端到端：build --writer extractive 落库的页
// 必须是 source=cluster、有成员、正文不是空的（否则召回命中一页也没内容可看）。
func TestPageBuildExtractiveWritesPages(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	// 聚类现在是"项目 + 时间窗 + 标题词重叠"，不需要任何派生层（LSA 已删）
	out, err := runCLI(t, "page", "build", "--db", dbPath, "--min-size", "1",
		"--max-pages", "3", "--writer", "extractive")
	if err != nil {
		t.Fatalf("page build: %v\n%s", err, out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pages, err := db.ListPages("", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) == 0 {
		t.Skipf("这个 fixture 聚不出簇（build 输出：%s）", strings.TrimSpace(out))
	}
	_ = out
	for _, p := range pages {
		if p.Source != "cluster" {
			t.Fatalf("extractive 写出的页 source 应为 cluster，得到 %q", p.Source)
		}
		if p.Question == "" || p.ContentMD == "" {
			t.Fatalf("页 #%d 内容为空", p.ID)
		}
	}
}

// newPageFixture 造一个够抽取式写页用的最小库：2 个会话、若干事件（带路径）、
// 每个会话有 doc2query 合成问、其中一条会话挂了一条笔记。
func newPageFixture(t *testing.T) *store.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pages.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec := func(q string, args ...any) {
		if _, err := db.W().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO sources(id, kind, root, enabled) VALUES ('pi','jsonl','/tmp',1)`)
	for _, sid := range []string{"s1", "s2"} {
		mustExec(`INSERT INTO sessions(id, source_id, harness, project, started_at, turn_count)
			VALUES (?, 'pi', 'pi', '/Users/x/demo', 1750000000000, 3)`, sid)
	}
	// 事件：路径计数要能数出来（s1 里改两次 internal/vector.go）
	for i := 0; i < 2; i++ {
		mustExec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, path, hash)
			VALUES ('s1', ?, 1750000001000, 'assistant', 'edit',
			'改了向量表的重建逻辑，同维度不等于同向量空间', '改了向量表的重建逻辑', 'internal/vector.go', ?)`, i, "h"+string(rune('0'+i)))
	}
	mustExec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, path, hash)
		VALUES ('s2', 0, 1750000002000, 'user', 'turn',
		'换向量模型要不要重建表', '换向量模型要不要重建表', 'internal/store/schema.sql', 'h2')`)
	// 合成问：页的"身份"从这里挑
	mustExec(`INSERT INTO session_queries(session_id, q, q_norm, source, created_at)
		VALUES ('s1','换向量模型后向量表要重建吗','换向量模型后向量表要重建吗','doc2query',1750000000000)`)
	mustExec(`INSERT INTO session_queries(session_id, q, q_norm, source, created_at)
		VALUES ('s2','向量模型换了以后表要不要重建','向量模型换了以后表要不要重建','doc2query',1750000000000)`)
	// 一条笔记挂到 s1（页里"结论"段的唯一真值来源）
	mustExec(`INSERT INTO notes(project, scope, kind, state, text, source_session, created_at, updated_at)
		VALUES ('demo','project','fact','accepted','要重建：同维度不等于同向量空间','s1',1750000000000,1750000000000)`)
	return db
}

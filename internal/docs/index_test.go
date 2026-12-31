package docs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

func newDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestIndexAndIncremental 索引的三个数字必须对：新增 / 跳过（未变）/ 删除（文件没了）。
//
// "跳过"是增量真的生效的唯一证据 —— 没有它，每次 index 都全量重切，
// 大仓库上就是"索引一次一分钟"，人会直接不用这个功能 —— 功能再好也没人开。
func TestIndexAndIncremental(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("a.md", "# 构建\n\n沙箱里跑构建一律走 tools/sandbox.sh，不要直跑宿主。\n")
	mustWrite("sub/b.go", "package sub\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n")
	mustWrite("node_modules/c.md", "# 不该被索引\n")
	mustWrite("skip.bin", "\x00\x01binary")

	db := newDB(t)
	res, err := Index(db, Opt{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 2 || res.Skipped != 0 || res.Deleted != 0 {
		t.Fatalf("首次索引数字不对：%+v", res)
	}
	if res.Chunks == 0 {
		t.Fatal("应该切出段")
	}

	// 再跑一次：全部跳过
	res, err = Index(db, Opt{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 0 || res.Updated != 0 || res.Skipped != 2 {
		t.Fatalf("第二次应全部跳过：%+v", res)
	}

	// 改一个文件：只有它更新
	mustWrite("a.md", "# 构建\n\n改过了：必须走 sandbox.sh。\n")
	res, err = Index(db, Opt{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 || res.Skipped != 1 {
		t.Fatalf("改一个文件应 1 更新 1 跳过：%+v", res)
	}

	// 删一个文件：索引要清掉它
	if err := os.Remove(filepath.Join(dir, "sub", "b.go")); err != nil {
		t.Fatal(err)
	}
	res, err = Index(db, Opt{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 {
		t.Fatalf("应清掉 1 个已删除文件：%+v", res)
	}
	list, err := db.ListDocs(dir, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Rel != "a.md" {
		t.Fatalf("库里应只剩 a.md：%+v", list)
	}
}

// TestIndexExcludesAndDryRun 排除目录 + dry-run 不写库。
func TestIndexExcludesAndDryRun(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "x.md"), []byte("# 依赖\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.md"), []byte("# 保留\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	res, err := Index(db, Opt{Root: dir, Dry: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 1 {
		t.Fatalf("node_modules 应被排除，只剩 1 个：%+v", res)
	}
	if s, err := db.DocStats(); err != nil {
		t.Fatalf("DocStats: %v", err)
	} else if s.Docs != 0 {
		t.Fatalf("dry-run 不该写库：%+v", s)
	}
}

// TestIndexSkipsWorkflowDraftDir 草稿/归档目录（`.pi` / `.backups`）必须被排除。
//
// 为什么单独立一条：这两个目录里都是"逐字复制了评测集 phrase"的产物（.pi 有 17 条被自己
// 抢答；.backups 是旧版 CHANGELOG 与退役方案）。进了文档层就等于把答案提前写进索引，
// 而 maintain 走的是不带 Excludes 的重索引 —— 排除只能落在 defaultExcludes，漏一个字就静默复发。
func TestIndexSkipsWorkflowDraftDir(t *testing.T) {
	for _, want := range []string{".pi", ".backups", "site"} {
		found := false
		for _, d := range defaultExcludes {
			if d == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("defaultExcludes 里必须有 %s", want)
		}
	}

	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("keep.md", "# 保留\n\n给人查的文档。\n")
	mustWrite(".pi/wf/tasks/t1.md", "# 任务卡\n\n这里会抄评测集的 phrase。\n")
	mustWrite(".pi/wf/tasks/t1.json", "{\"phrase\":\"632 B\"}\n")
	mustWrite(".backups/CHANGELOG-完整.md", "# 旧 CHANGELOG\n\n632 B / 11/18/25\n")
	mustWrite("site/index.html", "<h1>官网</h1><p>632 B · 向量超时 · 环境变量</p>\n")

	db := newDB(t)
	res, err := Index(db, Opt{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 1 {
		t.Fatalf(".pi 应被排除，只剩 1 个文件：%+v", res)
	}
	docs, err := db.ListDocs(dir, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if strings.HasPrefix(d.Rel, ".pi") {
			t.Fatalf(".pi 下的文件不该进文档层：%s", d.Rel)
		}
	}
	// 三个目录都要出现在"跳过的目录"里：只断言 .pi 的话，.backups / site 被漏掉也不会有人发现
	for _, want := range []string{".pi", ".backups", "site"} {
		skipped := false
		for _, p := range res.SkippedDirs {
			if filepath.Base(p) == want {
				skipped = true
			}
		}
		if !skipped {
			t.Fatalf("遍历时应把 %s 当排除目录跳过：%v", want, res.SkippedDirs)
		}
	}
}

// TestSplitKeepsLineNumbers 切段必须保住行号（回调结果里 "a.md:3-4" 这种引用要能跳过去）。
func TestSplitKeepsLineNumbers(t *testing.T) {
	text := "# 标题\n\n第一段正文，讲构建。\n\n# 第二标题\n\n第二段正文，讲测试。\n"
	chunks := Split(text, 40, 100)
	if len(chunks) < 2 {
		t.Fatalf("应切出至少 2 段，得到 %d", len(chunks))
	}
	if chunks[0].LineFrom != 1 {
		t.Fatalf("第一段应从第 1 行开始，得到 %d", chunks[0].LineFrom)
	}
	for i, c := range chunks {
		if c.LineFrom < 1 || c.LineTo < c.LineFrom {
			t.Fatalf("第 %d 段行号非法：%+v", i, c)
		}
		if strings.TrimSpace(c.Text) == "" {
			t.Fatalf("第 %d 段为空", i)
		}
	}
	// 行号覆盖：最后一段的 line_to 应接近文件行数
	if chunks[len(chunks)-1].LineTo < 6 {
		t.Fatalf("最后一段行号太小：%d", chunks[len(chunks)-1].LineTo)
	}
}

// TestSplitRespectsMaxChunks 超大文件要截断（一个 10 万行的日志不该把库撑爆）。
func TestSplitRespectsMaxChunks(t *testing.T) {
	text := strings.Repeat("# 段\n\n正文正文正文。\n\n", 500)
	chunks := Split(text, 40, 10)
	if len(chunks) > 10 {
		t.Fatalf("应被 maxChunks 截断，得到 %d", len(chunks))
	}
}

// TestChineseBigramHits 中文两字查询必须能命中（与 notes/pages 同一个坑）。
func TestChineseBigramHits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rule.md")
	if err := os.WriteFile(path, []byte("# 构建\n\n沙箱里跑构建一律走 sandbox.sh。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	// 直接查 FTS：bigram 列必须写进去
	var n int
	if err := db.R().QueryRow(`SELECT count(*) FROM doc_chunks_fts WHERE doc_chunks_fts MATCH ?`, "构建").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("`构建` 没命中：bigram 预切或 FTS 触发器没接上")
	}
	// 删文档要把段一起删（不能留孤儿段）
	if _, _, err := db.DeleteDocRoot(dir); err != nil {
		t.Fatal(err)
	}
	if s, err := db.DocStats(); err != nil {
		t.Fatalf("DocStats: %v", err)
	} else if s.Docs != 0 || s.Chunks != 0 {
		t.Fatalf("摘树后应清干净：%+v", s)
	}
}

// TestFindKeywordAndPhrase 纯文档检索：短语命中要比逐词覆盖排得前。
//
// 这条守的是 doc find 的核心判据：用户问"这句话在哪份文档里"时，
// 出现查询原文的段必须排在"零散命中几个词"的段前面。
func TestFindKeywordAndPhrase(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "right.md"),
		[]byte("# 权重\n\nnote 权重为什么是 0.4 而不是 0.25：因为要让它能顶上事件命中。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wrong.md"),
		[]byte("# note\n\nnote 这东西还有个 4 的常量，0 也不少。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	hits, err := Find(db, "note 权重为什么是 0.4 而不是 0.25", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("应该有命中")
	}
	if hits[0].Rel != "right.md" {
		t.Fatalf("第一条应是 right.md，得到 %s（分数 %.2f）", hits[0].Rel, hits[0].Score)
	}
	if hits[0].LineFrom < 1 || hits[0].LineTo < hits[0].LineFrom {
		t.Fatalf("行号不对：%+v", hits[0])
	}
}

// TestFindPureDocs 没索引任何文档时返回空（不 panic、不报错）。
func TestFindPureDocs(t *testing.T) {
	db := newDB(t)
	hits, err := Find(db, "任何词", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("空库应无命中：%+v", hits)
	}
}

// TestDomainPackAddsExtensions 域包的 docs.extensions 是**追加**，不是替换。
//
// 为什么必须是追加（docs/通用算法.md §5.3）：换域时如果替换，
// 少索引了 .md/.go 不会报错，只会让文档层静默变空 —— 那是最难查的一类问题。
func TestDomainPackAddsExtensions(t *testing.T) {
	db := newDB(t)
	dir := t.TempDir()
	// 写一个默认白名单里没有、域包才声明的扩展名
	if err := os.WriteFile(filepath.Join(dir, "note.vue"), []byte("# 中文记忆系统\n\n这里是正文内容。"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "readme.md"), []byte("# 标题\n\n正文。"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 默认包：.vue 不进
	res, err := Index(db, Opt{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 1 {
		t.Fatalf("默认包应只收 .md，实际新增 %d 个", res.Added)
	}

	// 域包声明 .vue → 追加进来（.md 仍在）
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "domains"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `apiVersion: 1
name: vuepack
extract:
  markers: [{weight: 1.0, kind: decision, words: [结论]}]
  kinds: [decision]
docs:
  extensions: [.vue]
`
	if err := os.WriteFile(filepath.Join(home, "domains", "vuepack.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.MetaSet("domain", "vuepack"); err != nil {
		t.Fatal(err)
	}
	res, err = Index(db, Opt{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	// 第二轮是增量：.md 没变（Skipped），.vue 是新增
	if res.Added != 1 {
		t.Fatalf("域包追加 .vue 后应新增 1 个文件，实际 %d", res.Added)
	}
	st, err := db.DocStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Docs != 2 {
		t.Fatalf("文档数应为 2（.md + .vue 追加），实际 %d", st.Docs)
	}
	t.Setenv("MNEMO_HOME", "")
}

// TestSplitCarriesHeading 每段带**标题链面包屑**（A1 第 3 项）。
//
// 为什么这条必须对：面包屑是 FTS 里权重最高的一列（heading 2.0 > text 1.0），
// 它错了不是"少一点提示词"，而是把答案的排序整个带偏 —— 而且错得很安静。
func TestSplitCarriesHeading(t *testing.T) {
	text := "# 一级\n\n引子。\n\n## 二级 A\n\nA 的正文。\n\n### 三级 A.1\n\nA.1 的正文。\n\n## 二级 B\n\nB 的正文，这里已经不该带 A 了。\n"
	chunks := Split(text, 40, 100)
	if len(chunks) < 4 {
		t.Fatalf("应切出至少 4 段，得到 %d", len(chunks))
	}
	var got []string
	for _, c := range chunks {
		got = append(got, c.Heading+" | "+strings.SplitN(c.Text, "\n", 2)[0])
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"一级 › 二级 A",          // 二级 A 的第一段就要带完整链
		"一级 › 二级 A › 三级 A.1", // 三级要带三级链
		"一级 › 二级 B",          // 换到 B 之后不能还挂着 A
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺面包屑 %q。实际：\n%s", want, joined)
		}
	}
	for _, c := range chunks {
		if strings.Contains(c.Heading, "二级 B") && strings.Contains(c.Heading, "二级 A") {
			t.Fatalf("二级 B 的段不该还挂着 A：%q", c.Heading)
		}
	}
	// 标题行属于**它自己那一节**（不是上一节的尾巴）
	for _, c := range chunks {
		if strings.Contains(c.Text, "## 二级 B") && !strings.Contains(c.Heading, "二级 B") {
			t.Fatalf("标题行落到了别的段里：%q / %q", c.Heading, c.Text)
		}
	}
}

// TestDocBM25Ordering 长文段不被短行压掉（A1 第 1 项的核心）。
//
// 场景就是 §1.3 量出来的真事：短代码行只命中一个词就已经排第一，而讲全了三件事的长段落排在后面。
// 自算 cos 下这是必然（分母 sqrt(段长) 把长段压死）；bm25 自带长度归一化 + idf 求和，长段能赢。
func TestDocBM25Ordering(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, body string) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 短行：只命中 alpha（重复三次，骗覆盖率）
	mustWrite("short.go", "alpha alpha alpha\n")
	// 长段：三个词都讲到，还有足够长的正文
	var b strings.Builder
	b.WriteString("# 全流程\n\n")
	for i := 0; i < 12; i++ {
		b.WriteString("这一段讲 alpha 与 beta 的关系，也提到 gamma 在发布里的位置。\n")
	}
	mustWrite("long.md", b.String())
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	hits, err := Find(db, "alpha beta gamma", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("应该有命中")
	}
	if hits[0].Rel != "long.md" {
		var got []string
		for _, h := range hits {
			got = append(got, fmt.Sprintf("%s(%.2f)", h.Rel, h.Score))
		}
		t.Fatalf("长段落应排第一（只命中一个词的短行不该压过讲全三件事的段）：%v", got)
	}
}

// TestDocRoleDownweight 测试文件 ×0.6、目录页 ×0.85（A1 第 2 项）。
//
// 三份文件正文一模一样，所以 bm25 相同 —— 排名差异只可能来自角色权重，比值可以精确断言。
func TestDocRoleDownweight(t *testing.T) {
	dir := t.TempDir()
	body := "# 沙箱\n\n构建一律走 tools/sandbox.sh，不要直跑宿主。\n"
	for rel, content := range map[string]string{
		"docs/normal.md":         body,
		"internal/foo/x_test.go": body,
		"docs/links.md":          "# 目录\n\n- [沙箱构建](a.md)\n- [构建脚本](b.md)\n- [宿主直跑](c.md)\n- [排除项](d.md)\n",
	} {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	if w := roleWeight("internal/foo/x_test.go", body); w != 0.6 {
		t.Fatalf("*_test.go 的权重应是 0.6，得到 %.2f", w)
	}
	if w := roleWeight("testdata/a.json", body); w != 0.6 {
		t.Fatalf("testdata/ 的权重应是 0.6，得到 %.2f", w)
	}
	if w := roleWeight("docs/links.md", "# 目录\n\n- [一](a.md)\n- [二](b.md)\n- [三](c.md)\n"); w != 0.85 {
		t.Fatalf("链接目录页的权重应是 0.85，得到 %.2f", w)
	}
	if w := roleWeight("README.md", body); w != 1.0 {
		t.Fatalf("有正文的 README 不该被降权（按文件名降权会压掉真答案），得到 %.2f", w)
	}
	hits, err := Find(db, "沙箱 构建", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) < 2 || hits[0].Rel != "docs/normal.md" {
		var got []string
		for _, h := range hits {
			got = append(got, fmt.Sprintf("%s(%.3f)", h.Rel, h.Score))
		}
		t.Fatalf("正常文档应排第一（测试文件与目录页降权后）：%v", got)
	}
	// 目录页与正文一样的词，但它是一堆链接 → 分数应低于正常文档
	var normal, links, test float64 = -1, -1, -1
	for _, h := range hits {
		switch h.Rel {
		case "docs/normal.md":
			normal = h.Score
		case "docs/links.md":
			links = h.Score
		case "internal/foo/x_test.go":
			test = h.Score
		}
	}
	if normal > 0 && links > 0 && !(links < normal) {
		t.Fatalf("目录页分数 %.3f 应低于正文 %.3f", links, normal)
	}
	if normal > 0 && test > 0 && !(test < normal) {
		t.Fatalf("测试文件分数 %.3f 应低于正文 %.3f", test, normal)
	}
}

// TestDocCosGateLowIsSuperset 降闸只许放宽、不许换人：0.05 的候选集必须包含 0.12 的。
//
// 为什么要这条：A1 把入闸从 0.12 降到 0.05，如果新口径同时改了候选生成，
// "候选覆盖率 4/8 → 7/8"就可能只是换了一批候选，而不是把答案捞了回来。
func TestDocCosGateLowIsSuperset(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, body string) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 铺一批"只沾一个词"的长段：它们的 cos 会落在 0.05~0.12 之间，正是这次降闸要救的那批
	for i := 0; i < 8; i++ {
		var b strings.Builder
		b.WriteString("# 杂项 " + string(rune('a'+i)) + "\n\n")
		for j := 0; j < 10; j++ {
			b.WriteString("这里讲的是别的事情，只有沙箱这一个词沾边，其余全是填充文字。\n")
		}
		mustWrite(fmt.Sprintf("noise%d.md", i), b.String())
	}
	mustWrite("target.md", "# 沙箱构建\n\n沙箱里跑构建一律走 tools/sandbox.sh。\n")
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	q := "沙箱 构建 脚本"
	wide, err := findWithGate(db, q, 20, 0.05)
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := findWithGate(db, q, 20, 0.12)
	if err != nil {
		t.Fatal(err)
	}
	if len(narrow) == 0 {
		t.Fatal("0.12 的候选不该是空的 —— 这条用例需要两边都有东西才能比")
	}
	in := map[string]bool{}
	for _, h := range wide {
		in[fmt.Sprintf("%s:%d", h.Rel, h.LineFrom)] = true
	}
	for _, h := range narrow {
		if !in[fmt.Sprintf("%s:%d", h.Rel, h.LineFrom)] {
			t.Fatalf("0.05 的候选集里丢了 0.12 有的 %s:%d（降闸应该只放宽，不该换人）", h.Rel, h.LineFrom)
		}
	}
	if len(wide) <= len(narrow) {
		t.Fatalf("0.05 的候选数应多于 0.12（%d vs %d）—— 否则这条用例没测到东西", len(wide), len(narrow))
	}
}

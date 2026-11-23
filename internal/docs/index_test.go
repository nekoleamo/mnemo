package docs

import (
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
	list, _ := db.ListDocs(dir, 10)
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
	if s, _ := db.DocStats(); s.Docs != 0 {
		t.Fatalf("dry-run 不该写库：%+v", s)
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
	if s, _ := db.DocStats(); s.Docs != 0 || s.Chunks != 0 {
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

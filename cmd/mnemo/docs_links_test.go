package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// linkRe 抓 markdown 里的相对链接：`[文字](路径)`，路径部分不含空白与右括号。
var linkRe = regexp.MustCompile(`\[[^\]]*\]\(([^)\s]+)\)`)

// TestDocsLinksResolve 文档里指向本仓库文件的链接必须真实存在。
//
// 为什么守着这条（2026-11-28 清出来的一批）：README 里指向 `docs/bench-tuning.md` 的引用有 6 处，
// 而那份文件**是作者本地的**、不在公开仓 —— 在 GitHub 上每一条都是 404，用户点两次就不信文档了。
// 同类问题还有 docs/README 里列的 `bench-*.md`、`M0-验收记录.md`：文件早删了，表格还留着。
//
// 只查"指向仓库内的文件"这一类；外链（http/https/mailto）、页内锚点（#xxx）、命令示例不算。
func TestDocsLinksResolve(t *testing.T) {
	root := filepath.Join("..", "..")
	docs := []string{"README.md", "README.en.md", "CONTRIBUTING.md", "SECURITY.md"}
	// `docs/*.md` 与 `docs/en/*.md` 都要扫：英文门面（2026-12-09 起）同样会链回中文深挖文档，
	// 而它恰恰是最容易在重构中文页时被漏掉的一侧 —— 漏了就是英文读者点进 404。
	md, err := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	en, err := filepath.Glob(filepath.Join(root, "docs", "en", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range append(md, en...) {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, rel)
	}

	var missing []string
	for _, rel := range docs {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("读 %s: %v", rel, err)
		}
		for _, m := range linkRe.FindAllStringSubmatch(string(raw), -1) {
			target := m[1]
			if strings.HasPrefix(target, "#") || strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			// 去掉页内锚点与 URL 编码（文档里没有带 ?/# 的文件名）
			if i := strings.IndexAny(target, "#?"); i >= 0 {
				target = target[:i]
			}
			if target == "" {
				continue
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(rel), target)
			}
			if _, err := os.Stat(filepath.Join(root, target)); err != nil {
				missing = append(missing, rel+" → "+m[1])
			}
		}
	}
	if len(missing) > 0 {
		t.Fatalf("文档里有 %d 条死链（指向仓库内不存在的文件）：\n  %s", len(missing), strings.Join(missing, "\n  "))
	}
	// 扫到了才算扫过：只查中文页时这条测试同样"全绿"，而英文页的死链一条都看不见。
	scannedEn := 0
	for _, rel := range docs {
		if rel == "README.en.md" || strings.HasPrefix(rel, "docs/en/") {
			scannedEn++
		}
	}
	if scannedEn < 4 {
		t.Fatalf("英文页没被扫到（实际 %d 个，应有 README.en.md + docs/en 三篇）：%v", scannedEn, docs)
	}
}

// TestNoPrivateDocRefs 文档不许把作者本地记录当成路径来指（`docs/bench-tuning.md`）。
//
// 它可以在正文里被"提到"（"作者的本地实测记录不在公开仓"），但不能写成 markdown 链接 ——
// 那在渲染后就变成可点的 404。代码注释里的引用不受此限（那是给读源码的人看的）。
func TestNoPrivateDocRefs(t *testing.T) {
	root := filepath.Join("..", "..")
	docs := []string{"README.md"}
	md, _ := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	for _, p := range md {
		if rel, err := filepath.Rel(root, p); err == nil {
			docs = append(docs, rel)
		}
	}
	for _, rel := range docs {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("读 %s: %v", rel, err)
		}
		for _, m := range linkRe.FindAllStringSubmatch(string(raw), -1) {
			if strings.Contains(m[1], "bench-tuning") {
				t.Fatalf("%s 里有指向私有实测记录的链接：%s（改成纯文字提一句，或指向 docs/方法-评测与调参.md）", rel, m[1])
			}
		}
	}
}

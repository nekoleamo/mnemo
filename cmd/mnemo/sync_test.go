package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestSyncRoundTrip 导出→导入的完整闭环：笔记/页搬过去，重复导入幂等。
//
// 这条守的是"同步不该改数据"：第二次导入必须什么都不改（新增 0、更新 0）。
// 跨机器同步最常见的坏味道就是"每同步一次就多一份笔记"，所以幂等是硬要求。
func TestSyncRoundTrip(t *testing.T) {
	srcPath, _ := fixtureDB(t)
	src, err := store.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.AddNote(store.Note{Project: "demo", Kind: "decision", Text: "沙箱里跑构建一律走 sandbox.sh"}); err != nil {
		t.Fatal(err)
	}
	pageID, err := src.AddPage(store.Page{
		Project: "demo", Question: "构建失败了怎么查", ContentMD: "先看 exit code，再看 stderr 首行",
		Keywords: "构建 失败", Sessions: []string{"s-not-here"}, Source: "manual", Pinned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	src.Close()

	dir := t.TempDir()
	exp := filepath.Join(dir, "sync.jsonl")
	if out, err := runCLI(t, "sync", "export", "--db", srcPath, "-o", exp); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	st, err := os.Stat(exp)
	if err != nil || st.Size() == 0 {
		t.Fatalf("导出文件为空：%v", err)
	}

	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", exp)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记：新增 1") {
		t.Fatalf("笔记应新增 1 条：\n%s", out)
	}
	if !strings.Contains(out, "页：新增 1") {
		t.Fatalf("页应新增 1 条：\n%s", out)
	}

	// 目标库能查到，且 pinned 不被对端"钉"过来（别人的 pinned 不该管住我的库）
	dst, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := dst.ListNotes("demo", "", "", 10)
	if err != nil || len(notes) != 1 {
		t.Fatalf("目标库笔记数不对：%v %v", notes, err)
	}
	pages, err := dst.ListPages("demo", 10)
	if err != nil || len(pages) != 1 {
		t.Fatalf("目标库页数不对：%v %v", pages, err)
	}
	p := &pages[0]
	if p.Question != "构建失败了怎么查" {
		t.Fatalf("页的问题没搬过来：%q", p.Question)
	}
	if p.Pinned {
		t.Fatal("对端 pinned 的页导入后不该在本机也是 pinned")
	}
	if len(p.Sessions) != 1 || p.Sessions[0] != "s-not-here" {
		t.Fatalf("页的成员会话应一起搬过来：%v", p.Sessions)
	}
	dst.Close()

	// 第二次导入：必须一条都不新增（幂等）
	out, err = runCLI(t, "sync", "import", "--db", dstPath, "-i", exp)
	if err != nil {
		t.Fatalf("第二次 import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记：新增 0") || !strings.Contains(out, "页：新增 0") {
		t.Fatalf("重复导入必须幂等：\n%s", out)
	}
	_ = pageID
}

// TestSyncImportDryRun --dry 只统计不落盘。
func TestSyncImportDryRun(t *testing.T) {
	srcPath, _ := fixtureDB(t)
	src, err := store.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.AddNote(store.Note{Project: "demo", Kind: "fact", Text: "dry-run 不该写库"}); err != nil {
		t.Fatal(err)
	}
	src.Close()
	dir := t.TempDir()
	exp := filepath.Join(dir, "s.jsonl")
	if out, err := runCLI(t, "sync", "export", "--db", srcPath, "-o", exp); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	dstPath := filepath.Join(dir, "dst.db")
	if out, err := runCLI(t, "init", "--db", dstPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	out, err := runCLI(t, "sync", "import", "--db", dstPath, "-i", exp, "--dry")
	if err != nil {
		t.Fatalf("dry import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "dry-run") || !strings.Contains(out, "笔记：新增 1") {
		t.Fatalf("dry-run 输出不对：\n%s", out)
	}
	dst, err := store.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if notes, _ := dst.ListNotes("", "", "", 10); len(notes) != 0 {
		t.Fatalf("dry-run 不该写库，实际有 %d 条", len(notes))
	}
}

// TestSyncRejectsUnknownKind 认识不了的行必须报错，不能静默跳过（静默跳过多半意味着格式变了）。
func TestSyncRejectsUnknownKind(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "d.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	bad := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(bad, []byte(`{"kind":"event","v":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := runCLI(t, "sync", "import", "--db", dbPath, "-i", bad)
	if err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("未知 kind 应报错，得到：%v", err)
	}
}

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// repoFixture 建一个临时 git 仓库（只有 .git 目录 —— RepoRoot 认的就是它）。
func repoFixture(t *testing.T) (root, dbPath string) {
	t.Helper()
	root = t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(t.TempDir(), "db", "mnemo.db")
	t.Chdir(root)
	return root, dbPath
}

// TestNoteAddRepoScope `--scope repo` 必须同时写库与仓库文件，并把 project 归到仓库根。
func TestNoteAddRepoScope(t *testing.T) {
	root, dbPath := repoFixture(t)

	out, err := runCLI(t, "note", "add", "--scope", "repo", "--kind", "decision", "--db", dbPath, "--", "发布前必须跑评测集")
	if err != nil {
		t.Fatalf("note add --scope repo: %v\n%s", err, out)
	}
	if !strings.Contains(out, "仓库记忆") {
		t.Fatalf("应提示写进了仓库记忆：\n%s", out)
	}

	// 库：project = 仓库根，scope = repo
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	notes, err := db.ListNotes("", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].Scope != "repo" || notes[0].Project != root {
		t.Fatalf("库里的笔记不对（scope/project）：%+v", notes)
	}

	// 文件：一条，且 .gitattributes 有 union 属性
	fileNotes, err := store.ReadRepoNotes(store.RepoMemoryPath(root))
	if err != nil || len(fileNotes) != 1 {
		t.Fatalf("仓库文件应有一条: %v %v", fileNotes, err)
	}
	if fileNotes[0].Text != "发布前必须跑评测集" || fileNotes[0].Kind != "decision" {
		t.Fatalf("仓库文件内容不对: %+v", fileNotes[0])
	}
	attr, err := os.ReadFile(filepath.Join(root, ".gitattributes"))
	if err != nil || !strings.Contains(string(attr), ".mnemo/memory.jsonl merge=union") {
		t.Fatalf(".gitattributes 应有 union 属性: %v %s", err, attr)
	}

	// 同一条再写一次：库不去重（笔记是显式行为），但文件不重复写
	if out, err = runCLI(t, "note", "add", "--scope", "repo", "--db", dbPath, "--", "发布前必须跑评测集"); err != nil {
		t.Fatalf("二次写入: %v\n%s", err, out)
	}
	if fileNotes, err = store.ReadRepoNotes(store.RepoMemoryPath(root)); err != nil {
		t.Fatalf("读仓库文件: %v", err)
	} else if len(fileNotes) != 1 {
		t.Fatalf("仓库文件应去重，实际 %d 条", len(fileNotes))
	}
}

// TestNoteRepoStatusAndImport status 报差异，import 只增、按正文去重。
func TestNoteRepoStatusAndImport(t *testing.T) {
	root, dbPath := repoFixture(t)
	path := store.RepoMemoryPath(root)
	for _, n := range []store.RepoNote{
		{Kind: "decision", Text: "结论 A"},
		{Kind: "gotcha", Text: "坑 B"},
	} {
		if _, err := store.AppendRepoNote(path, n); err != nil {
			t.Fatal(err)
		}
	}

	out, err := runCLI(t, "note", "repo", "status", "--db", dbPath)
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if !strings.Contains(out, "待导入：2 条") {
		t.Fatalf("应报 2 条待导入：\n%s", out)
	}

	// dry：不写库
	if out, err = runCLI(t, "note", "repo", "import", "--dry", "--db", dbPath); err != nil {
		t.Fatalf("import --dry: %v", err)
	}
	if !strings.Contains(out, "会导入 2 条") {
		t.Fatalf("dry 应报 2 条：\n%s", out)
	}

	if out, err = runCLI(t, "note", "repo", "import", "--db", dbPath); err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "导入 2 条") {
		t.Fatalf("应导入 2 条：\n%s", out)
	}

	// 再导入：0 条（幂等）
	if out, err = runCLI(t, "note", "repo", "import", "--db", dbPath); err != nil {
		t.Fatalf("二次 import: %v", err)
	}
	if !strings.Contains(out, "导入 0 条") {
		t.Fatalf("二次导入应为 0：\n%s", out)
	}

	// 导入的 scope/project 要对
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	notes, err := db.ListNotes("", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Fatalf("库里应有 2 条，实际 %d", len(notes))
	}
	for _, n := range notes {
		if n.Scope != "repo" || n.Project != root {
			t.Fatalf("导入的笔记 scope/project 不对: %+v", n)
		}
	}
}

// TestNoteRepoOutsideGit 不在仓库里时要报错，而不是写到一个"看起来能用"的文件。
func TestNoteRepoOutsideGit(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	dbPath := filepath.Join(t.TempDir(), "mnemo.db")

	if _, err := runCLI(t, "note", "repo", "status", "--db", dbPath); err == nil {
		t.Fatal("不在仓库里应报错")
	}
	if _, err := runCLI(t, "note", "add", "--scope", "repo", "--db", dbPath, "--", "x"); err == nil {
		t.Fatal("--scope repo 在非仓库里应报错")
	}
	if _, err := os.Stat(filepath.Join(dir, store.RepoDirName)); err == nil {
		t.Fatal("报错时不该留下目录")
	}
}

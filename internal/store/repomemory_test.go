package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRepoRootAndMemoryPath 仓库根靠 .git 认（不是 go.mod），文件路径在 <repo>/.mnemo/memory.jsonl。
func TestRepoRootAndMemoryPath(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := RepoRoot(deep); got != root {
		t.Fatalf("RepoRoot(%s) = %q, 期望 %q", deep, got, root)
	}
	if got := RepoMemoryPath(root); got != filepath.Join(root, ".mnemo", "memory.jsonl") {
		t.Fatalf("记忆文件路径 = %q", got)
	}
	// 不在仓库里：空串（调用方据此报错，而不是写到 home 根目录）
	plain := t.TempDir()
	if got := RepoRoot(plain); got != "" {
		t.Fatalf("非仓库应返回空串，实际 %q", got)
	}
	if RepoMemoryPath("") != "" {
		t.Fatal("空仓库根应返回空路径")
	}
}

// TestRepoNotesRoundTrip 写回必须**按 hash 排序 + 去重**：
// 两个分支各自追加后 merge=union 合并，只有排序稳定才不会制造交错 diff。
func TestRepoNotesRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".mnemo", "memory.jsonl")
	if notes, err := ReadRepoNotes(path); err != nil || len(notes) != 0 {
		t.Fatalf("文件不存在应返回空: %v %v", notes, err)
	}
	for _, n := range []RepoNote{
		{Kind: "decision", Text: "第三个结论", Tags: []string{"a"}},
		{Kind: "gotcha", Text: "第一个坑"},
		{Kind: "convention", Text: "第二个约定"},
	} {
		if added, err := AppendRepoNote(path, n); err != nil || !added {
			t.Fatalf("追加 %q: added=%v err=%v", n.Text, added, err)
		}
	}
	// 重复追加：不写
	if added, err := AppendRepoNote(path, RepoNote{Kind: "gotcha", Text: "第一个坑"}); err != nil || added {
		t.Fatalf("重复正文不该再写: added=%v err=%v", added, err)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 3 {
		t.Fatalf("应有 3 行，实际 %d:\n%s", len(lines), body)
	}
	hashes := make([]string, 0, 3)
	for _, l := range lines {
		n, err := parseRepoNote(l)
		if err != nil {
			t.Fatalf("行不是合法 JSON: %v\n%s", err, l)
		}
		hashes = append(hashes, n.Hash)
	}
	for i := 1; i < len(hashes); i++ {
		if hashes[i-1] > hashes[i] {
			t.Fatalf("写回必须按 hash 排序：%v", hashes)
		}
	}

	// 读回：坏行跳过（人可能手改过），合法行不受影响
	if err := os.WriteFile(path, append(body, []byte("这不是 JSON\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if notes, err := ReadRepoNotes(path); err != nil || len(notes) != 3 {
		t.Fatalf("坏行应被跳过: %d %v", len(notes), err)
	}
}

// TestEnsureUnionAttr 只加一次，且不破坏已有内容。
func TestEnsureUnionAttr(t *testing.T) {
	root := t.TempDir()
	changed, err := EnsureUnionAttr(root)
	if err != nil || !changed {
		t.Fatalf("首次应写入: %v %v", changed, err)
	}
	if changed, err = EnsureUnionAttr(root); err != nil || changed {
		t.Fatalf("已存在时不该重复写: %v %v", changed, err)
	}
	body, err := os.ReadFile(filepath.Join(root, ".gitattributes"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(body), "merge=union") != 1 {
		t.Fatalf("应只有一行 union 属性:\n%s", body)
	}
	// 已有内容且末尾没换行：要补一个换行再追加（否则两行粘一起）
	if err := os.WriteFile(filepath.Join(root, ".gitattributes"), []byte("*.png binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureUnionAttr(root); err != nil {
		t.Fatal(err)
	}
	body, _ = os.ReadFile(filepath.Join(root, ".gitattributes"))
	if !strings.Contains(string(body), "*.png binary\n.mnemo/memory.jsonl merge=union") {
		t.Fatalf("追加时应补换行:\n%s", body)
	}
}

// parseRepoNote 测试用的宽松解析（不导出 —— 生产路径走 ReadRepoNotes）。
func parseRepoNote(line string) (RepoNote, error) {
	var n RepoNote
	if err := json.Unmarshal([]byte(line), &n); err != nil {
		return n, err
	}
	return n, nil
}

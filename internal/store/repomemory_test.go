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

// TestRepoNoteScrub 仓库记忆里的痕迹必须能被体检出来、且被换成占位符。
//
// 为什么要有这条：`.mnemo/memory.jsonl` **随仓库提交**，而 2026-12-06 实测里面有 2 个真会话 id；
// 转公开预检因为白名单漏了 `.jsonl` 根本没看到它们。产品侧只能在写入/体检时把这类形态拦下来。
func TestRepoNoteScrub(t *testing.T) {
	dirty := "会话 01abcdef 与 01adead0 记下了；原话存在 /Users/someone/x.py 里"
	got, kinds := ScrubRepoText(dirty, nil)
	if strings.Contains(got, "01abcdef") || strings.Contains(got, "01adead0") {
		t.Fatalf("会话 id 没被清掉: %s", got)
	}
	if strings.Contains(got, "someone") {
		t.Fatalf("家目录用户名没被清掉: %s", got)
	}
	if !strings.Contains(got, "/x.py") {
		t.Fatalf("路径尾巴要保留语义: %s", got)
	}
	if len(kinds) != 2 { // 会话 id + 家目录
		t.Fatalf("应报两类痕迹，得到 %v", kinds)
	}

	// 白名单假值不动（夹具族 01a000xx），否则单测自己一跑就把夹具改了
	safe := "夹具会话 01a00005 与 01a000bd"
	if out, kinds := ScrubRepoText(safe, nil); out != safe || len(kinds) != 0 {
		t.Fatalf("假值被改/被报：%q %v", out, kinds)
	}

	// 自定义替换：个人约定不进产品，靠 --replace 兜
	if out, _ := ScrubRepoText("见 ~/私人目录/a.md", [][2]string{{"~/私人目录/", "<计划目录>/"}}); out != "见 <计划目录>/a.md" {
		t.Fatalf("自定义替换没生效: %q", out)
	}

	// 体检与替换必须一致：能报出来的必须能被换掉
	h := RepoNoteHygiene(dirty)
	if h["会话 id"] != 2 || h["家目录"] != 1 {
		t.Fatalf("体检计数不对: %v", h)
	}
	if len(RepoNoteHygiene(safe)) != 0 {
		t.Fatalf("干净的正文不该报: %v", RepoNoteHygiene(safe))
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

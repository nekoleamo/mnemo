package sources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSessionParentID 父会话 id 的两种形态，以及"抠不出来就别猜"。
//
// pi 的 `parentSession` 是**父会话文件的绝对路径**（subagent 会话就是这么写的），
// 所以取值之后要用 filename_id 的正则从 basename 里抠 uuid。抠不出来宁可留空 ——
// 一个错的父边会把"沿链证据"接到别的主题上，比没有边更糟。
func TestSessionParentID(t *testing.T) {
	spec, ok := Get("pi")
	if !ok {
		t.Fatal("内置 pi 源没加载")
	}
	root := map[string]any{
		"parentSession": "/srv/agent/wf/sessions/2026-12-05T02-09-43-496Z_01a00006-0000-7000-8000-000000000001/e86e883d/run-0/session.jsonl",
	}
	got := parentIDOf(root, spec)
	if got != "01a00006-0000-7000-8000-000000000001" {
		t.Fatalf("应从父会话文件路径里抠出 uuid，拿到 %q", got)
	}

	// 直接写 id（别的 harness 的常见形态）
	if got := parentIDOf(map[string]any{"parentSession": "01a00006-0000-7000-8000-000000000001"}, spec); got != "01a00006-0000-7000-8000-000000000001" {
		t.Fatalf("id 形态应原样使用，拿到 %q", got)
	}
	// 是路径但比不上正则 → 空（不猜）
	if got := parentIDOf(map[string]any{"parentSession": "/srv/agent/wf/plain-name.jsonl"}, spec); got != "" {
		t.Fatalf("抠不出 uuid 时应该留空，拿到 %q", got)
	}
	// 没有这个字段
	if got := parentIDOf(map[string]any{}, spec); got != "" {
		t.Fatalf("没有父边时应该留空，拿到 %q", got)
	}
}

// TestIndexWritesParentID 端到端：带 parentSession 的语料落库后 sessions.parent_id 有值，
// 且子会话的 project 继承父会话（子会话 cwd 是临时目录时尤其重要）。
func TestIndexWritesParentID(t *testing.T) {
	dir := t.TempDir()
	// 父会话 + 子会话放在同一棵目录树里（索引顺序由 WalkDir 决定，两种顺序都要对）
	parentPath := filepath.Join(dir, "2026-12-05T02-09-43-496Z_01a00006-0000-7000-8000-000000000001.jsonl")
	childPath := filepath.Join(dir, "e86e883d", "run-0", "session.jsonl")
	for _, p := range []string{parentPath, childPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	parentBody := `{"type":"session","version":3,"id":"01a00006-0000-7000-8000-000000000001","timestamp":"2026-12-05T02:09:43.000Z","cwd":"/repo/mnemo"}
{"type":"message","message":{"role":"user","timestamp":"2026-12-05T02:09:44.000Z","content":"父会话：这一轮规划阶段定的验收条件"}}
`
	childBody := `{"type":"session","version":3,"id":"01a00009-0000-7000-8000-000000000002","timestamp":"2026-12-05T02:12:37.499Z","cwd":"/tmp/wf-run-3","parentSession":"` + parentPath + `"}
{"type":"message","message":{"role":"user","timestamp":"2026-12-05T02:12:38.000Z","content":"子会话里问一句"}}
`
	if err := os.WriteFile(parentPath, []byte(parentBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(childPath, []byte(childBody), 0o644); err != nil {
		t.Fatal(err)
	}
	db, _ := indexSpec(t, "pi", dir)
	rows, err := db.R().Query(`SELECT id, project, parent_id FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]struct{ proj, parent string }{}
	for rows.Next() {
		var id, proj, parent string
		if err := rows.Scan(&id, &proj, &parent); err != nil {
			t.Fatal(err)
		}
		got[id] = struct{ proj, parent string }{proj, parent}
	}
	child := got["01a00009-0000-7000-8000-000000000002"]
	if child.parent != "01a00006-0000-7000-8000-000000000001" {
		t.Fatalf("子会话的 parent_id 不对：%+v", child)
	}
	parent := got["01a00006-0000-7000-8000-000000000001"]
	if parent.parent != "" {
		t.Fatalf("父会话不该有父边：%+v", parent)
	}
	if !strings.Contains(child.proj, "mnemo") {
		t.Fatalf("子会话的 project 应继承父会话（临时目录 cwd 不该自成项目）：%q", child.proj)
	}
	if child.proj != parent.proj {
		t.Fatalf("父子 project 应一致：父 %q 子 %q", parent.proj, child.proj)
	}
}

// TestExcludeDirs 排除目录整枝跳过（subagent-artifacts 是 JSON 转储，不是会话）。
//
// 2026-12-06 实测：不排除时 wf 源多收 251 个"会话"——它们没有 cwd，project 落成
// `subagent-artifacts`，既稀释覆盖率也让 `--project` 过滤多出一个假项目。
func TestExcludeDirs(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "2026-12-05T02-09-43-496Z_01a00006-0000-7000-8000-000000000001.jsonl")
	junk := filepath.Join(dir, "subagent-artifacts", "abc_wf-review_input.jsonl")
	for _, p := range []string{keep, junk} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"type":"session","id":"x"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spec, ok := Get("pi")
	if !ok {
		t.Fatal("缺 pi 源")
	}
	// pi 内置不带 exclude → 两个都收
	if files, err := (Adapter{Spec: spec, Root: dir}).ListFiles(); err != nil || len(files) != 2 {
		t.Fatalf("没有 exclude 时应收 2 个（拿到 %d，err=%v）", len(files), err)
	}
	spec.Exclude = []string{"subagent-artifacts"}
	files, err := (Adapter{Spec: spec, Root: dir}).ListFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != keep {
		t.Fatalf("exclude 后应只剩 1 个：%v", files)
	}
}

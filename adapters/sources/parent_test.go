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
	// 路径里有两个 uuid（目录名 + 文件名）：父会话在**文件名**里，不能被前面的 uuid 抢走
	// （2026-12-08 审查 medium：filename_id 的 `$` 锚定配上带 .jsonl 的 basename 恒不命中，
	//  全靠 uuidAnywhere 取第一个 uuid，这种路径就会静默绑到别的会话上）。
	twoUUID := "/srv/agent/sessions/01a00006-0000-7000-8000-0000000000aa/2026-12-05T02-09-43-496Z_01a00006-0000-7000-8000-000000000001.jsonl"
	if got := parentIDOf(map[string]any{"parentSession": twoUUID}, spec); got != "01a00006-0000-7000-8000-000000000001" {
		t.Fatalf("文件名里的 uuid 应优先，拿到 %q", got)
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
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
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
	// pi 内置带 exclude：subagent-artifacts 是 subagent 的中间转储（无会话头、turn_count=0），
	// 收进来就是一堆假会话（2026-12-07 审查：以前内置源漏了这一项，库里落了 6~11 条）。
	if files, err := (Adapter{Spec: spec, Root: dir}).ListFiles(); err != nil || len(files) != 1 {
		t.Fatalf("内置 pi 应已排除 subagent-artifacts（应只收 1 个，拿到 %d，err=%v）", len(files), err)
	}
	// 写成 `subagent-artifacts/`（尾斜杠）不应静默失效：validate 归一化后仍能匹配
	spec.Exclude = []string{"subagent-artifacts/"}
	if err := spec.validate(); err != nil {
		t.Fatalf("尾斜杠应被归一化而不是报错：%v", err)
	}
	if files, err := (Adapter{Spec: spec, Root: dir}).ListFiles(); err != nil || len(files) != 1 {
		t.Fatalf("尾斜杠写法的 exclude 应生效（应只收 1 个，拿到 %d，err=%v）", len(files), err)
	}
	// 带路径分隔符的条目直接拒：那种写法永远比不上目录名
	spec.Exclude = []string{"a/b"}
	if err := spec.validate(); err == nil {
		t.Fatal("exclude 带路径分隔符应报错")
	}
	// 显式置空 exclude 时才两个都收（守“排除是声明的一部分，不是隐式行为”）
	spec.Exclude = nil
	files, err := (Adapter{Spec: spec, Root: dir}).ListFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0] == files[1] {
		t.Fatalf("没有 exclude 时应收 2 个：%v", files)
	}
}

// TestRefreshHeadersBackfillsParentID 存量文件补父边（2026-12-07 审查 high）。
//
// 场景就是真机：schema v22 之前入库的文件 offset==size，Index 永远走不到 readHeader，
// 于是 parent_id 一直是空；只有显式重读头行才补得回来。这里先按"老库"把 parent_id 抹掉，
// 再跑 RefreshHeaders，断言补回、且没有父边的文件不会凭空多出会话行。
func TestRefreshHeadersBackfillsParentID(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "2026-12-05T02-09-43-496Z_01a00006-0000-7000-8000-000000000001.jsonl")
	childPath := filepath.Join(dir, "e86e883d", "run-0", "session.jsonl")
	for _, p := range []string{parentPath, childPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	parentBody := `{"type":"session","version":3,"id":"01a00006-0000-7000-8000-000000000001","timestamp":"2026-12-05T02:09:43.000Z","cwd":"/repo/mnemo"}
{"type":"message","message":{"role":"user","timestamp":"2026-12-05T02:09:44.000Z","content":"父会话"}}
`
	childBody := `{"type":"session","version":3,"id":"01a00009-0000-7000-8000-000000000002","timestamp":"2026-12-05T02:12:37.499Z","cwd":"/tmp/wf-run-3","parentSession":"` + parentPath + `"}
{"type":"message","message":{"role":"user","timestamp":"2026-12-05T02:12:38.000Z","content":"子会话"}}
`
	if err := os.WriteFile(parentPath, []byte(parentBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(childPath, []byte(childBody), 0o644); err != nil {
		t.Fatal(err)
	}
	db, _ := indexSpec(t, "pi", dir)

	// 模拟"v22 之前入库"：把父边抹掉，同时记录此刻会话数
	if _, err := db.W().Exec(`UPDATE sessions SET parent_id=''`); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&before); err != nil {
		t.Fatal(err)
	}

	spec, ok := Get("pi")
	if !ok {
		t.Fatal("缺 pi 源")
	}
	hs, err := (Adapter{Spec: spec, Root: dir}).RefreshHeaders(db)
	if err != nil {
		t.Fatal(err)
	}
	if hs.WithParent != 1 {
		t.Fatalf("应重读出 1 条带父边的文件（拿到 %d）", hs.WithParent)
	}
	var parent string
	if err := db.R().QueryRow(`SELECT parent_id FROM sessions WHERE id='01a00009-0000-7000-8000-000000000002'`).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if parent != "01a00006-0000-7000-8000-000000000001" {
		t.Fatalf("父边没补回来（拿到 %q）", parent)
	}
	var after int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("重读头行不该凭空造会话：%d → %d", before, after)
	}
	// 幂等：再跑一遍还是 1 条
	if hs2, err := (Adapter{Spec: spec, Root: dir}).RefreshHeaders(db); err != nil || hs2.WithParent != 1 {
		t.Fatalf("应幂等：%+v err=%v", hs2, err)
	}
}

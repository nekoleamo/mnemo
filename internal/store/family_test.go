package store

import "testing"

// TestSessionFamilyOf 父子边的一跳邻居：子 → 父 + 兄弟；父 → 全部子；孤立会话 → 空。
//
// 为什么要单测（2026-12-07）：召回侧的家族通道完全依赖这个查询的结果形状 ——
// 少一个方向（只补父不补兄弟）就漏掉半族，而漏掉的那半恰好是"各路审查结论"分散的地方。
func TestSessionFamilyOf(t *testing.T) {
	db := openTest(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at)
		VALUES ('p','pi','pi','/p',1)`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c1", "c2"} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, parent_id)
			VALUES (?, 'pi','pi','/p',2, 'p')`, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at)
		VALUES ('solo','pi','pi','/p',3)`); err != nil {
		t.Fatal(err)
	}

	got, err := db.SessionFamilyOf([]string{"c1", "solo"})
	if err != nil {
		t.Fatal(err)
	}
	fam := got["c1"]
	if len(fam) != 2 {
		t.Fatalf("子会话的家族应是父 + 兄弟两条：%v", fam)
	}
	seen := map[string]bool{}
	for _, id := range fam {
		seen[id] = true
	}
	if !seen["p"] || !seen["c2"] {
		t.Fatalf("缺父或兄弟：%v", fam)
	}
	if seen["c1"] {
		t.Fatalf("家族成员里不该包含入参自己：%v", fam)
	}
	if _, ok := got["solo"]; ok {
		t.Fatalf("孤立会话没有家族，不该给一条空/自指的边：%v", got["solo"])
	}

	// 从父会话出发应是全部子会话
	got, err = db.SessionFamilyOf([]string{"p"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got["p"]) != 2 {
		t.Fatalf("父会话的家族应是两条子会话：%v", got["p"])
	}
}

// TestInheritProjectKeepsChildWhenParentEmpty 父会话没有 project 时不许把子会话的抹空。
//
// 为什么钉（2026-12-08 审查 B2）：`inheritProject` 有两条 UPDATE —— 子继承父（有 NULLIF 保护）
// 和父推给子（没有）。`index --reread-headers` 会对每个带父边的文件各跑一次，父会话是老会话、
// 头里没 cwd 时 project 为空，第二条就把子会话真实的 project 抹成空串，而且**看不见**。
func TestInheritProjectKeepsChildWhenParentEmpty(t *testing.T) {
	db := openTest(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	// 父：没有 project（老会话头里没 cwd）
	if err := db.UpsertSession(SessionRow{ID: "p", SourceID: "pi", Harness: "pi", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	// 子：有条真实 project
	if err := db.UpsertSession(SessionRow{ID: "c", SourceID: "pi", Harness: "pi", StartedAt: 2, Project: "mnemo", ParentID: "p"}); err != nil {
		t.Fatal(err)
	}
	var proj string
	if err := db.R().QueryRow(`SELECT COALESCE(project,'') FROM sessions WHERE id='c'`).Scan(&proj); err != nil {
		t.Fatal(err)
	}
	if proj != "mnemo" {
		t.Fatalf("父会话 project 为空时不该抹掉子会话的值（拿到 %q）", proj)
	}
	// 父有 project 时才推下去（这条是正常路径，别把保护写成"永不继承"）
	if _, err := db.W().Exec(`UPDATE sessions SET project='mm' WHERE id='p'`); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "c2", SourceID: "pi", Harness: "pi", StartedAt: 3, Project: "x", ParentID: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT COALESCE(project,'') FROM sessions WHERE id='c2'`).Scan(&proj); err != nil {
		t.Fatal(err)
	}
	if proj != "mm" {
		t.Fatalf("父有 project 时应继承（期望 mm，拿到 %q）", proj)
	}
}

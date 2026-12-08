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

// TestInheritProjectPushesToExistingChild 父后到/被重写时，把 project 推给**已存在**的子会话。
//
// 为什么钉（2026-12-08 审查）：上面那个用例建 c 时就带 ParentID=p，c 拿到 mm 走的是
// 「子继承父」那条（有 NULLIF 保护），全程没有出现「子已存在、父再被写一次」——
// 把第二条 UPDATE 的 NULLIF 保护删掉它照样全绿，等于 B2 一点没覆盖。这里走真实入口。
func TestInheritProjectPushesToExistingChild(t *testing.T) {
	db := openTest(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "p", SourceID: "pi", Harness: "pi", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "c", SourceID: "pi", Harness: "pi", StartedAt: 2, Project: "mnemo", ParentID: "p"}); err != nil {
		t.Fatal(err)
	}
	// 父被重写一次（`--reread-headers` 就是这么干的），project 仍为空 → 不许抹空子会话
	if err := db.UpsertSession(SessionRow{ID: "p", SourceID: "pi", Harness: "pi", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	var proj string
	if err := db.R().QueryRow(`SELECT COALESCE(project,'') FROM sessions WHERE id='c'`).Scan(&proj); err != nil {
		t.Fatal(err)
	}
	if proj != "mnemo" {
		t.Fatalf("父被重写成空 project 时不该抹掉已存在的子会话（拿到 %q）", proj)
	}
	// 父这次带 project → 推给已经存在的子会话
	if err := db.UpsertSession(SessionRow{ID: "p", SourceID: "pi", Harness: "pi", StartedAt: 1, Project: "mm"}); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT COALESCE(project,'') FROM sessions WHERE id='c'`).Scan(&proj); err != nil {
		t.Fatal(err)
	}
	if proj != "mm" {
		t.Fatalf("父有 project 时应把已存在的子会话推成 mm（拿到 %q）", proj)
	}
}

// TestInheritProjectRecursesDownChain 三级链（p→c→g）与入库顺序无关。
//
// 为什么钉（2026-12-08 审查）：以前只推一层，孙→子→父 顺序入库会留下
// g.project=子会话的 worktree 名，而 project 不在 ON CONFLICT 的更新列里 —— 错值只能等
// 父会话下次被 upsert 才自愈。
func TestInheritProjectRecursesDownChain(t *testing.T) {
	db := openTest(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	// 倒序入库：孙 → 子 → 父
	if err := db.UpsertSession(SessionRow{ID: "g", SourceID: "pi", Harness: "pi", StartedAt: 3, Project: "worktree-g", ParentID: "c"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "c", SourceID: "pi", Harness: "pi", StartedAt: 2, Project: "worktree-c", ParentID: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "p", SourceID: "pi", Harness: "pi", StartedAt: 1, Project: "mnemo"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c", "g"} {
		var proj string
		if err := db.R().QueryRow(`SELECT COALESCE(project,'') FROM sessions WHERE id=?`, id).Scan(&proj); err != nil {
			t.Fatal(err)
		}
		if proj != "mnemo" {
			t.Fatalf("%s 的 project 应收敛成 mnemo（拿到 %q）", id, proj)
		}
	}
}

// TestSessionFamilyOfSkipsGhostParent 坏父边（父会话行不存在）不许把家族变成空。
//
// 为什么钉（2026-12-08 审查）：以前 root 直接取 parent_id，坏边时家族根解析成幽灵 id，
// 成员查询只命中入参自己又被"不含入参"排除 → 返回空家族，连该会话真实的子会话也一起丢，
// 反而比没有边更糟（ParentCoverage.resolvable 报的就是这种边）。
func TestSessionFamilyOfSkipsGhostParent(t *testing.T) {
	db := openTest(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "c", SourceID: "pi", Harness: "pi", StartedAt: 1, ParentID: "ghost"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "g", SourceID: "pi", Harness: "pi", StartedAt: 2, ParentID: "c"}); err != nil {
		t.Fatal(err)
	}
	got, err := db.SessionFamilyOf([]string{"c"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got["c"]) != 1 || got["c"][0] != "g" {
		t.Fatalf("坏父边时应收敛到自己作根并取到真实子会话（拿到 %v）", got)
	}
}

// TestSessionFamilyOfThreeLevels 三层链（gp←p←c1/c2）上「父/子/兄弟各一跳」都要在。
//
// 为什么钉（2026-12-08 审查）：byRoot 以前按成员自己的 parent_id 归桶，根那一行会落进
// 祖父的桶里 —— c1 的家族只有 c2、p 的家族只有 gp，与口径不符。
func TestSessionFamilyOfThreeLevels(t *testing.T) {
	db := openTest(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []SessionRow{
		{ID: "gp", SourceID: "pi", Harness: "pi", StartedAt: 1},
		{ID: "p", SourceID: "pi", Harness: "pi", StartedAt: 2, ParentID: "gp"},
		{ID: "c1", SourceID: "pi", Harness: "pi", StartedAt: 3, ParentID: "p"},
		{ID: "c2", SourceID: "pi", Harness: "pi", StartedAt: 4, ParentID: "p"},
	} {
		if err := db.UpsertSession(r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.SessionFamilyOf([]string{"c1", "p"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got["c1"]) != 2 { // 父 p + 兄弟 c2
		t.Fatalf("c1 的家族应是 p 与 c2（拿到 %v）", got["c1"])
	}
	// 中间层的种子（p）只往上跳一跳：根是 gp，家族 = 根那一族里除自己以外的成员。
	// 它的子会话在**它们自己的族**里（c1/c2 的方向见上一条），这是「各一跳」的口径。
	if len(got["p"]) != 1 || got["p"][0] != "gp" {
		t.Fatalf("p 的家族应是父会话 gp（拿到 %v）", got["p"])
	}
}

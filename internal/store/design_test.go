package store

import (
	"testing"
)

// 本文件守两件数据层语义（2026-11-28）：
//   - facts 的双时间轴：能回答"当时是什么状态"；
//   - note_links + importance：边是零模型算的，importance 只做 tie-break。

// TestFactsBitemporal 同一 subject 被新事实取代后：旧条 invalid_at = 新条 valid_at，且能按时点查。
func TestFactsBitemporal(t *testing.T) {
	db, err := Open(t.TempDir() + "/mnemo.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const p = "demo"
	// 三月份的事实：用 go test 跑测试
	if _, _, _, err := db.UpsertFacts([]Fact{{
		Project: p, Subject: "测试怎么跑", SubjectRaw: "测试怎么跑",
		Claim: "用 go test ./... 跑", ValidAt: 1_700_000_000_000,
	}}); err != nil {
		t.Fatal(err)
	}
	// 五月改成了 make test
	if _, superseded, _, err := db.UpsertFacts([]Fact{{
		Project: p, Subject: "测试怎么跑", SubjectRaw: "测试怎么跑",
		Claim: "统一用 make test", ValidAt: 1_710_000_000_000,
	}}); err != nil {
		t.Fatal(err)
	} else if superseded != 1 {
		t.Fatalf("应取代 1 条旧事实，实际 %d", superseded)
	}

	// 现在：只有新的那条 active
	active, err := db.ListFacts(p, "active", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].Claim != "统一用 make test" {
		t.Fatalf("现在的 active 应该只有新事实：%+v", active)
	}
	if active[0].InvalidAt != 0 || active[0].ValidAt != 1_710_000_000_000 {
		t.Fatalf("新事实的区间不对：%+v", active[0])
	}

	// 三月份的时点：必须是旧那条（这就是双时间轴买到的东西）
	old, err := db.ListFactsAt(p, 1_705_000_000_000, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(old) != 1 || old[0].Claim != "用 go test ./... 跑" {
		t.Fatalf("三月份应为旧事实：%+v", old)
	}
	if old[0].InvalidAt != 1_710_000_000_000 {
		t.Fatalf("旧事实的失效时间应等于新事实的成立时间：%+v", old[0])
	}

	// 边界：新事实成立前一毫秒仍是旧那条（区间首尾相接，不留缝也不重叠）
	justBefore, err := db.ListFactsAt(p, 1_710_000_000_000-1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(justBefore) != 1 || justBefore[0].Claim != "用 go test ./... 跑" {
		t.Fatalf("新事实成立前一毫秒应仍是旧事实：%+v", justBefore)
	}
	// 新事实成立那一刻起换成新的
	atSwitch, err := db.ListFactsAt(p, 1_710_000_000_000, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(atSwitch) != 1 || atSwitch[0].Claim != "统一用 make test" {
		t.Fatalf("切换时刻应是新事实：%+v", atSwitch)
	}
	// 全部（含 superseded）能看见时间线
	all, err := db.ListFacts(p, "all", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("时间线应保留两条：%d", len(all))
	}
}

// TestNoteLinksAndImportance 零模型建边：相似笔记之间有边、不相似的没有；importance 按 kind 分档。
func TestNoteLinksAndImportance(t *testing.T) {
	db, err := Open(t.TempDir() + "/mnemo.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	add := func(kind, text string) int64 {
		id, err := db.AddNote(Note{Project: "*", Scope: "local", Kind: kind, State: "accepted", Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := add("decision", "沙箱里跑构建脚本要显式用 sh 调用，不依赖 shebang")
	b := add("gotcha", "沙箱里跑构建脚本必须显式 sh 调用，别依赖 shebang")
	c := add("convention", "提交信息用中文，一行结论加换行写原因")

	edges, notes, err := db.BuildNoteLinks(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if notes != 3 {
		t.Fatalf("参与建边的笔记数 = %d，期望 3", notes)
	}
	if edges == 0 {
		t.Fatal("相似的两条之间应该有边")
	}
	links, err := db.ListNoteLinks(a, 10)
	if err != nil {
		t.Fatal(err)
	}
	var toB, toC bool
	for _, l := range links {
		if l.Dst == b {
			toB = true
		}
		if l.Dst == c {
			toC = true
		}
	}
	if !toB {
		t.Fatalf("a 应连到 b：%+v", links)
	}
	if toC {
		t.Fatalf("a 不该连到毫不相关的 c：%+v", links)
	}

	// importance：decision(0.85) > gotcha(0.8) > convention(0.75)，
	// 且它只做 tie-break —— 这条测试只钉"分档有理有据"，不钉具体排序效果
	m, err := db.NotesByIDs([]int64{a, b, c})
	if err != nil {
		t.Fatal(err)
	}
	if !(m[a].Importance > m[c].Importance) {
		t.Fatalf("decision 的 importance 应高于 convention：%+v", m)
	}

	// 幂等：再建一次边数不变（先清后插）
	edges2, _, err := db.BuildNoteLinks(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if edges2 != edges {
		t.Fatalf("重复建边应幂等：%d vs %d", edges2, edges)
	}
}

// TestDuplicateNotesReported 几乎同一句话的两条要进 duplicates（dedupe 的候选）。
func TestDuplicateNotesReported(t *testing.T) {
	db, err := Open(t.TempDir() + "/mnemo.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	text := "沙箱里跑构建脚本要显式用 sh 调用，不依赖 shebang"
	if _, err := db.AddNote(Note{Project: "*", Scope: "local", Kind: "decision", State: "accepted", Text: text}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(Note{Project: "*", Scope: "local", Kind: "gotcha", State: "accepted", Text: text + "。"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.BuildNoteLinks(0, 0); err != nil {
		t.Fatal(err)
	}
	pairs, err := db.DuplicateNotes(0.85)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) == 0 {
		t.Fatal("同一句话应该被判成 duplicates")
	}
	if pairs[0].Weight < 0.85 {
		t.Fatalf("权重应 ≥ 阈值：%+v", pairs[0])
	}
}

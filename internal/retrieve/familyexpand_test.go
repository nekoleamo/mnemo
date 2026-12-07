package retrieve

import (
	"context"
	"fmt"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// familyFixture 造一个家族：父会话 p1 + 三个子会话 c1/c2/c3，另加两条无关会话。
//
// 用真实列不用 mock：家族通道只依赖 sessions.parent_id 这一列，
// 而这条边是 v22 迁移加进来的（ingest.go 写入），测试走同一条路才谈得上"边建对了"。
func familyFixture(t *testing.T) *store.DB {
	t.Helper()
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, parent_id)
		VALUES ('p1','pi','pi','/tmp/p',10,'派活记录','')`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("c%d", i)
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, parent_id)
			VALUES (?, 'pi','pi','/tmp/p',?,?, 'p1')`, id, 10+i, "子会话"+id); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// TestFamilyExpandPromotesWholeFamily 族里有 ≥3 条进了候选 → 整族（含压根没进候选的父会话）
// 提到头部，且父会话带上借来的分。
//
// 为什么钉"整族"：第一版只补"没进候选的那几条"，族里排在第 30 名的那条原地不动，
// wf-multihop 的 R@8 只从 0.13 抬到 0.24（2026-12-07 实测）。
func TestFamilyExpandPromotesWholeFamily(t *testing.T) {
	db := familyFixture(t)
	r := New(db)
	t.Setenv("MNEMO_FAMILY_EXPAND", "1")
	rows := []candRow{
		{sid: "noise1", score: 5},
		{sid: "noise2", score: 4},
		{sid: "c1", score: 3},
		{sid: "c2", score: 2},
		{sid: "c3", score: 1},
	}
	st := &Stats{Cands: map[string]int{}}
	got, famScore := r.familyExpandRows(rows, st)
	if len(famScore) == 0 {
		t.Fatal("族里有 3 条在候选里，应当提升整族")
	}
	if _, ok := famScore["p1"]; !ok {
		t.Fatalf("父会话没被提升（父会话本身永远匹配不上查询，它只能靠这条边进来）：%v", famScore)
	}
	if got[0].sid != "noise1" || got[1].sid != "noise2" {
		t.Fatalf("前 keep=2 名不应被动过：%v / %v", got[0].sid, got[1].sid)
	}
	family := map[string]bool{"p1": true, "c1": true, "c2": true, "c3": true}
	for i := 2; i < 2+len(family); i++ {
		if i >= len(got) || !family[got[i].sid] {
			t.Fatalf("第 %d 名应是家族成员，实际 %v（整块应为 %v）", i, got, family)
		}
	}
	if st.Cands["family_expand"] != len(family) {
		t.Fatalf("Cands 记的条数不对：%d", st.Cands["family_expand"])
	}
	if famScore["c1"] <= 0 {
		t.Fatalf("族员没有借到分（=0 会被当噪声排到最后）")
	}
}

// TestFamilyExpandNeedsStructuralEvidence 族里只有 1~2 条进候选时不许提升。
//
// 这条是 2026-12-07 调出来的：min_in=1 时散落的单条子会话会把 multi-pages 的正确成员
// 挤出前 8（R@8 0.58→0.48、hit@1 7→5）；取 3 之后 multi-pages 与另外六套一位不动。
func TestFamilyExpandNeedsStructuralEvidence(t *testing.T) {
	db := familyFixture(t)
	r := New(db)
	t.Setenv("MNEMO_FAMILY_EXPAND", "1")
	rows := []candRow{
		{sid: "noise1", score: 5},
		{sid: "c1", score: 3},
		{sid: "c2", score: 2},
	}
	st := &Stats{Cands: map[string]int{}}
	got, famScore := r.familyExpandRows(rows, st)
	if len(famScore) != 0 {
		t.Fatalf("只有 2 条在候选里，结构证据不足，不该提升：%v", famScore)
	}
	if len(got) != len(rows) {
		t.Fatalf("不该动候选集：%v", got)
	}
}

// TestFamilyExpandOffByDefault 旋钮关着时一格不动（默认值的回归护栏）。
func TestFamilyExpandOffByDefault(t *testing.T) {
	db := familyFixture(t)
	r := New(db)
	t.Setenv("MNEMO_FAMILY_EXPAND", "0")
	rows := []candRow{{sid: "c1", score: 3}, {sid: "c2", score: 2}, {sid: "c3", score: 1}}
	st := &Stats{Cands: map[string]int{}}
	got, famScore := r.familyExpandRows(rows, st)
	if len(famScore) != 0 || len(got) != len(rows) || got[0].sid != "c1" {
		t.Fatalf("关着还被改了：%v", got)
	}
}

// TestCoverageRerankKeepsFamilyHits 覆盖重排不许把家族通道补进来的条目压低。
//
// 为什么钉（2026-12-08 审查 B3）：族员的覆盖度按定义是 0（查询没命中它们，是父子边带进来的），
// 而覆盖重排的 key = 原分 × (1-w+w·cov)，w 默认 1.0 —— 头部只要有一条覆盖命中，
// 整族 key 恒为 0，被压到窗口末尾，"提到第 3 名起"在有条目覆盖的查询上根本不成立。
// 这个 bug 在 bench 里看不见：wf-multihop 是中文长句，被 longCJKQuery 挡在重排之外。
func TestCoverageRerankKeepsFamilyHits(t *testing.T) {
	db := newDB(t)
	r := New(db)
	// 头部：真命中的 a（覆盖高）、族员 f1/f2（覆盖 0）、另一条 b（覆盖中）
	hits := []Hit{
		{SessionID: "a", Score: 1.0, Lanes: []string{"fts"}},
		{SessionID: "f1", Score: 0.9, Lanes: []string{"family_expand"}},
		{SessionID: "f2", Score: 0.9, Lanes: []string{"family_expand"}},
		{SessionID: "b", Score: 0.8, Lanes: []string{"synth"}},
	}
	qs := newQueryState()
	qs.evCovMax["a"] = 1.0
	qs.evCovMax["b"] = 0.3
	out, err := r.coverageRerank(context.Background(), "沙箱 构建 脚本 失败", "沙箱 构建 脚本 失败", hits, qs)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != len(hits) {
		t.Fatalf("条数不该变：%d", len(out))
	}
	pos := map[string]int{}
	for i, h := range out {
		pos[h.SessionID] = i
	}
	if pos["f1"] != 1 || pos["f2"] != 2 {
		t.Fatalf("族员应留在原槽位（1/2），实际 %v", pos)
	}
	if pos["a"] > 0 {
		t.Fatalf("覆盖最高的 a 仍应在第 0 位（族员不占用它的位置）：%v", pos)
	}
}

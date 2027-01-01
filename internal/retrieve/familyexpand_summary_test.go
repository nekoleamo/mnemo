package retrieve

import "testing"

// TestFamilySummaryFold P1：同族里带 summary 的会话占该族的名次槽（摘要排前），
// 同族其余命中折叠成一条（只出一条）；旋钮 MNEMO_FAMILY_EXPAND=0 → 原样（Week1 行为）。
func TestFamilySummaryFold(t *testing.T) {
	db := familyFixture(t)
	if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('c1', 0, 11, 'system', 'summary', '压缩摘要', '压缩摘要', 'h-sum-1')`); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	t.Setenv("MNEMO_FAMILY_EXPAND", "1")
	rows := []candRow{{sid: "c2", score: 3}, {sid: "c3", score: 2}, {sid: "c1", score: 1}}
	st := &Stats{Cands: map[string]int{}}
	got := r.familySummaryFold(rows, st)
	if len(got) != 1 || got[0].sid != "c1" {
		t.Fatalf("同族应折叠成一条且摘要会话占位：%+v", got)
	}
	if st.Cands["family_summary_fold"] != 2 {
		t.Fatalf("折叠计数不对：%v", st.Cands)
	}
	// 旋钮关 → 原样（Week1 行为）
	t.Setenv("MNEMO_FAMILY_EXPAND", "0")
	got2 := r.familySummaryFold(rows, &Stats{Cands: map[string]int{}})
	if len(got2) != 3 {
		t.Fatalf("旋钮关闭应原样返回 3 条：%+v", got2)
	}
	// 没有摘要的族不动
	t.Setenv("MNEMO_FAMILY_EXPAND", "1")
	noSum := []candRow{{sid: "c2", score: 3}, {sid: "c3", score: 2}}
	if got3 := r.familySummaryFold(noSum, &Stats{Cands: map[string]int{}}); len(got3) != 2 {
		t.Fatalf("无摘要的族不该被折叠：%+v", got3)
	}
}

package retrieve

import (
	"context"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestCovLaneRescuesSplitEvidence 这条 lane 的唯一目的：**词散在不同事件里**的会话
// 事件级 AND 永远招不回来，会话级覆盖能把它捞进候选池。
func TestCovLaneRescuesSplitEvidence(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s9','pi','pi','/tmp/p',40,'会话s9',2),('s10','pi','pi','/tmp/p',41,'会话s10',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		// s9：两个词分在两条事件里 → 事件级 AND 一条都不命中
		{SessionID: "s9", TurnIdx: 1, TS: 40, Role: "user", Kind: "turn", Text: "alpha only here"},
		{SessionID: "s9", TurnIdx: 2, TS: 41, Role: "assistant", Kind: "turn", Text: "beta only here"},
		// s10：同一条事件里两个词都有 → 正常词法路就能命中，作为对照
		{SessionID: "s10", TurnIdx: 1, TS: 42, Role: "user", Kind: "turn", Text: "alpha and beta together"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	q := "alpha beta"

	has := func(hits []Hit, sid string) (bool, []string) {
		for _, h := range hits {
			if h.SessionID == sid {
				return true, h.Lanes
			}
		}
		return false, nil
	}

	// 关：s9 进不来（词法路没命中、也没有别的通道）
	t.Setenv("MNEMO_COV_LANE_W", "0")
	hits, _, err := r.Recall(context.Background(), q, Options{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := has(hits, "s9"); ok {
		t.Fatalf("lane 关掉时 s9 不该进候选: %+v", hits)
	}
	if ok, _ := has(hits, "s10"); !ok {
		t.Fatal("对照组 s10 应该命中")
	}

	// 开：s9 进池，且 lane 标记为 covlane
	t.Setenv("MNEMO_COV_LANE_W", "0.06")
	hits, _, err = r.Recall(context.Background(), q, Options{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	ok, lanes := has(hits, "s9")
	if !ok {
		t.Fatalf("lane 开着时 s9 应该进候选: %+v", hits)
	}
	found := false
	for _, l := range lanes {
		if l == "covlane" {
			found = true
		}
	}
	if !found {
		t.Fatalf("s9 的 lanes 应含 covlane: %v", lanes)
	}
}

// TestCovLaneGates 三道闸：默认关、规模闸（词太泛就退）、最低覆盖（只中一个词的不要）。
func TestCovLaneGates(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('g1','pi','pi','/tmp/p',50,'会话g1',1),('g2','pi','pi','/tmp/p',51,'会话g2',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "g1", TurnIdx: 1, TS: 50, Role: "user", Kind: "turn", Text: "rareone and raretwo and rarethree"},
		{SessionID: "g2", TurnIdx: 1, TS: 51, Role: "user", Kind: "turn", Text: "rareone alone"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	ctx := context.Background()
	q := "rareone raretwo"
	norm := store.Normalize(q)

	// 默认 0 → 关
	t.Setenv("MNEMO_COV_LANE_W", "0")
	if got := r.covLane(ctx, q, norm); len(got) != 0 {
		t.Fatalf("W=0 应完全不发查询: %v", got)
	}

	// 开：g1 覆盖 2/2 → 进；g2 只中 1 个 → 不进
	t.Setenv("MNEMO_COV_LANE_W", "0.06")
	t.Setenv("MNEMO_COV_LANE_MIN", "")
	t.Setenv("MNEMO_COV_LANE_MAX", "")
	got := r.covLane(ctx, q, norm)
	if _, ok := got["g1"]; !ok {
		t.Fatalf("g1 覆盖满分应进: %v", got)
	}
	if _, ok := got["g2"]; ok {
		t.Fatalf("g2 只中一个词不该进: %v", got)
	}

	// 规模闸：把上限压到 0 → 任何词集都超阈值 → 直接放弃
	t.Setenv("MNEMO_COV_LANE_MAX", "0")
	if got := r.covLane(ctx, q, norm); len(got) != 0 {
		t.Fatalf("规模闸应把泛词查询挡掉: %v", got)
	}

	// 问号查询归 coverageRerank，不走这条
	t.Setenv("MNEMO_COV_LANE_MAX", "")
	if got := r.covLane(ctx, "rareone raretwo?", store.Normalize("rareone raretwo?")); len(got) != 0 {
		t.Fatalf("带问号的查询不该走覆盖 lane: %v", got)
	}
}

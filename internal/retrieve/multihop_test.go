package retrieve

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

func TestTermWeightsAndWeightedCoverage(t *testing.T) {
	terms := []string{"alpha", "common"}
	df := map[string]int{"alpha": 1, "common": 50}
	w := termWeights(terms, df, 10, 0)
	if w == nil {
		t.Fatal("有稀有词时不该返回 nil")
	}
	if w["alpha"] != 1 || w["common"] != 0 {
		t.Fatalf("权重不对：%v", w)
	}
	if got := weightedCoverage(map[string]bool{"common": true}, w); got != 0 {
		t.Fatalf("只有泛词命中时覆盖应为 0，得到 %v", got)
	}
	if got := weightedCoverage(map[string]bool{"alpha": true}, w); got != 1 {
		t.Fatalf("稀有词命中时覆盖应为 1，得到 %v", got)
	}
	// 泛词权重可调（>0 时算部分信号）
	w2 := termWeights(terms, df, 10, 0.2)
	if w2["common"] != 0.2 {
		t.Fatalf("泛词权重应取 commonW：%v", w2)
	}
	if got := weightedCoverage(map[string]bool{"alpha": true, "common": true}, w2); got != 1 {
		t.Fatalf("两词都命中应为 1，得到 %v", got)
	}
	// 全部是泛词且 commonW=0 → 无真信号 → nil（调用方跳过重排）
	if got := termWeights(terms, map[string]int{"alpha": 99, "common": 50}, 10, 0); got != nil {
		t.Fatalf("全泛词且权重 0 应返回 nil，得到 %v", got)
	}
}

// TestMultihopTermGate coverageRerank 的词频闸门：
//   - 默认关（MIN_DF=0）：两词等权，s1/s2 各覆盖一个词 → 名次不动（s1 仍在前）
//   - 打开闸门（MIN_DF=3，泛词权重 0）：alpha 是泛词不算，只按 beta 算 → s2 顶到第一
func TestMultihopTermGate(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	sids := []string{"s1", "s2", "s3", "s4"}
	for _, sid := range sids {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p',1,?,1)`, sid, "会话"+sid); err != nil {
			t.Fatal(err)
		}
	}
	evs := []store.EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn", Text: "alpha common stuff"},
		{SessionID: "s2", TurnIdx: 1, TS: 2, Role: "assistant", Kind: "turn", Text: "beta only"},
		{SessionID: "s3", TurnIdx: 1, TS: 3, Role: "assistant", Kind: "turn", Text: "alpha more"},
		{SessionID: "s4", TurnIdx: 1, TS: 4, Role: "assistant", Kind: "turn", Text: "alpha again"},
	}
	if _, err := db.InsertEvents(evs); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	ctx := context.Background()
	hits := []Hit{
		{SessionID: "s1", Score: 0.9},
		{SessionID: "s2", Score: 0.1},
	}

	// 默认关：不查全库，按等权覆盖（各 0.5）重排 → 稳定排序保持 s1 在前
	t.Setenv("MNEMO_MULTIHOP_TERM_MIN_DF", "")
	got, err := r.coverageRerank(ctx, "alpha beta", "alpha beta", hits, newQueryState())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].SessionID != "s1" {
		t.Fatalf("默认关时不该改变名次：%+v", got)
	}

	// 打开闸门：alpha 在 4 个会话里都出现（df=4 ≥ 3）算泛词权重 0；beta 只在 s2（df=1）→ s2 覆盖 1 > s1 0
	t.Setenv("MNEMO_MULTIHOP_TERM_MIN_DF", "3")
	t.Setenv("MNEMO_MULTIHOP_TERM_W", "0")
	got, err = r.coverageRerank(ctx, "alpha beta", "alpha beta", hits, newQueryState())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].SessionID != "s2" {
		t.Fatalf("词频闸门应把只含稀有词的 s2 顶上来：%+v", got)
	}

	// 全部实词都是泛词（阈值 1）+ 泛词权重 0 → 没信号，跳过重排，名次不动
	t.Setenv("MNEMO_MULTIHOP_TERM_MIN_DF", "1")
	got, err = r.coverageRerank(ctx, "alpha beta", "alpha beta", hits, newQueryState())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].SessionID != "s1" {
		t.Fatalf("无真信号时不该重排：%+v", got)
	}
}

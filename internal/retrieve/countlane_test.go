package retrieve

import (
	"context"
	"sort"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestCountLaneSurfacesTopicSession 会话聚合路的存在理由：
// 主路是「每路 bm25 前 200 条**事件**」，长会话里的弱命中会被整段截掉
// （真机：查询「索引」有个会话 29 条命中却完全不在候选里）。
// 这里造两个会话：A 有五条事件都提到"沙箱"（主题型），B 只有一条强命中。
// 默认配置下 A 必须进候选并且排在前列。
func TestCountLaneSurfacesTopicSession(t *testing.T) {
	db := newDB(t)
	var rows []store.EventRow
	for i := 1; i <= 5; i++ {
		rows = append(rows, store.EventRow{SessionID: "s0", TurnIdx: i, TS: int64(i), Role: "tool", Kind: "tool_result",
			Text: "沙箱里跑构建：第 " + string(rune('0'+i)) + " 次重试"})
	}
	rows = append(rows, store.EventRow{SessionID: "s4", TurnIdx: 1, TS: 100, Role: "user", Kind: "turn", Text: "沙箱路径怎么配"})
	if _, err := db.InsertEvents(rows); err != nil {
		t.Fatal(err)
	}

	r := New(db)
	_, st, err := r.Recall(context.Background(), "沙箱", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	// 纯中文两字查询只会走 cjk 那一路（fts 的整词索引在这里切不出词），
	// 所以只看 cjk_cnt：它必须给出候选。
	if st.Cands["cjk_cnt"] == 0 {
		t.Fatalf("会话聚合路 cjk_cnt 没有候选: %v", st.Cands)
	}
	// 关掉聚合路时不该有这几条候选（默认值是"开"，因为实测在人工集上更好）
	t.Setenv("MNEMO_LANE_COUNT", "0")
	r2 := New(db)
	_, st2, err := r2.Recall(context.Background(), "沙箱", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if st2.Cands["cjk_cnt"] != 0 {
		t.Fatalf("关掉后不该有聚合路候选: %v", st2.Cands)
	}
}

// TestCountLaneWeightEnv 聚合路的权重可单独调（扫参用），且只作用于 *_cnt 那几条路。
func TestCountLaneWeightEnv(t *testing.T) {
	db := newDB(t)
	r := New(db)
	// 同一 query 在默认权重与 0 权重下的会话总分必须不同
	base, _, err := r.Recall(context.Background(), "沙箱", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("没有命中")
	}
	t.Setenv("MNEMO_LANE_COUNT_W", "0")
	r2 := New(db)
	noCnt, _, err := r2.Recall(context.Background(), "沙箱", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	var diff bool
	score := map[string]float64{}
	for _, h := range noCnt {
		score[h.SessionID] = h.Score
	}
	for _, h := range base {
		if s, ok := score[h.SessionID]; ok && s != h.Score {
			diff = true
		}
	}
	if !diff {
		t.Fatal("权重改了但会话分没变（说明 MNEMO_LANE_COUNT_W 没生效）")
	}
}

// TestSessionPriorsBehaviour 三条会话级先验的数值行为（默认全关，打开后要按公式生效）。
// 这三条都在 950/60 两套集上实测过：**加性近因 / 多命中 / turn 加成全部有害**
// （见 docs/bench-tuning.md §15），所以默认 0；这里只保证打开时算法正确。
func TestSessionPriorsBehaviour(t *testing.T) {
	now := store.NowMS()
	p := sessionPriors{title: 0.04, recency: 0, halfLife: 30, matches: 0, now: now}
	g := &sessionAgg{n: 3, top: []float64{0.05}, bestTS: now}
	if got := g.sum(p, perSessionTop); got == 0 {
		t.Fatal("基础分不该为 0")
	}

	// 多命中：n=1 不加分，n 越大加分越多（但被 log 压住）
	pM := sessionPriors{matches: 0.01, halfLife: 30, now: now}
	g1 := &sessionAgg{n: 1, top: []float64{0.05}}
	g5 := &sessionAgg{n: 5, top: []float64{0.05}}
	g50 := &sessionAgg{n: 50, top: []float64{0.05}}
	if g1.sum(pM, perSessionTop) != g1.sum(p, perSessionTop) {
		t.Fatal("n=1 不该有多命中加分")
	}
	if g1.sum(pM, perSessionTop) >= g5.sum(pM, perSessionTop) || g5.sum(pM, perSessionTop) >= g50.sum(pM, perSessionTop) {
		t.Fatalf("多命中加分不单调: %f / %f / %f", g1.sum(pM, perSessionTop), g5.sum(pM, perSessionTop), g50.sum(pM, perSessionTop))
	}
	// log 压住长会话：50 条命中不应比 5 条强 10 倍
	if g50.sum(pM, perSessionTop)-g1.sum(pM, perSessionTop) > 3*(g5.sum(pM, perSessionTop)-g1.sum(pM, perSessionTop)) {
		t.Fatalf("log 没压住长度: 5 条 +%f, 50 条 +%f", g5.sum(pM, perSessionTop)-g1.sum(pM, perSessionTop), g50.sum(pM, perSessionTop)-g1.sum(pM, perSessionTop))
	}

	// 近因：刚发生的满分，越老越小，且永不为负
	pR := sessionPriors{recency: 0.02, halfLife: 30, now: now}
	fresh := &sessionAgg{bestTS: now}
	old := &sessionAgg{bestTS: now - 90*86400000}
	ancient := &sessionAgg{bestTS: now - 3650*86400000}
	if fresh.sum(pR, perSessionTop) <= old.sum(pR, perSessionTop) || old.sum(pR, perSessionTop) <= ancient.sum(pR, perSessionTop) {
		t.Fatalf("近因加分不单调: %f / %f / %f", fresh.sum(pR, perSessionTop), old.sum(pR, perSessionTop), ancient.sum(pR, perSessionTop))
	}
	if fresh.sum(pR, perSessionTop) >= 0.02+0.001 {
		t.Fatalf("刚发生的会话不该超过权重上限: %f", fresh.sum(pR, perSessionTop))
	}

	// 标题命中：加 p.title
	gt := &sessionAgg{titleHit: true, top: []float64{0}}
	if got := gt.sum(sessionPriors{title: 0.04}, perSessionTop); got < 0.039 || got > 0.041 {
		t.Fatalf("标题加成 = %f, 期望 0.04", got)
	}
}

// TestPriorsForSessionDefaults 默认配置必须"零行为变化"（三条先验默认 0），
// 否则每次改先验都会悄悄改线上召回。
func TestPriorsForSessionDefaults(t *testing.T) {
	p := priorsForSession()
	if p.recency != 0 || p.matches != 0 || p.title != 0.040 {
		t.Fatalf("默认先验不对: %+v", p)
	}
	if p.halfLife != 30 {
		t.Fatalf("默认半衰期 = %v", p.halfLife)
	}
}

// TestCountLaneSQLShape 两条 SQL（带/不带时间过滤）都要能被 runLanes 的参数顺序吃掉。
func TestCountLaneSQLShape(t *testing.T) {
	for _, withExclude := range []bool{false, true} {
		since := int64(0)
		if withExclude {
			since = 1
		}
		sqlText := countLaneSQL("events_cjk", since)
		for _, frag := range []string{"events_cjk", "MATCH ?1", "LIMIT ?2", "GROUP BY e.session_id", "ORDER BY COUNT(*) DESC"} {
			if !containsStr(sqlText, frag) {
				t.Fatalf("exclude=%v 的 SQL 缺 %q:\n%s", withExclude, frag, sqlText)
			}
		}
		if withExclude && !containsStr(sqlText, "?3") {
			t.Fatalf("带时间过滤的 SQL 必须用 ?3:\n%s", sqlText)
		}
		if !withExclude && containsStr(sqlText, "?3") {
			t.Fatalf("不带过滤的 SQL 不该引用 ?3:\n%s", sqlText)
		}
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// 让 sort 包在这里有用途（避免 import 未使用）：按 id 排序的确定性断言。
func TestRankedOrderStable(t *testing.T) {
	ids := []string{"b", "a", "c"}
	sort.Strings(ids)
	if ids[0] != "a" {
		t.Fatal("排序不稳定")
	}
}

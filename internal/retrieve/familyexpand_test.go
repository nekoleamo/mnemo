package retrieve

import (
	"context"
	"fmt"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// familyFixture 造两个家族：wf 的 p1 + c1/c2/c3（另加一个 pi 派活子会话 c4），
// 以及全是 pi 的 p2 + d1/d2/d3。
//
// 用真实列不用 mock：家族通道只依赖 sessions.parent_id 这一列，
// 而这条边是 v22 迁移加进来的（ingest.go 写入），测试走同一条路才谈得上"边建对了"。
// 来源按真机写：wf 的评审子会话在库里是 source=wf，而 pi 的兜底裁决子会话是 source=pi ——
// 后者默认被家族通道挡在外面（2026-12-08，见 familySkipSources）。
func familyFixture(t *testing.T) *store.DB {
	t.Helper()
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('wf','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, parent_id)
		VALUES ('p1','wf','pi','/tmp/p',10,'派活记录','')`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("c%d", i)
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, parent_id)
			VALUES (?, 'wf','pi','/tmp/p',?,?, 'p1')`, id, 10+i, "子会话"+id); err != nil {
			t.Fatal(err)
		}
	}
	// 整族都是 pi 的家族（真机数据就是这样：wf→wf 273 条边、pi→pi 26 条，没有跨来源的族）：
	// 派活子会话默认不进家族 —— 它们互相凑够 MIN_IN 就会把真值挤出前 8
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, parent_id)
		VALUES ('p2','pi','pi','/tmp/p',20,'兜底裁决','')`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("d%d", i)
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, parent_id)
			VALUES (?, 'pi','pi','/tmp/p',?,?, 'p2')`, id, 20+i, "裁决子会话"+id); err != nil {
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
	if _, bad := famScore["d1"]; bad {
		t.Fatalf("pi 派活子会话被当成族员提升了（默认 MNEMO_FAMILY_SKIP_SOURCES=pi）：%v", famScore)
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
// 本用例只钉覆盖重排这一侧的契约（喂进带 lane 的 Hit 就该留在原位）；lane 在生产路径上
// 到底有没有被写出来，由 TestFamilyExpandLaneReachesHits 从 Recall 走一遍来钉
// （2026-12-09 审查：以前只有本用例手写 Lanes，测试绿而生产不生效）。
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

// TestFamilyExpandSkipsPiFamily 整族都是 pi 的时候连种子都不算（不展开）。
//
// 为什么钉（2026-12-08）：pi 的兜底裁决子会话标题几乎逐字重复，互相凑够 MIN_IN=3
// 之后整块提到第 3 名起，真值被挤出前 8 —— 活库快照上 wf-multihop hit@8 1→5 的差
// 就来自这里（只清 pi 父边、其余不动）。
func TestFamilyExpandSkipsPiFamily(t *testing.T) {
	db := familyFixture(t)
	r := New(db)
	t.Setenv("MNEMO_FAMILY_EXPAND", "1")
	rows := []candRow{
		{sid: "noise1", score: 5},
		{sid: "noise2", score: 4},
		{sid: "d1", score: 3},
		{sid: "d2", score: 2},
		{sid: "d3", score: 1},
	}
	st := &Stats{Cands: map[string]int{}}
	got, famScore := r.familyExpandRows(rows, st)
	if len(famScore) != 0 {
		t.Fatalf("整族是 pi 的时候不该展开：%v", famScore)
	}
	if len(got) != len(rows) || got[0].sid != "noise1" {
		t.Fatalf("不该动候选集：%v", got)
	}
}

// TestFamilyExpandSkipSourcesKnob 旋钮是唯一开关：清空它 pi 子会话就回到家族里。
//
// 这条保证"排除 pi"不是写死的：换个来源（或想 A/B 时）只改环境变量。
func TestFamilyExpandSkipSourcesKnob(t *testing.T) {
	db := familyFixture(t)
	r := New(db)
	t.Setenv("MNEMO_FAMILY_EXPAND", "1")
	t.Setenv("MNEMO_FAMILY_SKIP_SOURCES", "")
	rows := []candRow{
		{sid: "noise1", score: 5},
		{sid: "noise2", score: 4},
		{sid: "d1", score: 3},
		{sid: "d2", score: 2},
		{sid: "d3", score: 1},
	}
	st := &Stats{Cands: map[string]int{}}
	_, famScore := r.familyExpandRows(rows, st)
	if _, ok := famScore["p2"]; !ok {
		t.Fatalf("旋钮清空后 pi 族应整块提升（父会话 p2 带上借来的分）：%v", famScore)
	}
}

// TestFamilyExpandLaneReachesHits 族员的 lane 必须落到 Hit.Lanes 上（走真实 Recall）。
//
// 为什么钉（2026-12-09 审查）：全包只有 familyexpand.go 把 "family_expand" 写进
// st.Cands（统计计数），从没有代码把它写进 Hit.Lanes —— 于是 coverageRerank 里的
// hasLane 恒 false，"族员钉住槽位"（B3）在生产路径上一点没生效，族员照样被
// w=1 的覆盖键压到窗口末尾。以前唯一的覆盖用例是手写 Lanes，测试绿而生产不生效。
// 这条从 Recall 走一遍：断言 lane 在，且族块留在插入点（keep=2 之后）。
func TestFamilyExpandLaneReachesHits(t *testing.T) {
	db := familyFixture(t)
	r := New(db)
	t.Setenv("MNEMO_FAMILY_EXPAND", "1")
	// 三条子会话都被查询命中（族里有 ≥3 条进候选才整块提升），父会话自己没有事件
	evs := []store.EventRow{
		{SessionID: "c1", TurnIdx: 1, TS: 11, Role: "user", Kind: "turn", Text: "沙箱里跑构建脚本总失败"},
		{SessionID: "c2", TurnIdx: 1, TS: 12, Role: "assistant", Kind: "turn", Text: "构建脚本要在沙箱里跑，脚本加超时"},
		{SessionID: "c3", TurnIdx: 1, TS: 13, Role: "assistant", Kind: "turn", Text: "构建脚本的沙箱配额固定 2G"},
	}
	if _, err := db.InsertEvents(evs); err != nil {
		t.Fatal(err)
	}
	hits, st, err := r.Recall(context.Background(), "沙箱 构建 脚本", Options{Limit: 8, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	for i, h := range hits {
		pos[h.SessionID] = i
	}
	// 前 keep=2 名本来就不动（familyExpandRows 只把 keep 之后的成员记进 famScore），
	// 钉槽位只对**被提升的那些**有意义：它们才是覆盖度 0、会被 w=1 压到末尾的那批。
	for _, sid := range []string{"p1", "c1", "c2", "c3"} {
		i, ok := pos[sid]
		if !ok {
			t.Fatalf("族员 %s 没进结果：%v", sid, pos)
		}
		if i < 2 {
			continue
		}
		if !hasLane(hits[i], "family_expand") {
			t.Fatalf("族员 %s（第 %d 名）的 Hit.Lanes 里没有 family_expand（覆盖重排的钉槽位就看不见它）：%v",
				sid, i, hits[i].Lanes)
		}
	}
	// 族块应留在插入点（keep=2 起）且内部连续：被覆盖重排打散就是又被压下去了
	n := st.Cands["family_expand"]
	if n < 3 { // 父会话 + 至少两条子会话（族里有 ≥3 条进候选才提升）
		t.Fatalf("家族通道没展开：Cands=%d", n)
	}
	if len(hits) < 2+n {
		t.Fatalf("结果条数不够验证族块：%d（族块 %d）", len(hits), n)
	}
	block := map[string]bool{}
	for _, h := range hits[2 : 2+n] {
		block[h.SessionID] = true
	}
	for _, sid := range []string{"p1", "c1", "c2", "c3"} {
		if pos[sid] < 2 {
			continue // 前 keep 名本来就不动，不在插入点里
		}
		if !block[sid] {
			t.Fatalf("族员 %s 被覆盖重排挤出了插入点 2~%d 名：%v", sid, 1+n, pos)
		}
	}
}

// TestFamilyExpandNegativeKnobsDoNotPanic 负值旋钮不许把进程带崩。
//
// 为什么钉（2026-12-08 审查）：seeds/keep 以前只 clamp 上界，`SEEDS=-1` 让 rows[:-1] panic、
// `KEEP=-1` 让 rest[:at] panic —— MCP 进程随之崩，而环境变量是运维手写的。
func TestFamilyExpandNegativeKnobsDoNotPanic(t *testing.T) {
	db := familyFixture(t)
	r := New(db)
	t.Setenv("MNEMO_FAMILY_EXPAND", "1")
	t.Setenv("MNEMO_FAMILY_EXPAND_SEEDS", "-1")
	t.Setenv("MNEMO_FAMILY_EXPAND_KEEP", "-1")
	rows := []candRow{
		{sid: "noise1", score: 5},
		{sid: "c1", score: 3},
		{sid: "c2", score: 2},
		{sid: "c3", score: 1},
	}
	st := &Stats{Cands: map[string]int{}}
	// 只要不 panic 就算过（seeds=0 时没有种子，行为等价于不展开）
	_, _ = r.familyExpandRows(rows, st)
	if len(rows) != 4 {
		t.Fatalf("不该改动入参：%v", rows)
	}
}

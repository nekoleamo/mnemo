package retrieve

import (
	"context"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestTemporalRerank 时间方向重排：纯函数三条分支 + 查询方向词判定。
func TestTemporalRerank(t *testing.T) {
	hits := []Hit{
		{SessionID: "s1", StartedAt: 3000},
		{SessionID: "s2", StartedAt: 1000},
		{SessionID: "s3", StartedAt: 2000},
	}
	if got := temporalRerank(append([]Hit(nil), hits...), 0); got[0].SessionID != "s1" {
		t.Fatalf("dir=0 不该动顺序：%v", got)
	}
	asc := temporalRerank(append([]Hit(nil), hits...), -1)
	if asc[0].SessionID != "s2" || asc[2].SessionID != "s1" {
		t.Fatalf("旧在前排序不对：%v", asc)
	}
	desc := temporalRerank(append([]Hit(nil), hits...), 1)
	if desc[0].SessionID != "s1" || desc[2].SessionID != "s2" {
		t.Fatalf("新在前排序不对：%v", desc)
	}
	// 伪会话（笔记）保持原位
	mixed := []Hit{{SessionID: "note:1"}, {SessionID: "s1", StartedAt: 3000}, {SessionID: "s2", StartedAt: 1000}}
	got := temporalRerank(mixed, 1)
	if got[0].SessionID != "note:1" || got[1].SessionID != "s1" {
		t.Fatalf("伪会话不该被挪动：%v", got)
	}

	for q, want := range map[string]int{
		"what did we decide first?":     -1,
		"最早提过哪个方案":                      -1,
		"latest version of the config?": 1,
		"最近一次发版是什么":                     1,
		"讲讲这个模块":                        0,
		// 英文方向词按词元匹配：含 last 子串的普通词不能误命中（2026-12-29 审计）
		"why is the elastic search config slow?": 0,
		"plastic bag and blast radius":           0,
		"show me the most recent release":        1,
		"what did we do last?":                   1,
		// 常见屈折形式：recently 要认（词元匹配不该把「最近」类英文问法丢掉）
		"what changed recently in this module?": 1,
		"recently we fixed the config":          1,
	} {
		if got := temporalDirection(q); got != want {
			t.Errorf("%q: dir=%d want %d", q, got, want)
		}
	}
}

// TestRecallAsOfAndFactLinesAt as-of 时间约束 + 事实双时间轴口径：
//   - 会话按 started_at 过滤（as-of 之前的在，之后的看不到）
//   - 笔记按 created_at 过滤
//   - FactsOfSessionsAt 与 ListFactsAt 同一条时间轴（valid_at/invalid_at 边界一致）
func TestRecallAsOfAndFactLinesAt(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/mnemo.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	// 两条会话：s1 started_at=1000，s2 started_at=2000（都讲"沙箱"）
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s1','pi','pi','/tmp/p',1000,'旧会话',1),('s2','pi','pi','/tmp/p',2000,'新会话',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1000, Role: "assistant", Kind: "turn", Text: "沙箱里跑构建脚本总失败怎么办"},
		{SessionID: "s2", TurnIdx: 1, TS: 2000, Role: "assistant", Kind: "turn", Text: "沙箱里跑构建脚本要加权限怎么办"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	ctx := context.Background()

	all, _, err := r.Recall(ctx, "沙箱里跑构建脚本怎么办", Options{Limit: 5, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < 2 {
		t.Fatalf("as-of 前应能看到两条会话，得到 %d", len(all))
	}
	old, _, err := r.Recall(ctx, "沙箱里跑构建脚本怎么办", Options{Limit: 5, Snippet: 40, AsOf: 1500})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range old {
		if h.SessionID == "s2" {
			t.Fatalf("as-of=1500 不该看到 started_at=2000 的会话")
		}
	}
	if len(old) == 0 {
		t.Fatal("as-of=1500 应还能看到 s1")
	}

	// 惯性：as-of 之前的时刻（0）不能把 existed 之后的过滤掉
	if got, _, _ := r.Recall(ctx, "沙箱里跑构建脚本怎么办", Options{Limit: 5, Snippet: 40, AsOf: 3000}); len(got) != len(all) {
		t.Fatalf("as-of 在之后应看到同样条数：%d vs %d", len(got), len(all))
	}

	// 笔记按 created_at：一条建于 1000，一条建于 5000
	nOld, err := db.AddNote(store.Note{Project: "p", Kind: "decision", State: "accepted", Text: "沙箱里跑构建脚本走 sandbox-run.sh"})
	if err != nil {
		t.Fatal(err)
	}
	nNew, err := db.AddNote(store.Note{Project: "p", Kind: "decision", State: "accepted", Text: "沙箱里跑构建脚本新规矩"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET created_at = 1000 WHERE id = ?1`, nOld); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE notes SET created_at = 5000 WHERE id = ?1`, nNew); err != nil {
		t.Fatal(err)
	}
	noteHits, _, err := r.Recall(ctx, "沙箱里跑构建脚本怎么办", Options{Limit: 8, Snippet: 40, AsOf: 3000})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range noteHits {
		if noteID(h.SessionID) == nNew {
			t.Fatalf("as-of=3000 不该看到 created_at=5000 的笔记 #%d", nNew)
		}
	}
	foundOld := false
	for _, h := range noteHits {
		if noteID(h.SessionID) == nOld {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatalf("as-of=3000 应还能看到 created_at=1000 的笔记 #%d", nOld)
	}

	// 事实双时间轴：s1 的 fact 在 [100, 2000) 为真；s2 的 fact 自 3000 起为真
	if _, err := db.W().Exec(`INSERT INTO facts(project, subject, subject_raw, claim, state, session_id, event_ids, built_at, model, valid_at, invalid_at)
		VALUES ('/tmp/p','沙箱','沙箱','沙箱执行用 tools/sandbox.sh','active','s1','',1,'m',100,2000),
		       ('/tmp/p','权限','权限','沙箱脚本要加执行权限','active','s2','',1,'m',3000,0)`); err != nil {
		t.Fatal(err)
	}
	at := func(ms int64) map[string][]store.Fact {
		t.Helper()
		got, err := db.FactsOfSessionsAt([]string{"s1", "s2"}, ms)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if len(at(50)["s1"]) != 0 || len(at(50)["s2"]) != 0 {
		t.Fatalf("50: 两条都还没生效：%v", at(50))
	}
	if len(at(150)["s1"]) != 1 || len(at(150)["s2"]) != 0 {
		t.Fatalf("150: 只有 s1 生效：%v", at(150))
	}
	if len(at(2000)["s1"]) != 0 {
		t.Fatalf("2000: s1 的 fact 已失效（invalid_at 边界）：%v", at(2000))
	}
	if len(at(3000)["s2"]) != 1 {
		t.Fatalf("3000: s2 的 fact 已生效：%v", at(3000))
	}

	// 与 ListFactsAt 同口径：同一时刻按 project 列出的 id 集合必须等于按会话取到的
	for _, ms := range []int64{50, 150, 2000, 3000} {
		stmt, err := db.ListFactsAt("/tmp/p", ms, 10)
		if err != nil {
			t.Fatal(err)
		}
		viaAt := map[int64]bool{}
		for _, f := range stmt {
			viaAt[f.ID] = true
		}
		viaSessions := map[int64]bool{}
		for _, fs := range at(ms) {
			for _, f := range fs {
				viaSessions[f.ID] = true
			}
		}
		if len(viaAt) != len(viaSessions) {
			t.Fatalf("ms=%d: ListFactsAt 与 FactsOfSessionsAt 口径不一致：%v vs %v", ms, viaAt, viaSessions)
		}
		for id := range viaAt {
			if !viaSessions[id] {
				t.Fatalf("ms=%d: id=%d 在 ListFactsAt 里但不在 FactsOfSessionsAt 里", ms, id)
			}
		}
	}
}

// TestRecallAsOfBeforeLimit as-of 过滤必须在按 Limit 截断之前：
// as-of 之后的新会话分数更高，若先截 Limit 再过滤会把名额占掉、返回条数少于 Limit。
func TestRecallAsOfBeforeLimit(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/mnemo.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s-old-1','pi','pi','/tmp/p',1000,'旧会话一',1),
		       ('s-old-2','pi','pi','/tmp/p',1000,'旧会话二',1),
		       ('s-new-1','pi','pi','/tmp/p',3000,'新会话一',1),
		       ('s-new-2','pi','pi','/tmp/p',3000,'新会话二',1)`); err != nil {
		t.Fatal(err)
	}
	// 新会话的事件先插（rowid 更小、在 OR 词法路里排名更高）：先截 Limit
	// 会把两个名额全给 as-of 之后的新会话，过滤后返回 0 条。
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s-new-1", TurnIdx: 1, TS: 3000, Role: "assistant", Kind: "turn", Text: "沙箱里跑构建脚本总失败怎么办"},
		{SessionID: "s-new-2", TurnIdx: 1, TS: 3000, Role: "assistant", Kind: "turn", Text: "沙箱里跑构建脚本总失败怎么办"},
		{SessionID: "s-old-1", TurnIdx: 1, TS: 1000, Role: "assistant", Kind: "turn", Text: "沙箱里跑构建脚本总失败怎么办"},
		{SessionID: "s-old-2", TurnIdx: 1, TS: 1000, Role: "assistant", Kind: "turn", Text: "沙箱里跑构建脚本总失败怎么办"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	ctx := context.Background()
	hits, _, err := r.Recall(ctx, "沙箱里跑构建脚本怎么办", Options{Limit: 2, Snippet: 40, AsOf: 1500})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("as-of 过滤应在 Limit 截断前，应回满 2 条，得到 %d：%v", len(hits), hits)
	}
	for _, h := range hits {
		if h.SessionID == "s-new-1" || h.SessionID == "s-new-2" {
			t.Fatalf("as-of=1500 不该看到 started_at=3000 的会话 %s", h.SessionID)
		}
	}
}

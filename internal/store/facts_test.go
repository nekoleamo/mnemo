package store

import (
	"path/filepath"
	"testing"
)

func openFactDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// sessions.source_id 有外键：不先登记源，后面 UpsertSession 会 787
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestFactSupersede 同一 subject 的新事实取代旧的 —— 事实层的核心语义。
func TestFactSupersede(t *testing.T) {
	db := openFactDB(t)
	a, s, d, err := db.UpsertFacts([]Fact{
		{Project: "p1", Subject: "沙箱构建", Claim: "构建走 pnpm build"},
	})
	if err != nil || a != 1 || s != 0 || d != 0 {
		t.Fatalf("首条应新增 1：a=%d s=%d d=%d err=%v", a, s, d, err)
	}
	// 同 subject 换说法 → 旧的 superseded
	a, s, d, err = db.UpsertFacts([]Fact{
		{Project: "p1", Subject: " 沙箱构建 ", Claim: "构建必须走 local/sandbox-run.sh"},
	})
	if err != nil || a != 1 || s != 1 || d != 0 {
		t.Fatalf("应新增 1 取代 1（空白不同也算同一 subject）：a=%d s=%d d=%d err=%v", a, s, d, err)
	}
	active, err := db.ListFacts("p1", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 {
		t.Fatalf("active 只该剩 1 条：%+v", active)
	}
	if active[0].Claim != "构建必须走 local/sandbox-run.sh" {
		t.Fatalf("active 应是新事实：%+v", active[0])
	}
	// 历史留着
	all, _ := db.ListFacts("p1", "all", 10)
	if len(all) != 2 {
		t.Fatalf("历史该留 2 条：%+v", all)
	}
	var old Fact
	for _, f := range all {
		if f.State == "superseded" {
			old = f
		}
	}
	if old.SupersededBy == 0 {
		t.Fatalf("superseded 应指回新条：%+v", old)
	}
}

// TestFactSameClaimDedup 一字不差的事实重跑一遍不该刷出一堆重复。
func TestFactSameClaimDedup(t *testing.T) {
	db := openFactDB(t)
	f := Fact{Project: "p1", Subject: "沙箱构建", Claim: "构建走 sandbox-run.sh"}
	_, _, _, _ = db.UpsertFacts([]Fact{f})
	a, s, d, err := db.UpsertFacts([]Fact{f})
	if err != nil || a != 0 || s != 0 || d != 1 {
		t.Fatalf("重复事实应被跳过：a=%d s=%d d=%d err=%v", a, s, d, err)
	}
}

// TestFactProjectIsolation 不同项目的同名 subject 互不取代。
func TestFactProjectIsolation(t *testing.T) {
	db := openFactDB(t)
	_, _, _, _ = db.UpsertFacts([]Fact{{Project: "p1", Subject: "构建", Claim: "A"}})
	a, s, _, err := db.UpsertFacts([]Fact{{Project: "p2", Subject: "构建", Claim: "B"}})
	if err != nil || a != 1 || s != 0 {
		t.Fatalf("跨项目不该互相取代：a=%d s=%d err=%v", a, s, err)
	}
}

// TestForgetSessionCascadesFacts 硬删会话要带走它产出的事实（原文没了，结论不该还在）。
func TestForgetSessionCascadesFacts(t *testing.T) {
	db := openFactDB(t)
	if err := db.UpsertSession(SessionRow{ID: "s-fact", SourceID: "pi", Harness: "pi", Project: "p1", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{
		{SessionID: "s-fact", TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn", Text: "构建必须走 sandbox-run.sh"},
	}); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := db.UpsertFacts([]Fact{
		{Project: "p1", Subject: "构建", Claim: "走 sandbox-run.sh", SessionID: "s-fact"},
		{Project: "p1", Subject: "别的", Claim: "另一条无关的", SessionID: "s-other"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := db.ForgetSession("s-fact", true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.FactsDeleted != 1 {
		t.Fatalf("应删 1 条事实：%+v", rep)
	}
	total, _, _, err := db.FactStats()
	if err != nil || total != 1 {
		t.Fatalf("别的会话的事实不该被连坐：total=%d err=%v", total, err)
	}
}

// TestForgetSessionSoftKeepsFacts 软删不删事实（软删可撤销，删了就恢复不回来）。
func TestForgetSessionSoftKeepsFacts(t *testing.T) {
	db := openFactDB(t)
	if err := db.UpsertSession(SessionRow{ID: "s-soft", SourceID: "pi", Harness: "pi", Project: "p1", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	_, _, _, _ = db.UpsertFacts([]Fact{{Project: "p1", Subject: "构建", Claim: "X", SessionID: "s-soft"}})
	if _, err := db.ForgetSession("s-soft", false); err != nil {
		t.Fatal(err)
	}
	if total, _, _, _ := db.FactStats(); total != 1 {
		t.Fatalf("软删不该动事实：total=%d", total)
	}
}

// TestSessionsWithoutFacts 维护里"事实层待抽 N 会话"的口径：有卡、事件够多、还没抽过。
func TestSessionsWithoutFacts(t *testing.T) {
	db := openFactDB(t)
	for _, s := range []struct {
		id string
		ev int
	}{{"s-big", 25}, {"s-small", 3}, {"s-done", 25}} {
		if err := db.UpsertSession(SessionRow{ID: s.id, SourceID: "pi", Harness: "pi", Project: "p", StartedAt: 1}); err != nil {
			t.Fatal(err)
		}
		var rows []EventRow
		for i := 0; i < s.ev; i++ {
			rows = append(rows, EventRow{SessionID: s.id, TurnIdx: i, TS: int64(i), Role: "assistant", Kind: "turn",
				Text: "沙箱构建走 sandbox-run.sh 就不会失败"})
		}
		if _, err := db.InsertEvents(rows); err != nil {
			t.Fatal(err)
		}
		// 三条会话都建卡（模拟 maintain 已经建过）
		if _, err := db.W().Exec(`INSERT INTO cards(session_id, project, title, digest, keywords, text,
			text_bigram, events_n, last_event, ts, built_at) VALUES(?1,'p','t','d','k','text','',?2,0,1,1)`,
			s.id, s.ev); err != nil {
			t.Fatal(err)
		}
	}
	// s-done 已经抽过事实
	if _, _, _, err := db.UpsertFacts([]Fact{{Project: "p", Subject: "构建", Claim: "走 sandbox-run.sh", SessionID: "s-done"}}); err != nil {
		t.Fatal(err)
	}
	// minEvents=20：s-small（3 事件）不该算进缺口
	if n, err := db.SessionsWithoutFacts(20); err != nil || n != 1 {
		t.Fatalf("待抽应为 1（只算 s-big）：n=%d err=%v", n, err)
	}
	if n, _ := db.SessionsWithoutFacts(1); n != 2 {
		t.Fatalf("minEvents=1 时应为 2（s-big + s-small）：n=%d", n)
	}
}

// TestApplyFactChangesFourOutcomes 事实层的四种结局（ADD / UPDATE / DELETE / NOOP）。
//
// 这个测试盯的是**语义**而不是计数：update 只动目标那条（其它同主题的历史不被顺手改写）、
// delete 不硬删（历史留着，区间还能查）、noop 什么都不写。
func TestApplyFactChangesFourOutcomes(t *testing.T) {
	db := openFactDB(t)
	// 两个不同主题各一条 active
	if _, _, _, err := db.UpsertFacts([]Fact{
		{Project: "p1", Subject: "构建", Claim: "构建走 pnpm build", ValidAt: 1000},
		{Project: "p1", Subject: "选型", Claim: "选 SQLite", ValidAt: 1000},
	}); err != nil {
		t.Fatal(err)
	}
	all, _ := db.ListFacts("p1", "all", 10)
	var buildID int64
	for _, f := range all {
		if f.Subject == "构建" {
			buildID = f.ID
		}
	}
	if buildID == 0 {
		t.Fatalf("找不到构建主题：%+v", all)
	}

	st, err := db.ApplyFactChanges([]FactChange{
		// update：改一条（主题沿用目标那条）
		{Project: "p1", Op: FactOpUpdate, TargetID: buildID,
			Fact: Fact{Claim: "构建必须走 local/sandbox-run.sh", Subject: "随便写也不该改键", ValidAt: 2000}},
		// noop
		{Project: "p1", Op: FactOpNoop},
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 1 || st.Noop != 1 || st.Added != 0 || st.Dropped != 0 || st.Rejected != 0 {
		t.Fatalf("结局计数不对：%+v", st)
	}
	// 主题键沿用目标：写成别的 subject 也不该真的改键
	active, _ := db.ListFacts("p1", "", 10)
	if len(active) != 2 {
		t.Fatalf("active 应保持 2 条：%+v", active)
	}
	for _, f := range active {
		if f.Subject == "随便写也不该改键" {
			t.Fatalf("update 不该改主题键：%+v", f)
		}
		if f.Subject == "构建" && f.Claim != "构建必须走 local/sandbox-run.sh" {
			t.Fatalf("构建主题应是新 claim：%+v", f)
		}
		// raw 也不能跟着模型的新说法漂：键与 raw 不一致会让同一主题下次算出另一个键
		if f.Subject == "构建" && f.SubjectRaw != "构建" {
			t.Fatalf("update 不该改 subject_raw：%+v", f)
		}
	}
	// 旧条：superseded + 有失效时间 + 指回新条
	all, _ = db.ListFacts("p1", "all", 10)
	var old Fact
	for _, f := range all {
		if f.Subject == "构建" && f.State == "superseded" {
			old = f
		}
	}
	if old.ID == 0 || old.InvalidAt != 2000 || old.SupersededBy == 0 {
		t.Fatalf("被 update 的旧条应 superseded + invalid_at(=新事实的成立时间) + superseded_by：%+v", old)
	}
	// 双时间轴：旧 claim 在失效前为真
	before, err := db.ListFactsAt("p1", 1500, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range before {
		if f.ID == old.ID && f.Claim == "构建走 pnpm build" {
			found = true
		}
	}
	if !found {
		t.Fatalf("失效前那一刻查不到旧事实：%+v", before)
	}
	// add：全新主题
	st, err = db.ApplyFactChanges([]FactChange{{Project: "p1", Op: FactOpAdd,
		Fact: Fact{Subject: "测试", Claim: "测试跑全部评测集"}}})
	if err != nil || st.Added != 1 {
		t.Fatalf("add 应新增 1：%+v err=%v", st, err)
	}
	// op 拼错 → 丢弃（不该静默当 add）
	st, err = db.ApplyFactChanges([]FactChange{{Project: "p1", Op: "upsert",
		Fact: Fact{Subject: "拼错", Claim: "不该入库"}}})
	if err != nil || st.Dropped != 1 || st.Added != 0 {
		t.Fatalf("op 拼错应丢弃：%+v err=%v", st, err)
	}
	// 空 op（老模板只有 facts 数组）→ add
	st, err = db.ApplyFactChanges([]FactChange{{Project: "p1",
		Fact: Fact{Subject: "老模板", Claim: "空 op 按 add"}}})
	if err != nil || st.Added != 1 {
		t.Fatalf("空 op 应按 add：%+v err=%v", st, err)
	}
}

// TestFactDeleteOutcomeSoftDeletesAndProtectsProject delete 是软删除（state=invalid + 区间），
// 守卫只看"项目会不会被删空"。
//
// 为什么不是"主题只剩一条就拒"：同 subject 恒只有一条 active，按主题设闸会让 delete 永远
// 执行不到（实测 8 组"该 delete"全被拦）。
func TestFactDeleteOutcomeSoftDeletesAndProtectsProject(t *testing.T) {
	db := openFactDB(t)
	if _, _, _, err := db.UpsertFacts([]Fact{
		{Project: "p1", Subject: "构建", Claim: "走 pnpm", ValidAt: 100},
	}); err != nil {
		t.Fatal(err)
	}
	build, _ := db.ListFacts("p1", "", 10)
	if len(build) != 1 {
		t.Fatalf("前置：应有 1 条 active：%+v", build)
	}
	// 项目里只有这一条 active → 拒删（删空项目是最危险的那种）
	if st, err := db.ApplyFactChanges([]FactChange{{Project: "p1", Op: FactOpDelete, TargetID: build[0].ID}}); err != nil || st.Rejected != 1 {
		t.Fatalf("把项目最后一条 active 删掉应被拒：%+v err=%v", st, err)
	}
	if active, _ := db.ListFacts("p1", "", 10); len(active) != 1 {
		t.Fatalf("拒删后 active 仍应是 1 条：%+v", active)
	}
	// 项目里还有别的主题 → 删「构建」放行，且是软删
	if _, _, _, err := db.UpsertFacts([]Fact{{Project: "p1", Subject: "选型", Claim: "选 SQLite", ValidAt: 1500}}); err != nil {
		t.Fatal(err)
	}
	st, err := db.ApplyFactChanges([]FactChange{{Project: "p1", Op: FactOpDelete, TargetID: build[0].ID, Fact: Fact{ValidAt: 500}}})
	if err != nil || st.Deleted != 1 {
		t.Fatalf("同项目还有别的 active 时应放行：%+v err=%v", st, err)
	}
	all, _ := db.ListFacts("p1", "all", 10)
	var del Fact
	for _, f := range all {
		if f.ID == build[0].ID {
			del = f
		}
	}
	if del.State != "invalid" || del.InvalidAt != 500 {
		t.Fatalf("delete 应写 state=invalid + invalid_at，且不硬删：%+v", del)
	}
	// 历史仍在「当时」可查（双时间轴）
	at, _ := db.ListFactsAt("p1", 300, 10)
	seen := false
	for _, f := range at {
		if f.ID == build[0].ID {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("失效前那一刻该能查到被删的事实：%+v", at)
	}
	// 「构建」主题现在零 active：active 列表里没有它，但 all 里有（历史不丢）
	active, _ := db.ListFacts("p1", "", 10)
	for _, f := range active {
		if f.Subject == "构建" {
			t.Fatalf("被 delete 的主题不该还有 active：%+v", f)
		}
	}
	// 已 invalid 的不能再删（只认 active 目标）
	if st, _ := db.ApplyFactChanges([]FactChange{{Project: "p1", Op: FactOpDelete, TargetID: build[0].ID}}); st.Dropped != 1 {
		t.Fatalf("再删一条已失效的事实应丢弃：%+v", st)
	}
}

// TestFactChangeRejectsForeignProject update/delete 不能跨项目动别人的事实。
func TestFactChangeRejectsForeignProject(t *testing.T) {
	db := openFactDB(t)
	if _, _, _, err := db.UpsertFacts([]Fact{
		{Project: "p1", Subject: "构建", Claim: "走 pnpm"},
		{Project: "p2", Subject: "构建", Claim: "走 pnpm"},
	}); err != nil {
		t.Fatal(err)
	}
	var p1ID int64
	for _, f := range factListAll(t, db, "p1") {
		p1ID = f.ID
	}
	st, err := db.ApplyFactChanges([]FactChange{
		{Project: "p2", Op: FactOpUpdate, TargetID: p1ID, Fact: Fact{Claim: "改别人的"}},
		{Project: "p2", Op: FactOpDelete, TargetID: p1ID},
		{Project: "", Op: FactOpDelete, TargetID: 999999},
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Dropped != 3 || st.Updated != 0 || st.Deleted != 0 {
		t.Fatalf("跨项目/不存在的目标应全部丢弃：%+v", st)
	}
	if f, err := db.FactByID(p1ID); err != nil || f.Claim != "走 pnpm" || f.State != "active" {
		t.Fatalf("p1 的事实不该被动：%+v err=%v", f, err)
	}
}

// mustList 取某项目的全部事实（含历史）。
func factListAll(t *testing.T, db *DB, project string) []Fact {
	t.Helper()
	fs, err := db.ListFacts(project, "all", 100)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

// TestSessionHasFacts 重抽判据：有事实 = 不用再抽（`fact build --export` 靠它跳过）。
func TestSessionHasFacts(t *testing.T) {
	db := openFactDB(t)
	if ok, err := db.SessionHasFacts("s-none"); err != nil || ok {
		t.Fatalf("没有事实的会话应为 false：ok=%v err=%v", ok, err)
	}
	if _, _, _, err := db.UpsertFacts([]Fact{{Project: "p1", Subject: "构建", Claim: "走 pnpm", SessionID: "s-x"}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.SessionHasFacts("s-x"); err != nil || !ok {
		t.Fatalf("抽过事实的会话应为 true：ok=%v err=%v", ok, err)
	}
}

// TestClosedSubjects delete 结局的可见性：主题被判死后必须能被数出来（静默消失不行）。
func TestClosedSubjects(t *testing.T) {
	db := openFactDB(t)
	if n, err := db.ClosedSubjects(); err != nil || n != 0 {
		t.Fatalf("空库应 0：n=%d err=%v", n, err)
	}
	if _, _, _, err := db.UpsertFacts([]Fact{
		{Project: "p1", Subject: "构建", Claim: "走 pnpm", ValidAt: 100},
		{Project: "p1", Subject: "选型", Claim: "选 SQLite", ValidAt: 100},
	}); err != nil {
		t.Fatal(err)
	}
	fs, _ := db.ListFacts("p1", "", 10)
	var buildID int64
	for _, f := range fs {
		if f.Subject == "构建" {
			buildID = f.ID
		}
	}
	if _, err := db.ApplyFactChanges([]FactChange{{Project: "p1", Op: FactOpDelete, TargetID: buildID, Fact: Fact{ValidAt: 500}}}); err != nil {
		t.Fatal(err)
	}
	if n, err := db.ClosedSubjects(); err != nil || n != 1 {
		t.Fatalf("应有 1 个已关闭主题：n=%d err=%v", n, err)
	}
}

// TestFactBackfillDoesNotOverwriteNewer 晚索引的老会话（回填历史）不能把更新的结论盖掉。
//
// 实测来源：30 组验收里某轮部分失败，第二轮把几个老会话和新会话一起回写，
// 老会话的 add 因为 valid_at 回落到"回写这一刻"就把新结论取代了 —— 静默的错误记忆。
func TestFactBackfillDoesNotOverwriteNewer(t *testing.T) {
	db := openFactDB(t)
	// 先写"新"的（11 月），再回填"旧"的（3 月）
	if _, _, _, err := db.UpsertFacts([]Fact{
		{Project: "p1", Subject: "鉴权", Claim: "鉴权改用 session cookie 加 csrf 防护", ValidAt: 2000_000},
	}); err != nil {
		t.Fatal(err)
	}
	st, err := db.ApplyFactChanges([]FactChange{{Project: "p1", Op: FactOpAdd,
		Fact: Fact{Subject: "鉴权", Claim: "鉴权用 jwt 加 refresh token 双令牌", ValidAt: 1_000_000, SessionID: "old"}}})
	if err != nil {
		t.Fatal(err)
	}
	if st.Added != 1 {
		t.Fatalf("回填也应算新增一条：%+v", st)
	}
	active, _ := db.ListFacts("p1", "", 10)
	if len(active) != 1 || active[0].Claim != "鉴权改用 session cookie 加 csrf 防护" {
		t.Fatalf("active 必须还是更新的那条：%+v", active)
	}
	if active[0].InvalidAt != 0 {
		t.Fatalf("更新的那条不该被失效：%+v", active[0])
	}
	// 回填的那条是历史行：区间 [1_000_000, 2_000_000)，并指回新条
	all, _ := db.ListFacts("p1", "all", 10)
	var hist Fact
	for _, f := range all {
		if f.Claim == "鉴权用 jwt 加 refresh token 双令牌" {
			hist = f
		}
	}
	if hist.ID == 0 || hist.State != "superseded" || hist.InvalidAt != 2000_000 ||
		hist.SupersededBy != active[0].ID || hist.ValidAt != 1_000_000 {
		t.Fatalf("回填应写成区间历史并指回新条：%+v", hist)
	}
	// 双时间轴：3 月那一刻查得到它
	at, _ := db.ListFactsAt("p1", 1500_000, 10)
	if len(at) != 1 || at[0].ID != hist.ID {
		t.Fatalf("回填后「当时」应查得到旧事实：%+v", at)
	}
}

// TestSessionFactsRunQueue 队列语义：0 条产出也算"跑过了"。
//
// 真库回填踩到的空转：队列口径是"还没有事实的会话"，而抽出 0 条也是合法结局 →
// `--limit 1` 的批处理每轮挑同一个空会话，293 轮里 276 轮一动不动。
func TestSessionFactsRunQueue(t *testing.T) {
	db := openFactDB(t)
	if err := db.UpsertSession(SessionRow{ID: "s-empty", SourceID: "pi", Harness: "pi", Project: "p", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	var rows []EventRow
	for i := 0; i < 21; i++ {
		rows = append(rows, EventRow{SessionID: "s-empty", TurnIdx: i, TS: int64(i), Role: "assistant", Kind: "turn",
			Text: "只有工具输出的会话，没有值得记的结论"})
	}
	if _, err := db.InsertEvents(rows); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO cards(session_id, project, title, digest, keywords, text,
		text_bigram, events_n, last_event, ts, built_at) VALUES('s-empty','p','t','d','k','text','',21,0,1,1)`); err != nil {
		t.Fatal(err)
	}
	if n, err := db.SessionsWithoutFacts(20); err != nil || n != 1 {
		t.Fatalf("一开始应为 1：n=%d err=%v", n, err)
	}
	if ok, err := db.SessionFactsRun("s-empty"); err != nil || ok {
		t.Fatalf("还没跑过：ok=%v err=%v", ok, err)
	}
	if err := db.MarkSessionFactsRun("s-empty", 0); err != nil {
		t.Fatal(err)
	}
	if ok, _ := db.SessionFactsRun("s-empty"); !ok {
		t.Fatal("标记后应算跑过")
	}
	if n, _ := db.SessionsWithoutFacts(20); n != 0 {
		t.Fatalf("跑过 0 条的会话不该再算待处理：n=%d", n)
	}
	// 迁移回填退场（2026-11-30，单一 schema）：v13 那次“已经有事实的会话在升级时标成跑过”
	// 只对从 v12 升上来的库有意义，而现在只兼容上一个内部版本（v14）。队列语义本身由上面几条守护：
	// 标上再清掉，确认它会回到待处理。
	if err := db.UpsertSession(SessionRow{ID: "s-has", SourceID: "pi", Harness: "pi", Project: "p", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkSessionFactsRun("s-has", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE sessions SET facts_at = 0 WHERE id = 's-has'`); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.SessionFactsRun("s-has"); err != nil || ok {
		t.Fatalf("清掉标记后应回到未跑：ok=%v err=%v", ok, err)
	}
}

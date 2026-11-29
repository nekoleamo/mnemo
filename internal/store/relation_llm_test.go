package store

import (
	"testing"
)

// relTestDB 一个有会话/事件/实体/提及的库：关系校验需要"本会话的实体"与"本会话的事件"。
//
// 造法刻意走真实入口（InsertEvents → ExtractEntities），而不是手写 entities/mentions：
// 校验逻辑依赖 `entity_mentions.session_id` 与 `project`，手写一行很容易造出库里不会出现的形状，
// 那样的用例只能证明"代码按我的假设工作"。
func relTestDB(t *testing.T) (*DB, int64) {
	t.Helper()
	db := entTestDB(t)
	n, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1000, Role: "user", Kind: "turn",
			Text: "本地 embedding 服务跑在 127.0.0.1:18201 上，用 Qwen3-Embedding-0.6B"},
		{SessionID: "s1", TurnIdx: 2, TS: 2000, Role: "assistant", Kind: "turn",
			Text: "向量构建走 tools/build.sh，端口 18201 由 launchd 拉起"},
	})
	if err != nil || n != 2 {
		t.Fatalf("造事件失败：%d %v", n, err)
	}
	// 实体抽取的源是 notes/facts/doc_chunks（不是 events）：造一条带 source_session 的笔记，
	// 提及才会挂上 session_id —— B2 的"两端必须是本会话提到过的实体"全靠这一列。
	if _, err := db.AddNote(Note{Project: "mnemo", Kind: "decision", SourceSession: "s1",
		Text: "本地 embedding 服务跑在 127.0.0.1:18201 上，用 Qwen3-Embedding-0.6B"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExtractEntities(0); err != nil {
		t.Fatal(err)
	}
	// 卡是"待抽"的门槛，同时也是 project 的来源
	if _, err := db.UpsertCard(Card{SessionID: "s1", Title: "向量服务", Digest: "本地 embedding 端口", EventsN: 2}); err != nil {
		t.Fatal(err)
	}
	ev, err := db.EventIDsOf("s1")
	if err != nil || len(ev) == 0 {
		t.Fatalf("取事件 id 失败：%v", err)
	}
	return db, ev[0]
}

// entIDOf 取一个实体 id（按 key 找）。
func entIDOf(t *testing.T, db *DB, key string) int64 {
	t.Helper()
	var id int64
	if err := db.R().QueryRow(`SELECT id FROM entities WHERE key = ?1 LIMIT 1`, key).Scan(&id); err != nil {
		t.Fatalf("实体 %q 不存在：%v", key, err)
	}
	return id
}

// TestRejectCounters 五类拒收各一条 + 一条合法（方案 §6 的 `TestRejectCounters`）。
//
// 为什么每条都要有：拒收计数是**判定门**的唯一仪表盘 —— 精度低时要不要关某一类，
// 看的就是 `ent rel stats` 里这几个数字。少一类计数，那类错误就会伪装成"模型没抽"。
func TestRejectCounters(t *testing.T) {
	db, ev := relTestDB(t)
	port := entIDOf(t, db, "18201")
	model := entIDOf(t, db, "Qwen3-Embedding-0.6B")

	// 造一个"别的会话"的实体：不在本会话列表里 → bad_entity
	if _, err := db.AddNote(Note{Project: "other", Kind: "note", SourceSession: "s2",
		Text: "另一件事：端口 19999"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExtractEntities(0); err != nil {
		t.Fatal(err)
	}
	other := entIDOf(t, db, "19999")

	st, err := db.ApplyLLMRelations(LLMRelInput{
		SessionID: "s1", Project: "mnemo",
		Rows: []LLMRelRow{
			{From: port, To: model, Type: "runs_on", Evidence: ev},        // 合法
			{From: port, To: model, Type: "runs_on", Evidence: 0},         // no_evidence
			{From: port, To: model, Type: "runs_on", Evidence: 999999999}, // bad_event
			{From: port, To: other, Type: "runs_on", Evidence: ev},        // bad_entity（19999 也是本会话？
			{From: port, To: model, Type: "likes", Evidence: ev},          // bad_type
			{From: port, To: port, Type: "runs_on", Evidence: ev},         // self → bad_entity
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Accepted != 1 {
		t.Fatalf("应当只接受 1 条，得到 %d（%+v）", st.Accepted, st.Rejected)
	}
	for _, why := range []string{RejNoEvidence, RejBadEvent, RejBadType} {
		if st.Rejected[why] == 0 {
			t.Fatalf("拒收计数缺 %s：%+v", why, st.Rejected)
		}
	}
	if st.RejectedN() != 5 {
		t.Fatalf("应当拒收 5 条，得到 %d（%+v）", st.RejectedN(), st.Rejected)
	}
}

// TestNoRelationWithoutEvidence 没证据的边一条都不许落库（B2 的第一条铁律）。
func TestNoRelationWithoutEvidence(t *testing.T) {
	db, ev := relTestDB(t)
	port := entIDOf(t, db, "18201")
	model := entIDOf(t, db, "Qwen3-Embedding-0.6B")
	if _, err := db.ApplyLLMRelations(LLMRelInput{SessionID: "s1", Project: "mnemo",
		Rows: []LLMRelRow{{From: port, To: model, Type: "runs_on", Evidence: 0}}}); err != nil {
		t.Fatal(err)
	}
	st, err := db.LLMRelationStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 0 {
		t.Fatalf("没证据的边不该落库，实际 %d 条", st.Total)
	}
	// 补上证据就能进（同一对实体、同一类型）
	if _, err := db.ApplyLLMRelations(LLMRelInput{SessionID: "s1", Project: "mnemo",
		Rows: []LLMRelRow{{From: port, To: model, Type: "runs_on", Evidence: ev}}}); err != nil {
		t.Fatal(err)
	}
	if st, _ = db.LLMRelationStats(); st.Total != 1 || st.ByKind["runs_on"] != 1 {
		t.Fatalf("带证据的边应当落库：%+v", st)
	}
}

// TestRelTypesSwitch 按类开关只关那一类（判定门第 4 条）。
func TestRelTypesSwitch(t *testing.T) {
	db, ev := relTestDB(t)
	port := entIDOf(t, db, "18201")
	model := entIDOf(t, db, "Qwen3-Embedding-0.6B")
	enabled, err := RelTypesFromEnvList("depends_on,runs_on")
	if err != nil {
		t.Fatal(err)
	}
	st, err := db.ApplyLLMRelations(LLMRelInput{SessionID: "s1", Project: "mnemo", EnabledTypes: enabled,
		Rows: []LLMRelRow{
			{From: port, To: model, Type: "runs_on", Evidence: ev},
			{From: port, To: model, Type: "caused_by", Evidence: ev},
		}})
	if err != nil {
		t.Fatal(err)
	}
	// 注意：同一对实体换类型是两条不同的边（PK 含 kind），所以 caused_by 被关掉时不该有它
	if st.Accepted != 1 || st.Rejected[RejTypeOff] != 1 {
		t.Fatalf("应当接受 1 条、关掉 1 条：%+v", st)
	}
	if _, err := RelTypesFromEnvList("runs_on,likes"); err == nil {
		t.Fatal("未知类型名必须报错（静默忽略会让\"我明明关了它\"变成一个假象）")
	}
}

// TestRelationWatermarkIdempotent 水位：抽过的会话不再待抽，--redo 语义靠清水位。
func TestRelationWatermarkIdempotent(t *testing.T) {
	db, _ := relTestDB(t)
	pending, err := db.RelationsBacklog(2)
	if err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("应当有 1 个待抽会话（有卡 + 事件 ≥2），得到 %d", pending)
	}
	if err := db.MarkSessionsRelRun([]string{"s1"}, 12345); err != nil {
		t.Fatal(err)
	}
	if pending, _ = db.RelationsBacklog(2); pending != 0 {
		t.Fatalf("抽过之后不该再待抽，得到 %d", pending)
	}
	// 抽出 0 条也算"跑过"：否则那批会话会被永远重跑（白花钱）
	if err := db.SaveRelationState(RelState{Sessions: map[string]int64{}}); err != nil {
		t.Fatal(err)
	}
	if pending, _ = db.RelationsBacklog(2); pending != 1 {
		t.Fatalf("清水位后应当重新待抽，得到 %d", pending)
	}
}

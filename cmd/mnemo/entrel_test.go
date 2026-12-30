package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// relFixture 造一个能跑两段式关系抽取的库：会话 + 事件 + 带 session 的笔记（→ 实体）+ 卡。
//
// 事件是真来源：evidence 必须落在本会话的 event id 上；没有事件就没法验证"证据必填"。
func relFixture(t *testing.T) (dbPath, sessionID string, evID int64) {
	t.Helper()
	dbPath, _ = fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil { // 关系层是 pro 能力（模型离线跑，但仍是模型）
		t.Fatal(err)
	}
	// 回写路径过 requireCap：档位 + 开关两道闸（2026-12-04 起开关真的接线了，
	// 之前 `model off rel-extract` 是死键，所以这些用例从没开过它）。
	if err := modelcfg.SetEnabled(db, "rel-extract", true); err != nil {
		t.Fatal(err)
	}
	sid := "01cli0000-aaaa-bbbb-cccc-dddddddddddd"
	if _, err := db.UpsertCard(store.Card{SessionID: sid, Title: "向量服务", Digest: "本地 embedding 端口", EventsN: 40}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", SourceSession: sid,
		Text: "本地 embedding 服务跑在 127.0.0.1:18201 上，用 Qwen3-Embedding-0.6B"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExtractEntities(0); err != nil {
		t.Fatal(err)
	}
	evs, err := db.EventIDsOf(sid)
	if err != nil || len(evs) == 0 {
		t.Fatalf("fixture 会话没有事件：%v", err)
	}
	return dbPath, sid, evs[0]
}

// TestFakeBatchFailsLoudly 谎报成功的批处理必须让 import **明确失败**（方案 §3.5 的第一条验收）。
//
// 依据是 bench-tuning §95：`llm_cmd` 指向一个"报假成功"的脚本时，所有失败都会伪装成
// "模型不听话"，还会把 /tmp 清理后的错报成第三种病。所以这条用例造的就是那个现场：
// 批处理一声不响地写了 `{"i":0,"ok":true}`（没有 out），导入必须报"缺回执 / 无可解析回执"。
func TestFakeBatchFailsLoudly(t *testing.T) {
	dbPath, sid, _ := relFixture(t)
	dir := t.TempDir()
	payload := filepath.Join(dir, "in.jsonl")
	out, err := runCLI(t, "ent", "rel", "export", "--out", payload, "--db", dbPath, "--min-events", "5")
	if err != nil {
		t.Fatalf("ent rel export: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已导出 1 个会话") {
		t.Fatalf("导出数目不对：%s", out)
	}
	// 假批处理：每行只有 ok=true，没有 out
	fake := filepath.Join(dir, "out.jsonl")
	if err := os.WriteFile(fake, []byte(`{"i":0,"ok":true}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "ent", "rel", "import", "--in", fake, "--from", payload, "--db", dbPath)
	if err == nil {
		t.Fatalf("谎报成功的批处理必须失败，实际成功：\n%s", out)
	}
	if !strings.Contains(err.Error(), "没有任何可解析的回执") && !strings.Contains(err.Error(), "缺了") {
		t.Fatalf("失败原因要说清是「回执缺了/不可解析」，得到：%v", err)
	}
	// 水位不许推进：这个会话还在待抽里（下一轮自然重挑）
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, done := db.RelationState().Sessions[sid]; done {
		t.Fatal("假批处理失败时不该推进水位（否则这个会话永远丢失）")
	}
}

// TestRelImportRejectsBadRows 五类拒收在 CLI 上也要能看见分布（store 用例只管计数）。
func TestRelImportRejectsBadRows(t *testing.T) {
	dbPath, sid, ev := relFixture(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var port, model int64
	if err := db.R().QueryRow(`SELECT id FROM entities WHERE key='18201'`).Scan(&port); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT id FROM entities WHERE key='Qwen3-Embedding-0.6B'`).Scan(&model); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	payload := filepath.Join(dir, "in.jsonl")
	if out, err := runCLI(t, "ent", "rel", "export", "--out", payload, "--db", dbPath, "--min-events", "5"); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	// 一条合法 + 一条缺证据 + 一条类型越界
	reply, _ := json.Marshal(map[string]any{"relations": []map[string]any{
		{"from": port, "to": model, "type": "runs_on", "evidence": ev},
		{"from": port, "to": model, "type": "runs_on"},
		{"from": port, "to": model, "type": "likes", "evidence": ev},
	}})
	fake := filepath.Join(dir, "out.jsonl")
	line, _ := json.Marshal(map[string]any{"id": sid, "out": string(reply)})
	if err := os.WriteFile(fake, append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "ent", "rel", "import", "--in", fake, "--from", payload, "--db", dbPath)
	if err != nil {
		t.Fatalf("import 不该失败：%v\n%s", err, out)
	}
	for _, want := range []string{"接受 1 条", "拒收 2 条", "no_evidence 1", "bad_type 1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	st, err := db.LLMRelationStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 1 || st.Sessions != 1 {
		t.Fatalf("落库结果不对：%+v", st)
	}
}

// TestRelBaseTierRejected base 档不许回写关系（即使只有 1 条，那也是模型产出的数据）。
func TestRelBaseTierRejected(t *testing.T) {
	dbPath, _, _ := relFixture(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MetaSet("tier", "base"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	t.Setenv("MNEMO_TIER", "base")
	dir := t.TempDir()
	payload := filepath.Join(dir, "in.jsonl")
	if err := os.WriteFile(payload, []byte(`{"id":"x","payload":"y"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "ent", "rel", "import", "--in", payload, "--from", payload, "--db", dbPath)
	if err == nil {
		t.Fatalf("base 档应当拒绝：\n%s", out)
	}
	if !strings.Contains(err.Error(), "需要模型") {
		t.Fatalf("拦截信息要说明为什么，得到：%v", err)
	}
}

// TestRelMaterialConclusions ①-c 的素材开关：结论集必须是"本会话的 active 事实 + 带出处"。
//
// 这条守着实验的**前提**（否则 ①-c 的负结果会被误读成"prompt 不行"）：
// 结论集里每行都要带一个真实的 event id，模型才有可能给出合法 evidence。
// 实测的失败原因不是格式，而是"实体与结论几乎不重叠 + 可连边的断言只有 60 条"（§111.7）。
func TestRelMaterialConclusions(t *testing.T) {
	dbPath, sid, ev := relFixture(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 两条结论：素材少于 2 条时不值得花一次调用（一条结论连不出关系）
	if _, _, _, err := db.UpsertFacts([]store.Fact{
		{Project: "mnemo", Subject: "向量服务端口", Claim: "本地 embedding 服务跑在 127.0.0.1:18201",
			SessionID: sid, EventIDs: fmt.Sprint(ev)},
		{Project: "mnemo", Subject: "向量模型", Claim: "向量模型用 Qwen3-Embedding-0.6B",
			SessionID: sid, EventIDs: fmt.Sprint(ev)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExtractEntities(0); err != nil { // 事实也要进实体层，否则实体表里少一端
		t.Fatal(err)
	}
	dir := t.TempDir()
	payload := filepath.Join(dir, "in.jsonl")
	if out, err := runCLI(t, "ent", "rel", "export", "--out", payload, "--db", dbPath,
		"--min-events", "5", "--material", "conclusions"); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(payload)
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		ID      string `json:"id"`
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatalf("导出文件不是 {\"id\",\"payload\"}：%v", err)
	}
	if !strings.Contains(rec.Payload, "ev:") {
		t.Fatalf("结论集素材必须带出处编号（否则模型给不出合法 evidence）：\n%s", rec.Payload)
	}
	if !strings.Contains(rec.Payload, "127.0.0.1:18201") {
		t.Fatalf("结论集素材必须包含本会话的事实 claim：\n%s", rec.Payload)
	}
}

// TestRelPairsMaterial 候选对模式：素材里每对都带序号与原文，回执只回 {pair,type}。
//
// 这条守着方案 1 的结构性优势（§112.5）：from/to/evidence 全由导出文件给，
// 模型编不出一对不存在的实体、也引不了别人的 event —— 两个高频错类在结构上消失。
func TestRelPairsMaterial(t *testing.T) {
	dbPath, sid, ev := relFixture(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 一条带两个实体 + 关系谓词的事实：候选对模式要的是"句子 + 两端 + 出处"，
	// 只有端口一个实体的句子算不出对（<2 端），用例会假失败。
	if _, _, _, err := db.UpsertFacts([]store.Fact{
		{Project: "mnemo", Subject: "向量服务端口",
			Claim:     "向量构建用 Qwen3-Embedding-0.6B，服务跑在 127.0.0.1:18201",
			SessionID: sid, EventIDs: fmt.Sprint(ev)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExtractEntities(0); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	payload := filepath.Join(dir, "in.jsonl")
	if out, err := runCLI(t, "ent", "rel", "export", "--out", payload, "--db", dbPath,
		"--min-events", "5", "--material", "pairs"); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(payload)
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		ID      string     `json:"id"`
		Payload string     `json:"payload"`
		Pairs   [][3]int64 `json:"pairs"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatalf("导出文件必须同时带 payload 与 pairs：%v\n%s", err, raw)
	}
	if len(rec.Pairs) == 0 {
		t.Fatalf("候选对为空（素材没算出来）：\n%s", rec.Payload)
	}
	if !strings.Contains(rec.Payload, "1 ·") {
		t.Fatalf("素材里必须带序号（模型只回序号）：\n%s", rec.Payload)
	}
	// 回执只给序号 + 类型，导入侧用它映射出 from/to/evidence
	out := filepath.Join(dir, "out.jsonl")
	line, _ := json.Marshal(map[string]any{"id": sid, "out": `{"types":[{"pair":1,"type":"runs_on"},{"pair":99,"type":"runs_on"}]}`})
	if err := os.WriteFile(out, append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := runCLI(t, "ent", "rel", "import", "--in", out, "--from", payload, "--db", dbPath)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, res)
	}
	if !strings.Contains(res, "接受 1 条") || !strings.Contains(res, "bad_entity 1") {
		t.Fatalf("序号越界必须被拒收（bad_entity），得到：\n%s", res)
	}
	st, err := db.LLMRelationStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 1 || st.ByKind["runs_on"] != 1 {
		t.Fatalf("落库不对：%+v", st)
	}
}

// TestRelCandidatesGroundEvidence 候选对的 evidence 必须是**本会话真实存在的 event**。
//
// 这是"宁可少，不要假证据"的落点：卡片/笔记的句子要回 events 里按原文窗口找；
// 找不到就不算候选（否则模型会很自信地给一条查无实据的边）。
func TestRelCandidatesGroundEvidence(t *testing.T) {
	dbPath, sid, ev := relFixture(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, _, _, err := db.UpsertFacts([]store.Fact{
		{Project: "mnemo", Subject: "向量服务端口",
			Claim:     "向量构建用 Qwen3-Embedding-0.6B，服务跑在 127.0.0.1:18201",
			SessionID: sid, EventIDs: fmt.Sprint(ev)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExtractEntities(0); err != nil {
		t.Fatal(err)
	}
	cs, err := db.RelCandidates(sid)
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := db.EventIDsOf(sid)
	if err != nil {
		t.Fatal(err)
	}
	ok := map[int64]bool{}
	for _, id := range allowed {
		ok[id] = true
	}
	if len(cs) == 0 {
		t.Fatalf("fixture 里应至少算出一对候选（笔记里写了端口与 key）")
	}
	for _, c := range cs {
		if !ok[c.Ev] {
			t.Fatalf("候选 %d⇄%d 的证据 %d 不是本会话的 event", c.From, c.To, c.Ev)
		}
		if c.From == c.To {
			t.Fatal("候选不能是自己跟自己")
		}
	}
	_ = ev
}

// TestEntJSONEmptyIsArray 实体层空结果 JSON 契约：ent find / ent ls / ent graph / ent stats
// 的数组字段必须是 [] 而不是 null（空库直接跑这几个命令）。
func TestEntJSONEmptyIsArray(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	cases := [][]string{
		{"ent", "find", "不存在的词", "--format", "json"},
		{"ent", "ls", "--kind", "path", "--format", "json"},
		{"ent", "graph", "不存在的词", "--format", "json"},
	}
	for _, c := range cases {
		args := append(append([]string{}, c...), "--db", dbPath)
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(c, " "), err, out)
		}
		var raw json.RawMessage
		if err := json.Unmarshal([]byte(out), &raw); err != nil {
			t.Fatalf("%s 输出不是合法 JSON：%v\n%s", strings.Join(c, " "), err, out)
		}
		if strings.Contains(string(raw), "null") {
			t.Fatalf("%s 空结果不该出现 null：\n%s", strings.Join(c, " "), out)
		}
	}
	out, err := runCLI(t, "ent", "stats", "--format", "json", "--db", dbPath)
	if err != nil {
		t.Fatalf("ent stats --format json: %v\n%s", err, out)
	}
	if strings.Contains(out, `"by_kind":null`) || strings.Contains(out, `"by_kind": null`) {
		t.Fatalf("ent stats 的 by_kind 应是 [] 而不是 null：\n%s", out)
	}
}

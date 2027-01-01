package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/digest"
	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// setupFactExtract 打开 pro 档 + fact-extract 开关（两段式本身不发请求）。
func setupFactExtract(t *testing.T, dbPath string) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "fact-extract", true); err != nil {
		t.Fatal(err)
	}
}

// TestFactBuildPipeline 两段式：导出素材 → 模型回写到这个地方 → 入库并归并。
func TestFactBuildPipeline(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupFactExtract(t, dbPath)
	if out, err := runCLI(t, "card", "build", "--db", dbPath); err != nil {
		t.Fatalf("card build: %v\n%s", err, out)
	}

	dir := t.TempDir()
	exportPath := filepath.Join(dir, "facts.jsonl")
	out, err := runCLI(t, "fact", "build", "--db", dbPath, "--export", exportPath, "--min-events", "1")
	if err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	rows := readJSONL(t, exportPath)
	if len(rows) == 0 {
		t.Fatal("导出 0 个会话")
	}
	sid := rows[0]["id"].(string)
	payload, _ := rows[0]["payload"].(string)
	if !strings.Contains(payload, "候选句") {
		t.Fatalf("素材里应有候选句段落：\n%.300s", payload)
	}

	// 取本会话一条真实事件 id 当出处
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var evID int64
	if err := db.R().QueryRow(`SELECT id FROM events WHERE session_id = ?1 ORDER BY id DESC LIMIT 1`, sid).Scan(&evID); err != nil {
		t.Fatal(err)
	}
	db.Close()

	resPath := filepath.Join(dir, "facts.out.jsonl")
	writeJSONL(t, resPath, []map[string]any{
		{"id": sid, "out": fmt.Sprintf(`{"facts":[{"subject":"沙箱构建","claim":"构建必须走 sandbox-run.sh","event":%d}]}`, evID)},
	})
	out, err = runCLI(t, "fact", "build", "--db", dbPath, "--import", resPath, "--from", exportPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "新增 1") {
		t.Fatalf("应新增 1 条事实：\n%s", out)
	}
	out, err = runCLI(t, "fact", "ls", "--db", dbPath)
	if err != nil {
		t.Fatalf("fact ls: %v\n%s", err, out)
	}
	if !strings.Contains(out, "构建必须走 sandbox-run.sh") {
		t.Fatalf("fact ls 应看到它：\n%s", out)
	}
	out, _ = runCLI(t, "fact", "stats", "--db", dbPath)
	if !strings.Contains(out, "active 1") {
		t.Fatalf("stats 应报 active 1：\n%s", out)
	}
}

// TestFactImportRejectsForeignEvent 出处不属于本会话 → 整条丢弃。
//
// 这是事实层最重要的那道校验：跨会话引用是最难查的假记忆（点回原文"确实存在"，
// 只是那句话不在这个会话里）。
func TestFactImportRejectsForeignEvent(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupFactExtract(t, dbPath)
	if out, err := runCLI(t, "card", "build", "--db", dbPath); err != nil {
		t.Fatalf("card build: %v\n%s", err, out)
	}

	dir := t.TempDir()
	exportPath := filepath.Join(dir, "facts.jsonl")
	if out, err := runCLI(t, "fact", "build", "--db", dbPath, "--export", exportPath, "--min-events", "1"); err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	sid := readJSONL(t, exportPath)[0]["id"].(string)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 另一个会话的事件 id：它属于别人
	if err := db.UpsertSession(store.SessionRow{ID: "other-fact-session", SourceID: "pi", Harness: "pi",
		Project: "/tmp/other", StartedAt: 1789000000000}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "other-fact-session", TurnIdx: 1, TS: 1789000000000, Role: "assistant", Kind: "turn",
			Text: "别的会话里的结论"},
	}); err != nil {
		t.Fatal(err)
	}
	var foreignID int64
	if err := db.R().QueryRow(`SELECT id FROM events WHERE session_id = 'other-fact-session' LIMIT 1`).Scan(&foreignID); err != nil {
		t.Fatal(err)
	}
	db.Close()

	resPath := filepath.Join(dir, "facts.out.jsonl")
	writeJSONL(t, resPath, []map[string]any{
		{"id": sid, "out": fmt.Sprintf(`{"facts":[{"subject":"借来的","claim":"别的会话的结论","event":%d}]}`, foreignID)},
	})
	out, err := runCLI(t, "fact", "build", "--db", dbPath, "--import", resPath, "--from", exportPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "新增 0") || !strings.Contains(out, "丢弃 1") {
		t.Fatalf("跨会话出处必须整条丢弃：\n%s", out)
	}
}

// TestFactImportMapping 批处理输出 {"i":序号} 时按导出文件行序映射回会话。
func TestFactImportMapping(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupFactExtract(t, dbPath)
	if out, err := runCLI(t, "card", "build", "--db", dbPath); err != nil {
		t.Fatalf("card build: %v\n%s", err, out)
	}
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "facts.jsonl")
	if out, err := runCLI(t, "fact", "build", "--db", dbPath, "--export", exportPath, "--min-events", "1"); err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	sid := readJSONL(t, exportPath)[0]["id"].(string)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var evID int64
	if err := db.R().QueryRow(`SELECT id FROM events WHERE session_id = ?1 ORDER BY id DESC LIMIT 1`, sid).Scan(&evID); err != nil {
		t.Fatal(err)
	}
	db.Close()

	resPath := filepath.Join(dir, "facts.out.jsonl")
	writeJSONL(t, resPath, []map[string]any{
		{"i": 0, "out": fmt.Sprintf(`{"facts":[{"subject":"沙箱","claim":"构建走 sandbox-run.sh","event":%d}]}`, evID)},
	})
	out, err := runCLI(t, "fact", "build", "--db", dbPath, "--import", resPath, "--from", exportPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "新增 1") {
		t.Fatalf(`{"i":0} 应映射回第 0 个会话：\n%s`, out)
	}
}

// TestSnippetAround 出处片段必须**定位到 claim 在原文里的那一段**。
//
// 这条测试来自一次真实的误判：`fact show 57` 第一版只显示事件开头 400 字，
// 而那句 rerank 实测结论在事件中段 —— 于是我一度得出"模型的出处是随手标的"，
// 实际出处完全正确（claim 与该事件的 bigram 覆盖率 0.62）。
// 工具怎么显示数据，会直接决定人怎么判断数据质量。
func TestSnippetAround(t *testing.T) {
	long := strings.Repeat("前置无关说明。", 50) + "本机 rerank 实测不可行，600~1090 ms/对，超预算 40 倍。" + strings.Repeat("后置无关说明。", 50)
	got := snippetAround(long, "本机 rerank 实测不可行，600~1200 ms/对导致超预算 40 倍", 200)
	if !strings.Contains(got, "600~1090") {
		t.Fatalf("应定位到 claim 所在的那一段：\n%s", got)
	}
	if !strings.Contains(got, "…") {
		t.Fatalf("两端该有省略号（说明只是片段）：\n%s", got)
	}
	// 短文本原样返回
	if snippetAround("就是这句", "就是这句", 200) != "就是这句" {
		t.Fatal("短文本不该被截")
	}
	// 完全找不到匹配：退回开头，不 panic
	if got := snippetAround(strings.Repeat("甲", 500), "乙乙乙乙乙乙乙乙", 100); got == "" {
		t.Fatal("找不到匹配时也该给出原文片段")
	}
}

// TestSupportingEventIDs claim 的出处要从素材里**匹配出来**，不是照抄模型标的那个。
func TestSupportingEventIDs(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupFactExtract(t, dbPath)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var sid, otherID string
	var evID int64
	if err := db.R().QueryRow(`SELECT session_id, id FROM events ORDER BY id DESC LIMIT 1`).Scan(&sid, &evID); err != nil {
		t.Fatal(err)
	}
	_ = otherID
	cands := []digest.Sentence{{EventID: evID, Text: "沙箱里跑构建走 sandbox-run.sh 就不会失败"}}
	// claim 与候选句高度重合 → 应返回该候选句的 id，而不是模型标的 999999
	got := supportingEventIDs(db, sid, "沙箱里构建走 sandbox-run.sh", 999999, cands)
	if got != fmt.Sprint(evID) {
		t.Fatalf("应匹配到候选句的 event id %d，得到 %s", evID, got)
	}
	// claim 与任何素材都无关 → 退回模型标的那个（保留可追溯性，不做丢弃）
	got = supportingEventIDs(db, sid, "完全无关的一句话甲乙丙丁", 999999, cands)
	if got != "999999" {
		t.Fatalf("匹配不到时应退回模型标的 id，得到 %s", got)
	}
}

// factOpsSetup 建库 → 建卡 → 导出，返回 (dbPath, session, 本会话一条事件 id, 导出路径)。
func factOpsSetup(t *testing.T) (string, string, int64, string) {
	t.Helper()
	dbPath, _ := fixtureDB(t)
	setupFactExtract(t, dbPath)
	if out, err := runCLI(t, "card", "build", "--db", dbPath); err != nil {
		t.Fatalf("card build: %v\n%s", err, out)
	}
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "facts.jsonl")
	if out, err := runCLI(t, "fact", "build", "--db", dbPath, "--export", exportPath, "--min-events", "1"); err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	sid := readJSONL(t, exportPath)[0]["id"].(string)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var evID int64
	if err := db.R().QueryRow(`SELECT id FROM events WHERE session_id = ?1 ORDER BY id DESC LIMIT 1`, sid).Scan(&evID); err != nil {
		t.Fatal(err)
	}
	db.Close()
	return dbPath, sid, evID, exportPath
}

// factOpsImport 跑一次 --import 并返回输出。
func factOpsImport(t *testing.T, dbPath string, exportPath, out string, sid string) string {
	t.Helper()
	resPath := filepath.Join(t.TempDir(), "facts.out.jsonl")
	writeJSONL(t, resPath, []map[string]any{{"id": sid, "out": out}})
	got, err := runCLI(t, "fact", "build", "--db", dbPath, "--import", resPath, "--from", exportPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, got)
	}
	return got
}

// TestFactOpsFourOutcomes 四种结局走一遍 CLI 全链路（含 payload 里带现有事实）。
func TestFactOpsFourOutcomes(t *testing.T) {
	dbPath, sid, evID, exportPath := factOpsSetup(t)

	// 1) add
	out := factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"add","subject":"沙箱构建","claim":"构建走 sandbox-run.sh","event":%d}]}`, evID), sid)
	if !strings.Contains(out, "新增 1") {
		t.Fatalf("add 应新增 1：\n%s", out)
	}
	// 再导出（不带 --redo）：已抽过事实的会话应被跳过（重抽只会得到一条 noop，白花钱）
	skipPath := filepath.Join(t.TempDir(), "facts-skip.jsonl")
	if out, err := runCLI(t, "fact", "build", "--db", dbPath, "--export", skipPath, "--min-events", "1"); err != nil {
		t.Fatalf("二次导出（跳过）: %v\n%s", err, out)
	} else if !strings.Contains(out, "没有需要抽事实的会话") {
		t.Fatalf("已抽过事实的会话不该再导出：\n%s", out)
	}
	// 再导出一次（--redo）：payload 必须带上同项目现有事实（否则模型看不见已记了什么，只会反复 add）
	again := filepath.Join(t.TempDir(), "facts2.jsonl")
	// --redo：这个会话已经抽过事实了，默认会跳过（重抽才用 --redo）
	if out, err := runCLI(t, "fact", "build", "--db", dbPath, "--export", again, "--min-events", "1", "--redo"); err != nil {
		t.Fatalf("二次导出: %v\n%s", err, out)
	}
	var payload string
	for _, row := range readJSONL(t, again) {
		if row["id"] == sid {
			payload, _ = row["payload"].(string)
		}
	}
	if !strings.Contains(payload, "同项目现有事实") || !strings.Contains(payload, "构建走 sandbox-run.sh") ||
		!strings.Contains(payload, "target_id") {
		t.Fatalf("payload 应带上现有事实与 op 协议：\n%.600s", payload)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	first, err := db.ListFacts("", "", 10)
	db.Close()
	if err != nil || len(first) != 1 {
		t.Fatalf("应只有 1 条 active：%+v err=%v", first, err)
	}
	target := first[0].ID

	// 2) update：同一主题换说法
	out = factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"update","target_id":%d,"subject":"沙箱构建","claim":"构建必须走 local/sandbox-run.sh","event":%d}]}`, target, evID), sid)
	if !strings.Contains(out, "更新 1") {
		t.Fatalf("update 应更新 1：\n%s", out)
	}

	// 3) update 换回同一句 → noop（不该白记一条历史）
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := db.ListFacts("", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	out = factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"update","target_id":%d,"claim":"构建必须走 local/sandbox-run.sh","event":%d}]}`, cur[0].ID, evID), sid)
	if !strings.Contains(out, "无操作 1") {
		t.Fatalf("同句 update 应是 noop：\n%s", out)
	}

	// 4) delete：该主题只剩一条 active → 拒收（会丢项目状态）
	out = factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"delete","target_id":%d,"event":%d}]}`, cur[0].ID, evID), sid)
	if !strings.Contains(out, "拒收 1") || !strings.Contains(out, "失效 0") {
		t.Fatalf("删唯一一条 active 应被拒收：\n%s", out)
	}

	// 5) 没有出处的 delete → 丢弃
	out = factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"delete","target_id":%d}]}`, cur[0].ID), sid)
	if !strings.Contains(out, "丢弃 1") {
		t.Fatalf("无出处 delete 应丢弃：\n%s", out)
	}

	// 6) op 拼错 → 丢弃（不静默当 add）
	out = factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"upsert","subject":"拼错","claim":"x","event":%d}]}`, evID), sid)
	if !strings.Contains(out, "丢弃 1") {
		t.Fatalf("op 拼错应丢弃：\n%s", out)
	}

	// 7) 老模板（只有 facts 数组、没有 op）仍按 add 走
	out = factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"facts":[{"subject":"老模板","claim":"没有 op 也按 add","event":%d}]}`, evID), sid)
	if !strings.Contains(out, "新增 1") {
		t.Fatalf("老模板应兼容成 add：\n%s", out)
	}
	// 8) delete 成功路径：项目里还有别的 active 时放行，且是软删（stats 报"已关闭主题 1"）
	out = factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"delete","target_id":%d,"event":%d}]}`, cur[0].ID, evID), sid)
	if !strings.Contains(out, "失效 1") {
		t.Fatalf("有别的 active 时 delete 应放行：\n%s", out)
	}
	out, _ = runCLI(t, "fact", "stats", "--db", dbPath)
	if !strings.Contains(out, "已关闭主题 1") {
		t.Fatalf("stats 应报出已关闭主题：\n%s", out)
	}
	out, _ = runCLI(t, "fact", "ls", "--db", dbPath, "--state", "invalid")
	if !strings.Contains(out, "构建必须走 local/sandbox-run.sh") {
		t.Fatalf("被 delete 的事实应能在 --state invalid 里复查：\n%s", out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	final, err := db.ListFacts("", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if len(final) != 1 || final[0].Subject != "老模板" {
		t.Fatalf("最终应只剩老模板一条 active：%+v", final)
	}
}

// TestFactOpsCrossProjectTarget 目标属于别的项目 → 丢弃（不能改别人的记忆）。
func TestFactOpsCrossProjectTarget(t *testing.T) {
	dbPath, sid, evID, exportPath := factOpsSetup(t)
	out := factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"add","subject":"构建","claim":"走 pnpm","event":%d}]}`, evID), sid)
	if !strings.Contains(out, "新增 1") {
		t.Fatalf("前置 add 失败：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 同 subject 但别的项目
	if _, _, _, err := db.UpsertFacts([]store.Fact{{Project: "/tmp/other-project", Subject: "构建", Claim: "走 make"}}); err != nil {
		t.Fatal(err)
	}
	others, err := db.ListFacts("/tmp/other-project", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if len(others) != 1 {
		t.Fatalf("前置：别的项目应有 1 条：%+v", others)
	}
	out = factOpsImport(t, dbPath, exportPath,
		fmt.Sprintf(`{"ops":[{"op":"delete","target_id":%d,"event":%d}]}`, others[0].ID, evID), sid)
	if !strings.Contains(out, "丢弃 1") || !strings.Contains(out, "失效 0") {
		t.Fatalf("跨项目目标应丢弃：\n%s", out)
	}
}

// TestFactExportAdvancesOnZeroFacts 抽出 0 条的会话必须被记成"跑过了"，否则队列空转。
//
// 真库免费档回填踩到的：384 个待处理的会话，跑到 293 轮时有 276 轮全是同一个空会话的
// "新增 0 条"，pending 从 384 卡在 367 一直不动（`--limit 1` 每轮都挑它）。
func TestFactExportAdvancesOnZeroFacts(t *testing.T) {
	dbPath, _, evID, exportPath := factOpsSetup(t)
	sid := readJSONL(t, exportPath)[0]["id"].(string)
	// 模型给了合法回执但 0 条（"这个会话没有值得记的结论"是合法结局）
	out := factOpsImport(t, dbPath, exportPath, `{"ops":[]}`, sid)
	if !strings.Contains(out, "新增 0 条") {
		t.Fatalf("应记录 0 条新增：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if ok, err := db.SessionFactsRun(sid); err != nil || !ok {
		t.Fatalf("0 条产出也要记成跑过：ok=%v err=%v", ok, err)
	}
	// 再导出：这个会话不该再出现（否则每轮都重花一次调用）
	again := filepath.Join(t.TempDir(), "again.jsonl")
	out, err = runCLI(t, "fact", "build", "--db", dbPath, "--export", again, "--min-events", "1")
	if err != nil {
		t.Fatalf("二次导出: %v\n%s", err, out)
	}
	if !strings.Contains(out, "没有需要抽事实的会话") {
		t.Fatalf("抽出 0 条的会话不该再被导出：\n%s", out)
	}
	// --redo 仍可强制重抽
	out, err = runCLI(t, "fact", "build", "--db", dbPath, "--export", again, "--min-events", "1", "--redo")
	if err != nil {
		t.Fatalf("--redo 导出: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已导出 1 个会话") {
		t.Fatalf("--redo 应强制重抽：\n%s", out)
	}
	_ = evID
}

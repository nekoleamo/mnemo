package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// TestFeedbackDrain 反馈日志 → query_log / inject_log 的落库与幂等。
//
// 守的是闭环的第一步：inject 只读打开、无锁追加；维护批量落库。
// 三个必须钉住的性质：坏行不堵整批、落库后文件被消费掉（不会重复计）、位次不丢。
func TestFeedbackDrain(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fb := FeedbackPath(dbPath)
	if fb != filepath.Join(dir, "feedback.jsonl") {
		t.Fatalf("反馈日志应与库同目录：%s", fb)
	}

	// 没有文件：0 条，不报错
	if n, err := db.DrainFeedback(fb); err != nil || n != 0 {
		t.Fatalf("没有反馈文件应 0 条：%d %v", n, err)
	}

	if err := AppendFeedback(fb, FeedbackRow{Kind: "recall", Q: "沙箱构建", ResultN: 2, Bytes: 100, LatencyMS: 9, Sids: []string{"s1", "s2"}}); err != nil {
		t.Fatal(err)
	}
	if err := AppendFeedback(fb, FeedbackRow{Kind: "inject", Q: "沙箱构建", ResultN: 1, Bytes: 200, LatencyMS: 11, Sids: []string{"s1"}}); err != nil {
		t.Fatal(err)
	}
	// 半截行（进程被杀）：不能堵住整批
	f, err := os.OpenFile(fb, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"ts":1,"kind":"inject","q":"半` + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	n, err := db.DrainFeedback(fb)
	if err != nil || n != 2 {
		t.Fatalf("应落库 2 条（坏行跳过）：%d %v", n, err)
	}
	if _, err := os.Stat(fb); !os.IsNotExist(err) {
		t.Fatalf("落库后反馈文件应被消费掉（rename 走）：%v", err)
	}
	var recalls, injects int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM query_log`).Scan(&recalls); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM inject_log`).Scan(&injects); err != nil {
		t.Fatal(err)
	}
	// recall 那条 + inject 那条都进 query_log；inject_log 只有 inject
	if recalls != 2 || injects != 1 {
		t.Fatalf("query_log=%d（期望 2） inject_log=%d（期望 1）", recalls, injects)
	}
	// picked_ids 不能丢（近因/反馈分析要用）
	var picked string
	if err := db.R().QueryRow(`SELECT COALESCE(picked_ids,'') FROM query_log WHERE mode = 'recall'`).Scan(&picked); err != nil {
		t.Fatal(err)
	}
	if picked != "s1,s2" {
		t.Fatalf("picked_ids 丢了：%q", picked)
	}

	// 再 drain 一次：幂等（文件已经没了）
	if n, err := db.DrainFeedback(fb); err != nil || n != 0 {
		t.Fatalf("重复 drain 应 0 条：%d %v", n, err)
	}

	// 摘要
	sum, err := db.FeedbackSummaryOf(0, 5)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Recalls != 1 || sum.Injects != 1 || sum.InjectedB == 0 {
		t.Fatalf("摘要不对：%+v", sum)
	}
	if len(sum.Repeated) != 1 || sum.Repeated[0].Times != 2 {
		t.Fatalf("同一查询问了两次应进 repeated：%+v", sum.Repeated)
	}
	if sum.OneLine() == "" {
		t.Fatal("一行摘要不该为空")
	}
}

// TestFeedbackSummaryZeroHits 零命中查询是最重要的信号（该补语料 / 该换说法）。
func TestFeedbackSummaryZeroHits(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 0; i < 3; i++ {
		if err := db.LogQuery(QueryLogRow{Mode: "recall", Q: "库里根本没有的事", ResultN: 0, Bytes: 0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.LogQuery(QueryLogRow{Mode: "recall", Q: "有命中的", ResultN: 2, Bytes: 120}); err != nil {
		t.Fatal(err)
	}
	sum, err := db.FeedbackSummaryOf(0, 5)
	if err != nil {
		t.Fatal(err)
	}
	if sum.ZeroHit != 3 {
		t.Fatalf("零命中断数不对：%d", sum.ZeroHit)
	}
	if len(sum.ZeroQueries) != 1 || sum.ZeroQueries[0].Times != 3 {
		t.Fatalf("零命中查询聚合不对：%+v", sum.ZeroQueries)
	}
}

// TestNoteHitsAndPromote 笔记按反馈"转正"：命中够多次的 provisional → accepted。
//
// 为什么只升不降：降级会让人确认过的结论突然减权；而 provisional 是机器自己定的档，
// 它在真问题上赢过事件路 N 次，就没有必要继续按"半个证据"算。
func TestNoteHitsAndPromote(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(Note{Project: "*", Kind: "gotcha", State: "provisional", Text: "沙箱里跑构建必须走 sandbox.sh"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := db.AddNote(Note{Project: "*", Kind: "fact", State: "accepted", Text: "人确认过的结论"})
	if err != nil {
		t.Fatal(err)
	}

	// 3 条召回都命中了这条 provisional 笔记
	for i := 0; i < 3; i++ {
		if _, err := db.W().Exec(`INSERT INTO query_log(ts, mode, q, result_n, bytes, latency_ms, picked_ids)
			VALUES(?1,'inject','沙箱构建',1,80,5,?2)`, NowMS(), "s-abc,note:"+strconv.FormatInt(id, 10)); err != nil {
			t.Fatal(err)
		}
	}
	// 一条与笔记无关的召回（不该被算进去）
	if _, err := db.W().Exec(`INSERT INTO query_log(ts, mode, q, result_n, bytes, latency_ms, picked_ids)
		VALUES(?1,'inject','别的问题',1,80,5,'s-xyz')`, NowMS()); err != nil {
		t.Fatal(err)
	}

	hits, err := db.NoteHits(0)
	if err != nil {
		t.Fatal(err)
	}
	if hits[id] != 3 {
		t.Fatalf("应统计到 3 次命中，得到 %v", hits)
	}
	if len(hits) != 1 {
		t.Fatalf("不该把会话 id 算成笔记：%v", hits)
	}

	up, err := db.PromoteNotes(hits, 3)
	if err != nil || up != 1 {
		t.Fatalf("应升 1 条：%d %v", up, err)
	}
	n, err := db.ListNotes("", "", "accepted", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(n) != 2 {
		t.Fatalf("accepted 应有 2 条（原 1 + 升 1），得到 %d", len(n))
	}
	// 已经是 accepted 的不受影响
	if up, err := db.PromoteNotes(map[int64]int{accepted: 99}, 3); err != nil || up != 0 {
		t.Fatalf("已 accepted 的笔记不该被再升：up=%d err=%v", up, err)
	}
	prov, err := db.ListNotes("", "", "provisional", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(prov) != 0 {
		t.Fatalf("provisional 应已清空：%d", len(prov))
	}
}

// TestByEntrance v21：query_log 的入口分布必须能出数，且老行（entrance 空）归到 cli 一档。
//
// 没有这条轴之前，"近 14 天注入 767 次 vs 主动查询 22 次"只能读成"模型从不主动查"，
// 而 MCP 与 skill 走的是同一条 recall 路径 —— 到底是"没人用"还是"用了没记"，分不开。
func TestByEntrance(t *testing.T) {
	db := openTest(t)
	now := NowMS()
	for _, r := range [][2]any{
		{EntryCLI, 3}, {EntryMCP, 5}, {EntryHook, 2}, {"", 7}, // 空串 = v21 之前的老行
	} {
		entry, n := r[0].(string), r[1].(int)
		for i := 0; i < n; i++ {
			if _, err := db.W().Exec(`INSERT INTO query_log(ts, mode, q, result_n, entrance) VALUES(?,?,?,?,?)`,
				now-int64(i), "recall", "沙箱构建", 1, entry); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 注入行也带 entrance，但它是**另一条通路**（2026-12-08 审查 B1）：以前不过滤 mode，
	// 于是"注入 767 次"会被读成"模型主动查了 767 次"，结论正好相反。这里造 4 条注入行。
	for i := 0; i < 4; i++ {
		if _, err := db.W().Exec(`INSERT INTO query_log(ts, mode, q, result_n, entrance) VALUES(?,?,?,?,?)`,
			now-int64(i), "inject", "沙箱构建", 1, EntryHook); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := db.FeedbackSummaryOf(now-86400_000, 3)
	if err != nil {
		t.Fatal(err)
	}
	if sum.ByEntrance[EntryHook] != 2 {
		t.Fatalf("注入行不该进入口分布（期望 hook=2，拿到 %d）：%+v", sum.ByEntrance[EntryHook], sum.ByEntrance)
	}
	if sum.ByEntrance[EntryMCP] != 5 || sum.ByEntrance[EntryHook] != 2 {
		t.Fatalf("入口分布不对：%+v", sum.ByEntrance)
	}
	// 老行归 cli 一档（3 + 7），否则报表会多出一行空 key
	if sum.ByEntrance[EntryCLI] != 10 {
		t.Fatalf("空 entrance 应归到 cli（期望 10，拿到 %d）：%+v", sum.ByEntrance[EntryCLI], sum.ByEntrance)
	}
}

// TestNormalizeEntry 入口名归一：未知值落 cli（唯一默认会写日志的手动路径）。
func TestNormalizeEntry(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"mcp", EntryMCP}, {"MCP", EntryMCP}, {" hook ", EntryHook},
		{"skill", EntrySkill}, {"cli", EntryCLI}, {"", EntryCLI}, {"mcp-tool", EntryCLI},
	} {
		if got := NormalizeEntry(c.in); got != c.want {
			t.Fatalf("NormalizeEntry(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestProbeSkipWorkflowTemplate 模板句判据的收窄行为要钉住（2027-01-01 债务）：
//   - 只留「严格只输出 / 请只输出」两个模板前缀，裸「只输出」不算模板（真人提问会被误拦）；
//   - 问句（带？/?）即使带模板前缀也不算模板；
//   - 四段收尾骨架（改动/gate/待确认/下一轮）照旧判模板。
func TestProbeSkipWorkflowTemplate(t *testing.T) {
	drop := []string{
		"严格只输出一个 ```json 对象，包含 verdict 与 findings",
		"请只输出 JSON，不要解释",
		"改动：x\ngate：绿\n待确认：无\n下一轮：无",
	}
	for _, q := range drop {
		if got := ProbeSkipReason(q); got != SkipTaskTemplate {
			t.Fatalf("应判模板（%s）：%q 得到 %q", SkipTaskTemplate, q, got)
		}
	}
	keep := []string{
		"只输出 json 怎么配？",
		"请只输出 JSON 的 hook 怎么配？",
		"只输出 json 怎么配",
	}
	for _, q := range keep {
		if got := ProbeSkipReason(q); got == SkipTaskTemplate {
			t.Fatalf("不该判模板：%q 得到 %q", q, got)
		}
	}
	if isWorkflowTemplate("只输出 json 怎么配") {
		t.Fatal("裸「只输出」前缀不该再算模板")
	}
}

// TestMigrationV27AddsUsageAndNearMiss 守 v27 的迁移：旧库（v26）升上来必须补上
// query_log.near_miss / echo_blocked 两列与 note_usage 表（新库/旧库两条路径一致）。
func TestMigrationV27AddsUsageAndNearMiss(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v26.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE note_usage`,
		`ALTER TABLE query_log DROP COLUMN near_miss`,
		`ALTER TABLE query_log DROP COLUMN echo_blocked`,
		`PRAGMA user_version = 26`,
		`UPDATE meta SET value = '26' WHERE key = 'schema_version'`,
	} {
		if _, err := db.W().Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	db.Close()

	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range []struct{ table, col string }{
		{"query_log", "near_miss"}, {"query_log", "echo_blocked"},
	} {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?1) WHERE name = ?2`, c.table, c.col).Scan(&n); err != nil || n != 1 {
			t.Fatalf("升到 v27 后应补上 %s.%s 列（n=%d err=%v）", c.table, c.col, n, err)
		}
	}
	var has int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='note_usage'`).Scan(&has); err != nil || has != 1 {
		t.Fatalf("升到 v27 后应建出 note_usage 表（has=%d err=%v）", has, err)
	}
	if v, err := db.MetaGet("schema_version"); err != nil || v != strconv.Itoa(SchemaVersion) {
		t.Fatalf("meta.schema_version 应升到 %d，实际 %q err=%v", SchemaVersion, v, err)
	}
}

// TestNoteUsageDerivedFromFeedback per-note 使用表：近 30 天注入/采纳/最后采纳时间与 zero-open 清单。
//
// 采纳判定必须复用 adopt 漏斗（同一条事件匹配逻辑）：被注入的 note:<id> 在后续
// assistant 事件里复述判别片段才算采纳；只注入不复述的进 zero-open。
func TestNoteUsageDerivedFromFeedback(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := NowMS()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "pi", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "sess-1", SourceID: "pi", Harness: "pi", Project: "p", StartedAt: now - 3600_000}); err != nil {
		t.Fatal(err)
	}
	// 采纳的那条：注入后 assistant 事件复述了判别片段
	idAdopted, err := db.AddNote(Note{Project: "p", Kind: "decision", State: "accepted", Text: "沙箱构建走 tools/sandbox.sh", SourceSession: "sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	// zero-open 那条：注入 5 次，后续事件不提它
	idZero, err := db.AddNote(Note{Project: "p", Kind: "decision", State: "accepted", Text: "旧结论从没被用过", SourceSession: "sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	injectTS := now - 60_000
	if _, err := db.InsertEvents([]EventRow{{
		SessionID: "sess-1", TurnIdx: 2, TS: now - 30_000, Role: "assistant", Kind: "message",
		Text: "结论是 沙箱构建走 tools/sandbox.sh",
	}}); err != nil {
		t.Fatal(err)
	}
	fb := FeedbackPath(dbPath)
	appendRow := func(ts int64, sids []string, keys []string) {
		t.Helper()
		if err := AppendFeedback(fb, FeedbackRow{
			TS: ts, Kind: "inject", Mode: "inject", Q: "沙箱构建", Session: "sess-1",
			ResultN: len(sids), Sids: sids, Keys: keys,
		}); err != nil {
			t.Fatal(err)
		}
	}
	appendRow(injectTS, []string{fmt.Sprintf("note:%d", idAdopted)}, []string{"沙箱构建走 tools/sandbox.sh"})
	for i := 0; i < 5; i++ {
		appendRow(injectTS+100+int64(i), []string{fmt.Sprintf("note:%d", idZero)}, []string{"旧结论从没被用过"})
	}
	if n, err := db.DrainFeedback(fb); err != nil || n != 6 {
		t.Fatalf("drain 应落 6 条：%d %v", n, err)
	}
	rows, err := db.NoteUsageRows()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]NoteUsageRow{}
	for _, r := range rows {
		byID[r.NoteID] = r
	}
	ad := byID[idAdopted]
	if ad.Injected != 1 || ad.Adopted != 1 || ad.LastAdoptedAt != injectTS {
		t.Fatalf("采纳的 note 使用统计不对：%+v", ad)
	}
	zo := byID[idZero]
	if zo.Injected != 5 || zo.Adopted != 0 || zo.LastAdoptedAt != 0 {
		t.Fatalf("zero-open 的 note 使用统计不对：%+v", zo)
	}
	zeroOpen, err := db.ZeroOpenNotes(5)
	if err != nil {
		t.Fatal(err)
	}
	if len(zeroOpen) != 1 || zeroOpen[0] != idZero {
		t.Fatalf("zero-open 清单应只含 %d：%v", idZero, zeroOpen)
	}
}

// TestNearMissReport 直方图避开噪声带 0.013~0.016，并按分数给出建议行。
func TestNearMissReport(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fb := FeedbackPath(filepath.Join(dir, "mnemo.db"))
	if err := AppendFeedback(fb, FeedbackRow{TS: NowMS(), Kind: "inject", Mode: "inject", Q: "q",
		NearMiss: []NearMiss{
			{SID: "a", Score: 0.014}, // 噪声带：忽略
			{SID: "b", Score: 0.018},
			{SID: "c", Score: 0.022},
			{SID: "d", Score: 0.06}, // 真命中量级
		}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DrainFeedback(fb); err != nil {
		t.Fatal(err)
	}
	rep, err := db.NearMissReportOf(0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 4 || rep.IgnoredNoise != 1 {
		t.Fatalf("总数/噪声计数不对：%+v", rep)
	}
	if rep.Buckets[0].Count != 1 || rep.Buckets[1].Count != 1 || rep.Buckets[3].Count != 1 {
		t.Fatalf("分桶不对：%+v", rep.Buckets)
	}
	if rep.Suggestion == "" {
		t.Fatal("应给出建议行")
	}
	// near_miss 脱敏：落库 JSON 只允许 sid+score 两个字段
	var raw string
	if err := db.R().QueryRow(`SELECT near_miss FROM query_log WHERE near_miss <> ''`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var arr []map[string]any
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		t.Fatal(err)
	}
	for _, m := range arr {
		if len(m) != 2 {
			t.Fatalf("near_miss 只该有 sid+score：%v", m)
		}
		if _, ok := m["sid"]; !ok {
			t.Fatalf("near_miss 缺 sid：%v", m)
		}
		if _, ok := m["score"]; !ok {
			t.Fatalf("near_miss 缺 score：%v", m)
		}
	}
}

// TestDrainEmptyDoesNotRebuildNoteUsage 没有新反馈时不重算 note_usage（空转不白烧）。
//
// 守的是：ErrNotExist 分支直接返回，不动 note_usage（那张表只在真实 drain 后重建）。
func TestDrainEmptyDoesNotRebuildNoteUsage(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(Note{Project: "p", Kind: "decision", State: "accepted", Text: "沙箱构建走 tools/sandbox.sh"})
	if err != nil {
		t.Fatal(err)
	}
	fb := FeedbackPath(dbPath)
	now := NowMS()
	if err := AppendFeedback(fb, FeedbackRow{TS: now - 1000, Kind: "inject", Mode: "inject", Q: "沙箱构建",
		Session: "sess-1", ResultN: 1, Sids: []string{fmt.Sprintf("note:%d", id)}, Keys: []string{"沙箱构建走 tools/sandbox.sh"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DrainFeedback(fb); err != nil {
		t.Fatal(err)
	}
	// 真实 drain 后 note_usage 有行（重建确实发生过）
	rows, err := db.NoteUsageRows()
	if err != nil || len(rows) != 1 || rows[0].NoteID != id {
		t.Fatalf("真实 drain 应重建 note_usage：%v %v", rows, err)
	}
	// 打一个哨兵值：空转 drain 若又重算，哨兵会被刷回真实值
	if _, err := db.W().Exec(`UPDATE note_usage SET injected_30d = 999, updated_at = 42`); err != nil {
		t.Fatal(err)
	}
	if n, err := db.DrainFeedback(fb); err != nil || n != 0 {
		t.Fatalf("空转 drain 应 0 条：%d %v", n, err)
	}
	var inj, updated int64
	if err := db.R().QueryRow(`SELECT injected_30d, updated_at FROM note_usage WHERE note_id = ?`, id).Scan(&inj, &updated); err != nil {
		t.Fatal(err)
	}
	if inj != 999 || updated != 42 {
		t.Fatalf("没有新反馈时不该重算 note_usage：injected_30d=%d updated_at=%d", inj, updated)
	}
	// 但跨过窗口粒度（1 天）后空转必须重算一次：30 天滚动窗口要跟上时间，
	// 否则过期行永远留在表里（派生表跨窗口失真）
	if err := db.MetaSet(noteUsageRebuiltMeta, strconv.FormatInt(NowMS()-2*NoteUsageRebuildEveryMS, 10)); err != nil {
		t.Fatal(err)
	}
	if n, err := db.DrainFeedback(fb); err != nil || n != 0 {
		t.Fatalf("空转 drain 应 0 条：%d %v", n, err)
	}
	if err := db.R().QueryRow(`SELECT injected_30d, updated_at FROM note_usage WHERE note_id = ?`, id).Scan(&inj, &updated); err != nil {
		t.Fatal(err)
	}
	if inj != 1 || updated == 42 {
		t.Fatalf("超过窗口粒度后空转应重算 note_usage：injected_30d=%d updated_at=%d", inj, updated)
	}
}

// TestDrainRebuildFailureNotFatal rebuild 失败不影响 drain 的返回值。
//
// 守的是：query_log/inject_log 已提交、.draining 已删之后 rebuild 才跑，它失败时数据其实
// 已落库 —— 不能当成 drain 失败上抛（否则 CLI 报错且不打印「已落库 N 条」）。
func TestDrainRebuildFailureNotFatal(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fb := FeedbackPath(dbPath)
	if err := AppendFeedback(fb, FeedbackRow{TS: NowMS(), Kind: "recall", Q: "沙箱构建", ResultN: 1, Sids: []string{"s1"}}); err != nil {
		t.Fatal(err)
	}
	// 抽掉派生表 → rebuildNoteUsage 的 DELETE FROM note_usage 必失败
	if _, err := db.W().Exec(`DROP TABLE note_usage`); err != nil {
		t.Fatal(err)
	}
	n, err := db.DrainFeedback(fb)
	if err != nil || n != 1 {
		t.Fatalf("rebuild 失败不该让 drain 报错：n=%d err=%v", n, err)
	}
	if _, err := os.Stat(fb); !os.IsNotExist(err) {
		t.Fatalf("落库后反馈文件应被消费掉：%v", err)
	}
	var recalls int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM query_log`).Scan(&recalls); err != nil {
		t.Fatal(err)
	}
	if recalls != 1 {
		t.Fatalf("数据应已落库：query_log=%d", recalls)
	}
}

// TestDrainEmptyRebuildFailureNotFatal 空转路径的 rebuild 失败也不该让 drain 报错。
//
// 守的是：没有新反馈时没有数据落库，却把 maybeRebuildNoteUsage 的失败当 drain 失败上抛，
// 会让 `mnemo feedback --drain` 非零退出且不打印「已落库 0 条」（与真实 drain 路径同一口径）。
func TestDrainEmptyRebuildFailureNotFatal(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fb := FeedbackPath(dbPath) // 不存在 = 空转路径
	// 抽掉派生表 → maybeRebuildNoteUsage 必失败
	if _, err := db.W().Exec(`DROP TABLE note_usage`); err != nil {
		t.Fatal(err)
	}
	n, err := db.DrainFeedback(fb)
	if err != nil || n != 0 {
		t.Fatalf("空转 rebuild 失败不该让 drain 报错：n=%d err=%v", n, err)
	}
}

// TestZeroOpenNotesDefaultMinInject ZeroOpenNotes 的默认阈值收窄：<=0 一律按 5 条算。
func TestZeroOpenNotesDefaultMinInject(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 4 条注入的 note：默认阈值 5 不该进清单；阈值 4 才进
	for _, r := range []NoteUsageRow{
		{NoteID: 1, Injected: 4, Adopted: 0},
		{NoteID: 2, Injected: 5, Adopted: 0},
		{NoteID: 3, Injected: 9, Adopted: 1},
	} {
		if _, err := db.W().Exec(`INSERT INTO note_usage(note_id, injected_30d, adopted_30d, last_adopted_at, updated_at)
			VALUES(?1,?2,?3,0,?4)`, r.NoteID, r.Injected, r.Adopted, NowMS()); err != nil {
			t.Fatal(err)
		}
	}
	for _, in := range []int{0, -3, 5} {
		got, err := db.ZeroOpenNotes(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0] != 2 {
			t.Fatalf("ZeroOpenNotes(%d) 应只含 note 2（>=5 且采纳=0）：%v", in, got)
		}
	}
	if got, err := db.ZeroOpenNotes(4); err != nil || len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("ZeroOpenNotes(4) 应含 1、2：%v %v", got, err)
	}
}

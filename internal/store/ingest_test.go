package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// openTest 建一个临时库（各测试独立，互不共享文件）。
func openTest(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// mustSession 插入一条最小会话（events 有外键）。
func mustSession(t *testing.T, db *DB, id string) {
	t.Helper()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: id, SourceID: "pi", Harness: "pi", Project: "/tmp/p", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
}

// TestIncrementalContract 采集契约：游标读写、失败可见、会话字段只增不减。
// 这些行为决定"增量索引不丢数据、不乱覆盖"，是采集链路最容易回归的地方。
func TestIncrementalContract(t *testing.T) {
	db := openTest(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/a"}); err != nil {
		t.Fatal(err)
	}
	// 首次：没有游标时给 "{}"，让适配器能无条件 unmarshal
	if got, err := db.LoadCursor("pi"); err != nil || got != "{}" {
		t.Fatalf("初始游标 = %q (err=%v)", got, err)
	}
	if err := db.SaveCursor("pi", `{"files":{"/tmp/x":{"offset":42,"size":42}}}`); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.LoadCursor("pi"); !strings.Contains(got, `"offset":42`) {
		t.Fatalf("游标没落盘: %q", got)
	}

	// 失败必须留痕（doctor 靠 last_error 报"索引报错"）
	if err := db.FailCursor("pi", errTest); err != nil {
		t.Fatal(err)
	}
	var msg string
	if err := db.R().QueryRow(`SELECT COALESCE(last_error,'') FROM sources WHERE id='pi'`).Scan(&msg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "故意失败") {
		t.Fatalf("last_error 没记下来: %q", msg)
	}
	// 下一次成功索引要把它抹掉
	if err := db.SaveCursor("pi", "{}"); err != nil {
		t.Fatal(err)
	}
	var stillErr int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sources WHERE id='pi' AND last_error IS NOT NULL`).Scan(&stillErr); err != nil {
		t.Fatal(err)
	}
	if stillErr != 0 {
		t.Fatal("成功索引后 last_error 应清空")
	}

	// 会话字段只增不减：重复索引不能把已算出的标题/轮次/结束时间冲掉
	s := SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", Project: "/tmp/p",
		StartedAt: 100, EndedAt: 200, Turns: 5, Title: "首次标题"}
	if err := db.UpsertSession(s); err != nil {
		t.Fatal(err)
	}
	s2 := SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", Project: "/tmp/p",
		StartedAt: 100, EndedAt: 150, Turns: 3, Title: ""}
	if err := db.UpsertSession(s2); err != nil {
		t.Fatal(err)
	}
	var ended, turns int64
	var title string
	if err := db.R().QueryRow(`SELECT ended_at, turn_count, COALESCE(title,'') FROM sessions WHERE id='s1'`).
		Scan(&ended, &turns, &title); err != nil {
		t.Fatal(err)
	}
	if ended != 200 || turns != 5 || title != "首次标题" {
		t.Fatalf("重复索引把字段冲掉了: ended=%d turns=%d title=%q", ended, turns, title)
	}

	if n, err := db.MaxTurnIdx("s1"); err != nil || n != 0 {
		t.Fatalf("没有事件时 MaxTurnIdx = %d (err=%v)，期望 0", n, err)
	}
	if !strings.HasSuffix(db.Path(), "mnemo.db") {
		t.Fatalf("Path() = %q", db.Path())
	}
}

var errTest = &testErr{"故意失败"}

type testErr struct{ s string }

func (e *testErr) Error() string { return e.s }

// TestInsertEventsDedupAndBlob 三条硬约束一起验：
// 1) hash 相同的重复事件不入库（源重复读取时不会翻倍）；
// 2) 超阈值文本整篇进 event_blobs，events.text 只留 InlineMax 前缀；
// 3) 增量批次返回真实新增数。
func TestInsertEventsDedupAndBlob(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")

	long := strings.Repeat("长文本片段。", 2000) // 12 KB，远超 InlineMax
	evs := []EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "user", Kind: "turn", Text: "沙箱里跑构建脚本"},
		{SessionID: "s1", TurnIdx: 2, TS: 2, Role: "tool", Kind: "tool_result", Text: long, ToolName: "bash"},
	}
	n, err := db.InsertEvents(evs)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("首次写入 %d 条, 期望 2", n)
	}
	// 原样再写一遍：hash 冲突，应该 0 新增
	if n, err := db.InsertEvents(evs); err != nil || n != 0 {
		t.Fatalf("重复写入新增 %d 条 (err=%v), 期望 0", n, err)
	}

	var inlineLen, blobCount int
	if err := db.R().QueryRow(`SELECT length(CAST(text AS BLOB)) FROM events WHERE kind='tool_result'`).Scan(&inlineLen); err != nil {
		t.Fatal(err)
	}
	if inlineLen > InlineMax {
		t.Fatalf("events.text 内联 %d 字节, 超过上限 %d", inlineLen, InlineMax)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM event_blobs`).Scan(&blobCount); err != nil {
		t.Fatal(err)
	}
	if blobCount != 1 {
		t.Fatalf("外置大文本 %d 条, 期望 1", blobCount)
	}
	// 全文必须还在（只是换了地方，且现在默认 zstd 压缩）
	var evID int64
	if err := db.R().QueryRow(`SELECT event_id FROM event_blobs LIMIT 1`).Scan(&evID); err != nil {
		t.Fatal(err)
	}
	got, err := db.BlobText(evID)
	if err != nil {
		t.Fatal(err)
	}
	if got != long {
		t.Fatalf("外置全文读回不一致: %d vs %d 字节", len(got), len(long))
	}

	if n, err := db.MaxTurnIdx("s1"); err != nil || n != 2 {
		t.Fatalf("MaxTurnIdx = %d (err=%v), 期望 2", n, err)
	}

	// 追加一条：只返回 1
	if n, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 3, TS: 3, Role: "user", Kind: "turn", Text: "继续"}}); err != nil || n != 1 {
		t.Fatalf("增量写入新增 %d 条 (err=%v), 期望 1", n, err)
	}
}

// TestQueryLogAndAnchors 记账与锚点表的读写（可解释性数据的来源）。
func TestQueryLogAndAnchors(t *testing.T) {
	db := openTest(t)
	if err := db.LogQuery(QueryLogRow{Mode: "recall", Q: "沙箱", ResultN: 2, Bytes: 900, LatencyMS: 5,
		ScoreJSON: `{"cjk":3}`, PickedIDs: "1,2"}); err != nil {
		t.Fatal(err)
	}
	rows, err := db.RecentQueries(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Q != "沙箱" || rows[0].ResultN != 2 || rows[0].LatencyMS != 5 {
		t.Fatalf("记账读回不对: %+v", rows)
	}
}

// TestBlobMiddleRangeKeepsFullText 2KB~8KB 之间的文本以前既不进 FTS 全文、也不外置，
// 尾巴直接静默丢掉（本机库里 18,057 条事件踩了这个坑）。这里钉住新约定：
// 只要 events.text 被截断，event_blobs 就必须存着完整原文。
func TestBlobMiddleRangeKeepsFullText(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")

	// 3 KB 半角文本：超过 InlineMax(2 KB)，但远没到老的 8 KB 外置阈值；
	// 用 ASCII 保证 zstd 压不动，走 codec='none' 的原样路径。
	mid := strings.Repeat("abcdefghij", 300)
	if len(mid) <= InlineMax {
		t.Fatalf("用例前提不成立: %d ≤ %d", len(mid), InlineMax)
	}
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "tool", Kind: "tool_result", Text: mid}}); err != nil {
		t.Fatal(err)
	}

	var evID int64
	var inlineLen int
	if err := db.R().QueryRow(`SELECT id, length(CAST(text AS BLOB)) FROM events WHERE session_id='s1' ORDER BY id DESC LIMIT 1`).Scan(&evID, &inlineLen); err != nil {
		t.Fatal(err)
	}
	if inlineLen > InlineMax {
		t.Fatalf("内联 %d 字节超过上限 %d", inlineLen, InlineMax)
	}
	got, err := db.BlobText(evID)
	if err != nil {
		t.Fatalf("2~8KB 文本必须外置可读回: %v", err)
	}
	if got != mid {
		t.Fatalf("外置全文不一致: %d vs %d 字节", len(got), len(mid))
	}
}

// TestBlobCodec 大文本外置要压缩（codec='zstd'），读回必须与原文逐字节一致；
// 老库里的 codec='none' 行也要能读（不做数据迁移）。
func TestBlobCodec(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")

	long := strings.Repeat("错误日志：链接失败，重试中。", 500) // ≈ 6 KB，可压缩
	small := "短文本不该压缩"
	if _, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "tool", Kind: "tool_result", Text: long, ToolName: "bash"},
		{SessionID: "s1", TurnIdx: 2, TS: 2, Role: "tool", Kind: "tool_result", Text: small, ToolName: "bash"},
	}); err != nil {
		t.Fatal(err)
	}

	var id int64
	var codec string
	var stored int
	if err := db.R().QueryRow(`SELECT event_id, codec, length(data) FROM event_blobs ORDER BY event_id LIMIT 1`).
		Scan(&id, &codec, &stored); err != nil {
		t.Fatal(err)
	}
	if codec != "zstd" {
		t.Fatalf("大文本应压成 zstd, 实际 codec=%q", codec)
	}
	if stored >= len(long) {
		t.Fatalf("压缩后 %d 字节不小于原文 %d", stored, len(long))
	}
	got, err := db.BlobText(id)
	if err != nil {
		t.Fatal(err)
	}
	if got != long {
		t.Fatalf("读回内容不一致: %d vs %d 字节", len(got), len(long))
	}

	// 短文本不压缩（1 条 small；它没超过 InlineMax 所以本来就不外置，这里直接验 encodeBlob）
	if c, data := encodeBlob([]byte(small)); c != "none" || string(data) != small {
		t.Fatalf("短文本不该压缩: codec=%q", c)
	}
	// 老库的 codec='none' 行仍可读（blob 表对 events 有外键，先插一条真事件）
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 3, TS: 3, Role: "tool", Kind: "tool_result", Text: strings.Repeat("旧格式", 200), ToolName: "bash"}}); err != nil {
		t.Fatal(err)
	}
	var legacy int64
	if err := db.R().QueryRow(`SELECT MAX(event_id) FROM event_blobs`).Scan(&legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE event_blobs SET codec='none', data=? WHERE event_id=?`, []byte("旧格式原文"), legacy); err != nil {
		t.Fatal(err)
	}
	if got, err := db.BlobText(legacy); err != nil || got != "旧格式原文" {
		t.Fatalf("codec=none 读回失败: %q, %v", got, err)
	}
	if _, err := db.BlobText(12345); err == nil {
		t.Fatal("不存在的事件应报错")
	}
}

// TestEmptyTextEventsDropped 空文本事件不落库。
// 原因：ux_events_hash 是**全局唯一**，两个不同会话的空文本事件 hash 相同 →
// 第二条被 INSERT OR IGNORE 吞掉，看起来像"事件挂到了别的会话名下"（fuzz 挖出来的）。
func TestEmptyTextEventsDropped(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	mustSession(t, db, "s2")

	n, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "assistant", Kind: "tool_call", Text: "", ToolName: "bash"},
		{SessionID: "s1", TurnIdx: 2, TS: 2, Role: "assistant", Kind: "tool_call", Text: "   \n\t", ToolName: "grep"},
		{SessionID: "s2", TurnIdx: 1, TS: 1, Role: "assistant", Kind: "turn", Text: "正经内容"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("只该写入 1 条正经事件, 实际 %d", n)
	}
	var ev int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&ev); err != nil {
		t.Fatal(err)
	}
	if ev != 1 {
		t.Fatalf("库内事件数 = %d, 期望 1（空文本那两条应被丢掉）", ev)
	}
	if n, err := db.InsertEvents([]EventRow{{SessionID: "s2", TurnIdx: 2, TS: 2, Role: "tool", Kind: "tool_result", Text: "  "}}); err != nil || n != 0 {
		t.Fatalf("全空批次应 0 新增: n=%d err=%v", n, err)
	}
}

// TestHashDedupPerSession 去重键是 (会话, 内容哈希)：
//   - 同一会话里同一段文本重复出现 → 只留一条（重复索引幂等）
//   - 不同会话里同一段文本 → 必须各留一条（全局唯一会丢跨会话重复的报错原文，
//     真机实测丢了 10,326 条 = 6.3%，见 docs/bench-tuning.md §19）
func TestHashDedupPerSession(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	mustSession(t, db, "s2")

	const same = "Command timed out after 600 seconds"
	n, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "tool", Kind: "tool_result", Text: same},
		{SessionID: "s1", TurnIdx: 2, TS: 2, Role: "tool", Kind: "tool_result", Text: same}, // 同会话重复 → 丢
		{SessionID: "s2", TurnIdx: 1, TS: 3, Role: "tool", Kind: "tool_result", Text: same}, // 跨会话 → 留
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("新增 %d 条, 期望 2（同会话重复被去重，跨会话保留）", n)
	}
	var total int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE text = ?`, same).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("库里该文本 %d 条, 期望 2", total)
	}
	var sessions int
	if err := db.R().QueryRow(`SELECT COUNT(DISTINCT session_id) FROM events WHERE text = ?`, same).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 2 {
		t.Fatalf("该文本只落在 %d 个会话里, 期望 2", sessions)
	}
	// 再写一遍同一批：同会话同哈希仍然幂等
	if n, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "tool", Kind: "tool_result", Text: same}}); err != nil || n != 0 {
		t.Fatalf("重复写入应 0 新增: n=%d err=%v", n, err)
	}
}

// TestSessionFiles 会话碰过的文件从 events.path 现算（不再有 files_json 那一列的影子）。
//
// 以前 `sessions show` 的文件列表读 sessions.files_json，而那一列从没被写过 ——
// 于是它永远显示空，且没人发现。这条守的是"数据只有一份"。
func TestSessionFiles(t *testing.T) {
	db, err := Open(t.TempDir() + "/mnemo.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", Project: "/p", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]EventRow{
		{SessionID: "s1", TurnIdx: 1, TS: 1, Role: "assistant", Kind: "edit", Path: "/p/a.go", Text: "改 a"},
		{SessionID: "s1", TurnIdx: 2, TS: 2, Role: "assistant", Kind: "edit", Path: "/p/b.go", Text: "改 b"},
		{SessionID: "s1", TurnIdx: 3, TS: 3, Role: "assistant", Kind: "edit", Path: "/p/a.go", Text: "又改 a"},
		{SessionID: "s1", TurnIdx: 4, TS: 4, Role: "assistant", Kind: "turn", Text: "没有路径"},
	}); err != nil {
		t.Fatal(err)
	}
	files, err := db.SessionFiles("s1", 10)
	if err != nil {
		t.Fatal(err)
	}
	// 去重 + 最近出现的在前（a.go 最后被碰到）
	if len(files) != 2 || files[0] != "/p/a.go" || files[1] != "/p/b.go" {
		t.Fatalf("文件列表不对：%v", files)
	}
}

package store

import (
	"os"
	"path/filepath"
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
			VALUES(?1,'inject','沙箱构建',1,80,5,?2)`, NowMS(), "s-abc,note:"+itoa64(id)); err != nil {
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
	if _, err := db.PromoteNotes(map[int64]int{accepted: 99}, 3); err != nil {
		t.Fatal(err)
	}
	if prov, _ := db.ListNotes("", "", "provisional", 10); len(prov) != 0 {
		t.Fatalf("provisional 应已清空：%d", len(prov))
	}
}

// itoa64 测试内的整数格式化（避免为一处引 strconv）。
func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

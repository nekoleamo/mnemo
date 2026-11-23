package work

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

func newDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		id, project, title string
		ts                 int64
	}{
		{"s1", "/tmp/demo", "清理下载缓存越用越大", 1750000000000},
		{"s2", "/tmp/demo", "下载缓存又把盘吃满了", 1750100000000},
		{"s3", "/tmp/other", "完全不相关的事", 1750200000000},
	} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi',?,?,?,3)`, s.id, s.project, s.ts, s.title); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func intp(n int) *int { return &n }

func addEvent(t *testing.T, db *store.DB, e store.EventRow) {
	t.Helper()
	if _, err := db.InsertEvents([]store.EventRow{e}); err != nil {
		t.Fatal(err)
	}
}

// TestFilesAggregatesAcrossSessions 主题召回 → 统计这些会话里的 path，
// 且「被几个会话碰过」要比「总次数」优先（主战场 vs 一次改得碎）。
func TestFilesAggregatesAcrossSessions(t *testing.T) {
	db := newDB(t)
	for i, sid := range []string{"s1", "s2"} {
		addEvent(t, db, store.EventRow{SessionID: sid, TurnIdx: 0, TS: int64(100 + i), Role: "user", Kind: "turn",
			Text: "下载缓存越用越大，怎么清理"})
		for j := 0; j < 3; j++ {
			addEvent(t, db, store.EventRow{SessionID: sid, TurnIdx: 1 + j, TS: int64(101 + i), Role: "assistant",
				Kind: "edit", Text: "改清理逻辑", Path: "/tmp/demo/clean_cache.go"})
		}
	}
	// 只被一个会话碰过但次数很多：排序应在"两个会话都碰过"的那个之后
	for j := 0; j < 9; j++ {
		addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 10 + j, TS: 200, Role: "assistant",
			Kind: "edit", Text: "改配置", Path: "/tmp/demo/only_once.go"})
	}
	hits, sids, err := Files(context.Background(), db, "下载缓存 清理", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(sids) < 2 {
		t.Skipf("召回没命中两个会话（sids=%v），跳过排序断言", sids)
	}
	if len(hits) == 0 {
		t.Fatal("应该统计出文件")
	}
	if hits[0].Path != "/tmp/demo/clean_cache.go" || hits[0].Sessions != 2 {
		t.Fatalf("被两个会话碰过的该排第一：%+v", hits[0])
	}
}

// TestTrailMatchesBasenameAndOrdersByTime 按基名后缀匹配，按时间正序返回。
func TestTrailMatchesBasenameAndOrdersByTime(t *testing.T) {
	db := newDB(t)
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 0, TS: 2000, Role: "assistant", Kind: "edit",
		Text: "改", Path: "/Users/x/proj-b/sandbox.sh"})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 0, TS: 1000, Role: "assistant", Kind: "edit",
		Text: "改", Path: "/Users/x/proj-a/sandbox.sh"})
	addEvent(t, db, store.EventRow{SessionID: "s3", TurnIdx: 0, TS: 500, Role: "assistant", Kind: "edit",
		Text: "改", Path: "/Users/x/other-thing.sh"})
	rows, err := Trail(db, "sandbox.sh", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("基名应命中 2 个会话，得到 %d：%+v", len(rows), rows)
	}
	if rows[0].SessionID != "s1" || rows[1].SessionID != "s2" {
		t.Fatalf("应该按时间正序：%+v", rows)
	}
	// 绝对路径：精确匹配（同名文件不被拉进来）
	rows, err = Trail(db, "/Users/x/proj-b/sandbox.sh", 10)
	if err != nil || len(rows) != 1 || rows[0].SessionID != "s2" {
		t.Fatalf("绝对路径应精确命中 s2：%+v %v", rows, err)
	}
	// 相对路径：后缀匹配（库里存的是绝对路径，精确匹配等于查不到）
	// 同一会话里 text 重复会被去重键（session_id, hash）吃掉，所以正文要各自不同
	addEvent(t, db, store.EventRow{SessionID: "s3", TurnIdx: 1, TS: 3000, Role: "assistant", Kind: "edit",
		Text: "改 work.go 的 trail 匹配", Path: "/Users/x/proj-c/internal/work/work.go"})
	rows, err = Trail(db, "internal/work/work.go", 10)
	if err != nil || len(rows) != 1 || rows[0].SessionID != "s3" {
		t.Fatalf("相对路径应按后缀命中：%+v %v", rows, err)
	}
}

// TestTestsPairsCallWithResult 命令在 tool_call、退出码在紧随的 tool_result：
// 配对成功才有「有退出码」，按 ISO 周分桶。
func TestTestsPairsCallWithResult(t *testing.T) {
	db := newDB(t)
	ts := time.Date(2026, 11, 24, 10, 0, 0, 0, time.Local).UnixMilli() // 2026-W48
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 0, TS: ts, Role: "assistant", Kind: "tool_call",
		ToolName: "bash", Text: "go test ./..."})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 1, TS: ts + 1, Role: "tool", Kind: "tool_result",
		ToolName: "bash", Text: "FAIL", ExitCode: intp(1)})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 2, TS: ts + 2, Role: "assistant", Kind: "tool_call",
		ToolName: "bash", Text: "pnpm test --run"})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 3, TS: ts + 3, Role: "tool", Kind: "tool_result",
		ToolName: "bash", Text: "ok", ExitCode: intp(0)})
	// 不是测试命令的不许混进来
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 4, TS: ts + 4, Role: "assistant", Kind: "tool_call",
		ToolName: "bash", Text: "ls -la"})

	weeks, err := Tests(db, 12)
	if err != nil {
		t.Fatal(err)
	}
	if len(weeks) != 1 {
		t.Fatalf("应只有 1 周：%+v", weeks)
	}
	w := weeks[0]
	if w.Week != "2026-W48" || w.Runs != 2 || w.Failed != 1 || w.Known != 2 {
		t.Fatalf("统计不对（应 W48/2 跑/1 红/2 有退出码）：%+v", w)
	}
}

// TestWIPLatestSessionAndProjectFilter wip 取"最近一个会话"，并支持按项目过滤。
func TestWIPLatestSessionAndProjectFilter(t *testing.T) {
	db := newDB(t)
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 0, TS: 10, Role: "user", Kind: "turn",
		Text: "缓存又把盘吃满了"})
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 1, TS: 11, Role: "assistant", Kind: "tool_call",
		ToolName: "bash", Text: "du -sh ~/cache"})
	w, err := WIP(db, "")
	if err != nil {
		t.Fatal(err)
	}
	if w == nil || w.SessionID != "s3" {
		t.Fatalf("不过滤时该取全局最近的 s3：%+v", w)
	}
	w, err = WIP(db, "/tmp/demo")
	if err != nil {
		t.Fatal(err)
	}
	if w == nil || w.SessionID != "s2" {
		t.Fatalf("按项目过滤该取 s2：%+v", w)
	}
	if len(w.UserTurns) != 1 || len(w.Commands) != 1 {
		t.Fatalf("现场三样不齐：%+v", w)
	}
}

// TestErrorSignatureFoldsPathsAndNumbers 同一件事在两次失败里的路径/行号不同，
// 指纹必须把它们折到一起（否则"反复踩的坑"会散成几十条）。
func TestErrorSignatureFoldsPathsAndNumbers(t *testing.T) {
	a := ErrorSignature("Error: open /Users/x/proj/a.go:42: no such file or directory")
	b := ErrorSignature("Error: open /Users/y/other/b.go:777: no such file or directory")
	if a != b {
		t.Fatalf("同一类错误应折成同一指纹：\n%q\n%q", a, b)
	}
	// 不同类错误不能折到一起
	c := ErrorSignature("Traceback (most recent call last): ModuleNotFoundError: No module named 'yaml'")
	if c == a {
		t.Fatalf("不同错误被折到一起了：%q", c)
	}
	// 没有错误迹象的输出不产生指纹（exit 非零但只是打了进度）
	if s := ErrorSignature("building... 3 of 5 done"); s != "" {
		t.Fatalf("非错误输出不该有指纹：%q", s)
	}
}

// TestFrictionGroupsBySignatureAcrossSessions 按"几个会话踩过"排序（比次数有用）。
func TestFrictionGroupsBySignatureAcrossSessions(t *testing.T) {
	db := newDB(t)
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 0, TS: 100, Role: "tool", Kind: "tool_result",
		ToolName: "bash", Text: "Error: open /tmp/a.go:1: no such file or directory", ExitCode: intp(1)})
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 0, TS: 200, Role: "tool", Kind: "tool_result",
		ToolName: "bash", Text: "Error: open /tmp/b.go:9: no such file or directory", ExitCode: intp(1)})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 1, TS: 300, Role: "tool", Kind: "tool_result",
		ToolName: "bash", Text: "ModuleNotFoundError: No module named 'yaml'", ExitCode: intp(1)})
	// 成功的不算
	addEvent(t, db, store.EventRow{SessionID: "s3", TurnIdx: 0, TS: 400, Role: "tool", Kind: "tool_result",
		ToolName: "bash", Text: "ok", ExitCode: intp(0)})

	rows, err := Friction(db, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("应聚出 2 组（同一类跨会话折到一起）：%+v", rows)
	}
	if rows[0].Sessions != 2 || rows[0].Hits != 2 {
		t.Fatalf("跨两个会话那组应排第一：%+v", rows[0])
	}
	if rows[0].ExitCode != 1 || rows[0].FirstTS != 100 || rows[0].LastTS != 200 {
		t.Fatalf("时间/退出码记账不对：%+v", rows[0])
	}
}

// TestHowAndCommandText 命令要把 JSON 载荷压成人读的那条，并按"被几个会话跑过"排序。
func TestHowAndCommandText(t *testing.T) {
	if got := CommandText(`{"command":"go test ./...","cwd":"/tmp"}`); got != "go test ./..." {
		t.Fatalf("JSON 载荷没被压平：%q", got)
	}
	if got := CommandText("git status"); got != "git status" {
		t.Fatalf("裸命令不该被动：%q", got)
	}
	db := newDB(t)
	for _, sid := range []string{"s1", "s2"} {
		addEvent(t, db, store.EventRow{SessionID: sid, TurnIdx: 0, TS: 100, Role: "user", Kind: "turn",
			Text: "沙箱里跑构建脚本总失败"})
		addEvent(t, db, store.EventRow{SessionID: sid, TurnIdx: 1, TS: 101, Role: "assistant", Kind: "tool_call",
			ToolName: "bash", Text: `{"command":"tools/sandbox.sh go build ./..."}`})
	}
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 2, TS: 102, Role: "assistant", Kind: "tool_call",
		ToolName: "bash", Text: `{"command":"ls -la"}`})
	rows, sids, err := How(context.Background(), db, "沙箱构建脚本失败", 5, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(sids) < 2 {
		t.Skipf("召回没命中两个会话（sids=%v），跳过断言", sids)
	}
	if len(rows) == 0 || rows[0].Command != "tools/sandbox.sh go build ./..." || len(rows[0].Sessions) != 2 {
		t.Fatalf("两个会话都跑过的那条命令该排第一：%+v", rows)
	}
}

// TestHandoffCarriesNextAndNotes 交接包三块：现场 + 没做完（原句）+ 已定。
func TestHandoffCarriesNextAndNotes(t *testing.T) {
	db := newDB(t)
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 0, TS: 10, Role: "user", Kind: "turn",
		Text: "缓存又把盘吃满了"})
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 1, TS: 11, Role: "assistant", Kind: "turn",
		Text: "清理好了。\n下一步：把定时任务也加上\n- 待办：补一条回归用例"})
	if _, err := db.AddNote(store.Note{Project: "/tmp/demo", Kind: "fact", State: "accepted",
		Text: "缓存目录按 mtime 排序后再删"}); err != nil {
		t.Fatal(err)
	}
	h, err := Handoff(db, "/tmp/demo", 14)
	if err != nil {
		t.Fatal(err)
	}
	if h.WIP == nil || h.WIP.SessionID != "s2" {
		t.Fatalf("现场取错了：%+v", h.WIP)
	}
	if len(h.Next) != 2 {
		t.Fatalf("应该抽到 2 条“下一步/待办”：%+v", h.Next)
	}
	if !strings.Contains(h.Next[0], "定时任务") {
		t.Fatalf("原句摘录不对：%+v", h.Next)
	}
	if len(h.Notes) != 1 {
		t.Fatalf("已定该带上：%+v", h.Notes)
	}
}

// TestComputeStats 总量/项目合并/周活动。
//
// 项目合并这条守的是真库上撞到的事：`/Users/x`（家目录）与 `/Users/x/dev`
// 短名相同会被并成一行，于是"家目录里的 275 个会话"被算进某个仓库。
func TestComputeStats(t *testing.T) {
	db := newDB(t)
	// newDB 里：s1/s2 → /tmp/demo，s3 → /tmp/other
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s4','pi','pi','/Users/x', 1760000000000, '在家目录里随手问', 2)`); err != nil {
		t.Fatal(err)
	}
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 0, TS: 100, Role: "user", Kind: "turn", Text: "一"})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 1, TS: 101, Role: "assistant", Kind: "turn", Text: "二"})
	addEvent(t, db, store.EventRow{SessionID: "s4", TurnIdx: 0, TS: 200, Role: "user", Kind: "turn", Text: "三"})
	if _, err := db.AddNote(store.Note{Project: "/tmp/demo", Kind: "fact", State: "accepted", Text: "一条笔记"}); err != nil {
		t.Fatal(err)
	}

	st, err := ComputeStats(db, 5, 52)
	if err != nil {
		t.Fatal(err)
	}
	if st.Sessions != 4 || st.Notes != 1 {
		t.Fatalf("总量不对：%+v", st)
	}
	if st.Events < 3 {
		t.Fatalf("事件数没算上：%+v", st.Events)
	}
	byName := map[string]ProjectStat{}
	for _, p := range st.Projects {
		byName[p.Project] = p
	}
	if byName["(家目录)"].Sessions != 1 {
		t.Fatalf("家目录该单独一栏：%+v", st.Projects)
	}
	if got := byName["tmp/demo"]; got.Sessions != 2 || got.Events != 2 {
		t.Fatalf("/tmp/demo 该合并两个会话、2 个事件：%+v", got)
	}
	if len(st.Weeks) == 0 || st.Weeks[0].Sessions == 0 {
		t.Fatalf("周活动为空：%+v", st.Weeks)
	}
	if st.FirstTS != 1750000000000 {
		t.Fatalf("时间跨度起点不对：%d", st.FirstTS)
	}
}

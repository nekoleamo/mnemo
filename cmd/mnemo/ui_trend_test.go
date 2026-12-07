package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// M3 尾巴：评测趋势（/trend、/api/trend）的用例。
//
// 钉四件事：
//  1. 落库成绩的"过期"判定与 doctor 同一份（要真出现在页面上，别只在体检里说）；
//  2. 趋势文件缺失/有坏行时页面不 500（它是追加写的弱结构文件）；
//  3. 火花线只认 "a/b/c" 三元组，别把半截行画成走势；
//  4. 界面不跑评测（跑一次是"触发长任务"，另立确认页）。

// writeBench 往库里写一条"合计"成绩（相当于跑过一次 bench eval --save）。
func writeBench(t *testing.T, dbPath, set, tier string, hit1, n, sessionsAt int) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	rows := []store.BenchResult{{Kind: "合计", N: n, Hit1: hit1, Hit3: hit1 + 1, Hit8: n, MRR: 0.8, P50MS: 12, P95MS: 40}}
	if err := db.SaveBenchResults(set, tier, "", rows, sessionsAt, store.BenchProvenance{Version: "test-build", Commit: "test"}); err != nil {
		t.Fatalf("SaveBenchResults: %v", err)
	}
}

// TestUITrendEmpty 没跑过评测、也没有趋势文件：页面要 200 并说清楚怎么开始。
func TestUITrendEmpty(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir()) // 别读开发机上真实的 ~/.mnemo/trend/bench.jsonl
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/trend", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("/trend 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"评测趋势", "库里没有落库成绩", "bench eval", "还没有历史趋势"} {
		if !strings.Contains(body, want) {
			t.Fatalf("页面缺 %q：\n%s", want, body)
		}
	}
	if strings.Contains(body, "setInterval") {
		t.Fatal("趋势页不该有 JS 轮询（界面不跑评测）")
	}

	rec = doUI(t, h, "GET", "/api/trend", uiTestHost)
	var vm uiTrend
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/trend 不是 JSON: %v", err)
	}
	if vm.Rows == nil || vm.Sparks == nil || vm.History == nil {
		t.Fatalf("三个列表都应是 []（脚本要能直接 range）：%+v", vm)
	}
}

// TestAPITrendVerdict 过期判定：语料变了报 gap、太旧报 age、都对就 ok。
//
// 口径必须与 `mnemo doctor` 一致（同一份 benchScore.Stale）——
// 否则会出现"体检说过期、页面上还是绿的"，那种分叉最难查。
func TestAPITrendVerdict(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	s := newTestUI(t)

	// fixture 只有 1 个会话，"语料涨超 10%"凑不出来，先补 9 个（只填 NOT NULL 列）
	db0, err := store.Open(s.dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var sourceID string
	if err := db0.R().QueryRow(`SELECT id FROM sources LIMIT 1`).Scan(&sourceID); err != nil {
		t.Fatalf("读 sources: %v", err)
	}
	for i := 0; i < 9; i++ {
		if _, err := db0.W().Exec(`INSERT INTO sessions (id, source_id, harness, project, started_at)
			VALUES (?, ?, 'pi', '/tmp/proj', ?)`, "fill"+strconv.Itoa(i), sourceID, 1789000000000-int64(i)); err != nil {
			t.Fatalf("补会话: %v", err)
		}
	}
	db0.Close()

	var total int
	if err := s.db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&total); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	writeBench(t, s.dbPath, "bench/golden/needles-950.jsonl", "base", 8, 10, total) // ok
	writeBench(t, s.dbPath, "bench/golden/paraphrase-60.jsonl", "pro", 5, 10, 2)    // 跑时 2 个、现在 10 个 → 涨 400% → gap
	writeBench(t, s.dbPath, "bench/golden/xling-69.jsonl", "base", 7, 10, total)    // 下面改成很早以前 → age
	db, err := store.Open(s.dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour).UnixMilli()
	if _, err := db.W().Exec(`UPDATE bench_results SET created_at = ? WHERE set_path LIKE '%xling-69%'`, old); err != nil {
		t.Fatalf("改 created_at: %v", err)
	}
	db.Close()

	rec := doUI(t, s.routes(), "GET", "/api/trend", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("api/trend 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var vm uiTrend
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/trend 不是 JSON: %v", err)
	}
	byName := map[string]uiTrendRow{}
	for _, r := range vm.Rows {
		byName[r.Name] = r
	}
	if got := byName["needles-950.jsonl[base]"]; got.Level != "" {
		t.Fatalf("语料没变、刚跑过，应判可用，实际 %q（%s）", got.Level, got.Note)
	}
	if got := byName["paraphrase-60.jsonl[pro]"]; got.Level != "gap" {
		t.Fatalf("会话数翻倍应判 gap，实际 %q（%s）", got.Level, got.Note)
	}
	if got := byName["xling-69.jsonl[base]"]; got.Level != "age" {
		t.Fatalf("30 天前跑过应判 age，实际 %q（%s）", got.Level, got.Note)
	}
	if !strings.Contains(byName["xling-69.jsonl[base]"].Note, "bench eval") {
		t.Fatalf("过期原因里要带重跑命令：%s", byName["xling-69.jsonl[base]"].Note)
	}
}

// TestUITrendHistory 趋势文件：坏行跳过、只认成绩三元组、base/pro 各画一条走势。
func TestUITrendHistory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MNEMO_HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, "trend"), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"at":"2026-11-24T10:00","set":"needles-950.jsonl","tier":"base","score":"10/11/12","n":950,"mrr":0.62,"sessions":420}`,
		`{"at":"2026-11-25T10:00","set":"needles-950.jsonl","tier":"base","score":"9/11/12","n":950,"mrr":0.61,"sessions":460}`,
		`这一行是坏的（手写了半截）`,
		`{"at":"2026-11-26T10:00","set":"needles-950.jsonl","tier":"pro","score":"8/10/12","n":950,"mrr":0.6,"sessions":500}`,
		`{"at":"2026-11-26T11:00","set":"en-80.jsonl","tier":"pro","score":"0.86","n":80,"mrr":0.7,"sessions":500}`,
	}
	path := filepath.Join(dir, "trend", "bench.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newTestUI(t)
	rec := doUI(t, s.routes(), "GET", "/api/trend", uiTestHost)
	var vm uiTrend
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/trend 不是 JSON: %v\n%s", err, rec.Body.String())
	}
	if len(vm.History) != 4 {
		t.Fatalf("四行有效趋势，实际 %d：%+v", len(vm.History), vm.History)
	}
	if vm.History[0].At != "2026-11-26T11:00" {
		t.Fatalf("新的应在最前（最近发生了什么），实际 %q", vm.History[0].At)
	}
	if !strings.Contains(vm.HistoryNote, "1 行解析失败") {
		t.Fatalf("坏行要计数并说明，实际 %q", vm.HistoryNote)
	}

	sparks := map[string]uiTrendSpark{}
	for _, sp := range vm.Sparks {
		sparks[sp.Name] = sp
	}
	needles, ok := sparks["needles-950.jsonl"]
	if !ok {
		t.Fatalf("needles-950 应该有走势：%+v", vm.Sparks)
	}
	// base 两点 10→9：整体向下
	rb := []rune(needles.BaseSpark)
	if len(rb) != 2 || rb[0] <= rb[1] {
		t.Fatalf("base 走势应是 2 点且整体向下，实际 %q", needles.BaseSpark)
	}
	if needles.BaseLast != "9/11/12" {
		t.Fatalf("base 最新值应是最后一行的三元组，实际 %q", needles.BaseLast)
	}
	if needles.ProLast != "8/10/12" || needles.Points != 2 {
		t.Fatalf("pro 走势只有一行、点数取两列最大：%+v", needles)
	}
	// 不是 "a/b/c" 的值（旧脚本混进来的评委分）不该被画成走势
	if _, bad := sparks["en-80.jsonl"]; bad {
		t.Fatal("非三元组的 score 不该进火花线")
	}
}

// TestSparkText 火花线的退化情况：空 → 空串；全相等 → 一律中间档（别假造波动）。
func TestSparkText(t *testing.T) {
	if got := sparkText(nil); got != "" {
		t.Fatalf("空序列应是空串，实际 %q", got)
	}
	flat := sparkText([]float64{5, 5, 5})
	if r := []rune(flat); len(r) != 3 || r[0] != r[1] || r[1] != r[2] {
		t.Fatalf("全相等应画成平的，实际 %q", flat)
	}
	up := []rune(sparkText([]float64{1, 2, 3, 4, 5, 6, 7, 8}))
	if len(up) != 8 || up[0] != sparkBlocks[0] || up[7] != sparkBlocks[len(sparkBlocks)-1] {
		t.Fatalf("单调上升应从 ▁ 画到 █，实际 %q", string(up))
	}
}

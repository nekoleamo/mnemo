package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 「跑一次 bench」的用例（方案 §4）。
//
// 三条底线，一条都不能松：
//   - 白名单：只收 bench/golden/*.jsonl 的 basename，界面传路径一律拒；
//   - 防重：正在跑的 15 分钟里再点只给回执，不再 spawn；
//   - 状态：完成/失败不靠子进程汇报，靠"bench_results 有没有更新的成绩"。

// benchSandbox 造一个只有 bench/golden/needles-950.jsonl 的工作目录并切过去。
//
// 白名单是按**当前工作目录**解析的（与命令行同一个相对口径），所以这里必须换目录，
// 不能靠仓库里真实的评测集（那些文件别人克隆下来可能没有）。
func benchSandbox(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, uiBenchSetDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, uiBenchSetDir, "needles-950.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
}

// fakeSpawn 把真 spawn 换成计数器（真 spawn 会 exec 测试二进制自己）。
func fakeSpawn(t *testing.T, ok bool) *[]string {
	t.Helper()
	calls := &[]string{}
	spawnBenchFn = func(args ...string) bool {
		*calls = append(*calls, strings.Join(args, " "))
		return ok
	}
	t.Cleanup(func() { spawnBenchFn = spawnSelf })
	return calls
}

// TestUIBenchRunConfirm 确认页要写清套集、档位来源与"只影响本机成绩"。
func TestUIBenchRunConfirm(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	t.Setenv("MNEMO_TIER", "")
	benchSandbox(t)
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/trend/run/confirm?set=needles-950.jsonl", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("确认页应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"needles-950", "bench auto", "冻结一份快照", "档位跟着界面进程走", `action="/trend/run"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("确认页缺 %q：\n%s", want, body)
		}
	}
	// 白名单外（含路径穿越）→ 404，而不是"试着跑一下"
	for _, bad := range []string{"../../etc/passwd", "nope.jsonl", ""} {
		if rec := doUI(t, h, "GET", "/trend/run/confirm?set="+bad, uiTestHost); rec.Code != 404 {
			t.Fatalf("白名单外 %q 应 404，实际 %d", bad, rec.Code)
		}
	}
}

// TestUIBenchRunSpawnsOnce 正常触发一次；正在跑时的第二次只给回执，不再 spawn。
func TestUIBenchRunSpawnsOnce(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	benchSandbox(t)
	calls := fakeSpawn(t, true)
	s := newTestUI(t)
	h := s.routes()

	rec := uiPost(t, h, "/trend/run", s.token, map[string][]string{"set": {"needles-950.jsonl"}}, nil)
	if rec.Code != 303 {
		t.Fatalf("触发应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "ok=bench-start") {
		t.Fatalf("回执应是 bench-start，实际 %q", loc)
	}
	if len(*calls) != 1 {
		t.Fatalf("应 spawn 一次，实际 %d：%v", len(*calls), *calls)
	}
	// 参数从白名单拼出：必须走 `bench auto`（活库上直接 eval 会被守门拒掉）
	got := (*calls)[0]
	for _, want := range []string{"bench auto", "--set", "needles-950.jsonl", s.dbPath} {
		if !strings.Contains(got, want) {
			t.Fatalf("spawn 参数缺 %q：%s", want, got)
		}
	}
	job := benchJobOf(t, s.dbPath)
	if job.At == 0 || filepath.Base(job.Set) != "needles-950.jsonl" || !filepath.IsAbs(job.Set) {
		t.Fatalf("meta 里应记开始时间与绝对路径，实际 %+v", job)
	}

	// 页面：正在跑 + 已用秒数
	page := doUI(t, h, "GET", "/trend", uiTestHost).Body.String()
	if !strings.Contains(page, "正在跑") {
		t.Fatalf("页面应显示正在跑：\n%s", page)
	}

	// 再点一次：只回执，不再 spawn
	rec = uiPost(t, h, "/trend/run", s.token, map[string][]string{"set": {"needles-950.jsonl"}}, nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "ok=bench-busy") {
		t.Fatalf("重复触发应回执 bench-busy，实际 %q", loc)
	}
	if len(*calls) != 1 {
		t.Fatalf("正在跑时不该再 spawn，实际 %d 次", len(*calls))
	}
}

// TestUIBenchRunWhitelistRejects 界面传路径一律拒（白名单只认 basename）。
func TestUIBenchRunWhitelistRejects(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	benchSandbox(t)
	calls := fakeSpawn(t, true)
	s := newTestUI(t)
	h := s.routes()

	for _, bad := range []string{"../../etc/passwd", "/etc/passwd", "queries-v2.jsonl", ""} {
		rec := uiPost(t, h, "/trend/run", s.token, map[string][]string{"set": {bad}}, nil)
		if rec.Code != 400 {
			t.Fatalf("%q 应 400，实际 %d：%s", bad, rec.Code, rec.Body.String())
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("白名单外一次都不该 spawn，实际 %d 次：%v", len(*calls), *calls)
	}
	if job := benchJobOf(t, s.dbPath); job.At != 0 {
		t.Fatalf("被拒的触发不该写 meta：%+v", job)
	}
}

// TestUIBenchStateDoneAndStuck 完成判定：有新成绩 → done；等太久没成绩 → stuck。
func TestUIBenchStateDoneAndStuck(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	benchSandbox(t)
	s := newTestUI(t)
	h := s.routes()

	job := uiBenchJob{At: time.Now().UnixMilli(), Set: filepath.Join(mustWd(t), uiBenchSetDir, "needles-950.jsonl")}
	setBenchJob(t, s.dbPath, job)

	vm := trendOf(t, h)
	if vm.BenchKind != "running" {
		t.Fatalf("刚触发应是 running，实际 %q（%s）", vm.BenchKind, vm.BenchNote)
	}

	// 写一条比开始时间更新的成绩 → done
	writeBench(t, s.dbPath, job.Set, "base", 9, 10, 1)
	if err := setBenchCreatedAt(t, s.dbPath, job.Set, job.At+time.Second.Milliseconds()); err != nil {
		t.Fatalf("改 created_at: %v", err)
	}
	vm = trendOf(t, h)
	if vm.BenchKind != "done" {
		t.Fatalf("有新成绩应判 done，实际 %q（%s）", vm.BenchKind, vm.BenchNote)
	}

	// 换成"16 分钟前开始、且没有更新的成绩" → stuck（先把刚写的成绩删掉，
	// 否则它比新的开始时间还新，会被正确判成 done）
	if err := dropBenchRows(t, s.dbPath); err != nil {
		t.Fatalf("清 bench_results: %v", err)
	}
	setBenchJob(t, s.dbPath, uiBenchJob{At: time.Now().Add(-16 * time.Minute).UnixMilli(), Set: job.Set})
	vm = trendOf(t, h)
	if vm.BenchKind != "stuck" {
		t.Fatalf("超过 15 分钟没成绩应判 stuck，实际 %q（%s）", vm.BenchKind, vm.BenchNote)
	}
}

// ---------- 小工具 ----------

// trendOf 取一次 /api/trend（与页面同一个 view-model，省得解析 HTML）。
func trendOf(t *testing.T, h http.Handler) uiTrend {
	t.Helper()
	rec := doUI(t, h, "GET", "/api/trend", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("api/trend 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var vm uiTrend
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/trend 不是 JSON: %v", err)
	}
	return vm
}

func benchJobOf(t *testing.T, dbPath string) uiBenchJob {
	t.Helper()
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()
	return loadBenchJob(db)
}

func setBenchJob(t *testing.T, dbPath string, job uiBenchJob) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	raw, _ := json.Marshal(job)
	if err := db.MetaSet(metaUIBench, string(raw)); err != nil {
		t.Fatalf("写 meta: %v", err)
	}
}

func setBenchCreatedAt(t *testing.T, dbPath, set string, at int64) error {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.W().Exec(`UPDATE bench_results SET created_at = ? WHERE set_path = ?`, at, set)
	return err
}

func dropBenchRows(t *testing.T, dbPath string) error {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.W().Exec(`DELETE FROM bench_results`)
	return err
}

func mustWd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}

// TestUIBenchAutoRefresh 评测进行中时 /trend 自己定时刷新（不引 JS 轮询）；
// 没有在跑时不能带这个 meta —— 否则空页面也会每 15 秒刷一次，白耗。
func TestUIBenchAutoRefresh(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	benchSandbox(t)
	fakeSpawn(t, true)
	s := newTestUI(t)
	h := s.routes()

	// 空闲：不该有 meta refresh
	if body := doUI(t, h, "GET", "/trend", uiTestHost).Body.String(); strings.Contains(body, `http-equiv="refresh"`) {
		t.Fatalf("没在跑评测时不该自动刷新：\n%.300s", body)
	}

	// 触发一次 → 页面应带 meta refresh，且间隔是 uiBenchRefreshSeconds
	if rec := uiPost(t, h, "/trend/run", s.token, map[string][]string{"set": {"needles-950.jsonl"}}, nil); rec.Code != 303 {
		t.Fatalf("触发应 303，实际 %d", rec.Code)
	}
	body := doUI(t, h, "GET", "/trend", uiTestHost).Body.String()
	want := fmt.Sprintf(`http-equiv="refresh" content="%d"`, uiBenchRefreshSeconds)
	if !strings.Contains(body, want) {
		t.Fatalf("跑起来后应自动刷新（缺 %q）：\n%.400s", want, body)
	}

	// 跑完（落了新成绩）→ 不再刷
	job := benchJobOf(t, s.dbPath)
	writeBench(t, s.dbPath, job.Set, "base", 9, 10, 1)
	if err := setBenchCreatedAt(t, s.dbPath, job.Set, job.At+1000); err != nil {
		t.Fatalf("改 created_at: %v", err)
	}
	if body := doUI(t, h, "GET", "/trend", uiTestHost).Body.String(); strings.Contains(body, `http-equiv="refresh"`) {
		t.Fatalf("跑完之后不该继续刷新：\n%.300s", body)
	}
}

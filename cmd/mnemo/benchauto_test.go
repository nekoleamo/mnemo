package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestPruneBenchSnapshotsKeepsOtherFamilyAndReferenced 清理有两条硬边界（2026-12-08 审查 high）：
//
//  1. 只碰自己的文件名族 `bench-auto-*.db`（**不以 mnemo- 开头**）：周任务的清理是
//     `find -name 'mnemo-*.db' -mtime +7`，只要名字落进那个 glob，被引用的快照过 7 天
//     照样会被它删掉（第一版用 `mnemo-auto-` 就踩了这条）。
//  2. 被 bench_results 引用的快照一律不删：db_snapshot 指着它，删了地板行就指向空气。
func TestPruneBenchSnapshotsKeepsOtherFamilyAndReferenced(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p+".snapshot", []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	weekly := mk("mnemo-20261201-000000-1.db") // 周任务族：不是我们该动的
	a1 := mk("bench-auto-20261208-100000-1.db")
	a2 := mk("bench-auto-20261208-110000-1.db") // 被活库引用的旧快照
	a3 := mk("bench-auto-20261208-120000-1.db")
	a4 := mk("bench-auto-20261208-130000-1.db")

	// 活库引用 a2（正常情况：成绩行的 db_snapshot 就指着它）
	livePath := filepath.Join(dir, "live.db")
	db, err := store.Open(livePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/x/n.jsonl", "base", "", []store.BenchResult{
		{Kind: "合计", N: 1},
	}, 1, store.BenchProvenance{Version: "v9", Commit: "abc", Snapshot: a2}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	pruneBenchSnapshots(dir, 2, a4, livePath)

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	for _, p := range []string{weekly, weekly + ".snapshot", a2, a2 + ".snapshot", a3, a4} {
		if !exists(p) {
			t.Fatalf("不该删：%s", filepath.Base(p))
		}
	}
	for _, p := range []string{a1, a1 + ".snapshot"} {
		if exists(p) {
			t.Fatalf("最旧且未被引用，应被清掉：%s", filepath.Base(p))
		}
	}
}

// TestAutoBenchReportKeepsWarnings quiet 过滤不能把"这组数可不可信"的依据一起丢掉。
//
// 2026-12-08 审查：auto 不再给 sweep 传 --quiet，子命令的 ⚠ 行都进了 buf，却被
// 「只留合计/失败」的白名单过滤掉 —— 机器忙、重排被拦/降级的警告进不了后台日志，
// 而 maintain 走的正是 --quiet。
func TestAutoBenchReportKeepsWarnings(t *testing.T) {
	buf := strings.Join([]string{
		"needles-950.jsonl        | **合计** | 688 | 627 | 638 | 640 |",
		"⚠ 机器负载 1 分钟负载 9.00 / 8 核 = 1.12（这组数字请只与同样负载下跑的比）",
		"⚠ 重排降级 12 次（服务超时/不可用 → 放行原顺序）：本组数字等于“关重排”",
		"跳过 23 条已标注 label_issue 的条目（真值本身有问题，不进分母）",
		"  · 漏召归因（只统计没进前 8 的条目）：beyond_k=9",
		"paraphrase-60.jsonl      | **合计** | 28 | 5 | 12 | 14 |",
	}, "\n")
	got := autoBenchReport(buf, true)
	for _, want := range []string{"机器负载", "重排降级", "label_issue", "needles-950", "paraphrase-60"} {
		if !strings.Contains(got, want) {
			t.Fatalf("quiet 过滤丢了 %q：\n%s", want, got)
		}
	}
	if strings.Contains(got, "漏召归因") {
		t.Fatalf("明细行该被过滤掉：\n%s", got)
	}
	// 非 quiet：原样输出
	if autoBenchReport(buf, false) != buf {
		t.Fatal("非 quiet 应原样输出")
	}
}

// TestAutoBenchReportKeepsDocLine 文档集的成绩行在 quiet 下必须留着。
//
// 2026-12-09 审查：sweep 对 doc 集打的是 `doc-30.jsonl [doc] 11/19/26 MRR 0.52（n=30, …）`
// —— docTotalLine 把「合计」那格换成了数字，整行不含白名单里的任何词，于是被过滤掉，
// 后台日志里这套集彻底消失（maintain 跑的正是 `bench auto --quiet`）。
func TestAutoBenchReportKeepsDocLine(t *testing.T) {
	buf := strings.Join([]string{
		"en-80.jsonl              | **合计** | 59 | 39 | 48 | 55 |",
		"doc-30.jsonl             [doc] 11/19/26 MRR 0.52（n=30, p50/p95 95/136 ms）",
	}, "\n")
	got := autoBenchReport(buf, true)
	for _, want := range []string{"en-80", "doc-30", "[doc]", "11/19/26"} {
		if !strings.Contains(got, want) {
			t.Fatalf("quiet 过滤丢了文档集那行（%q）：\n%s", want, got)
		}
	}
}

// TestResolveEvalSetsDir --all 的清单目录不能只看 cwd（脱离进程的 cwd 不保证是仓库根）。
//
// 2026-12-08 审查：在 /tmp 跑 `bench auto --all` 直接失败，提示里连 --dir 都没提。
// 现在依次试 cwd/bench/golden、从 cwd 逐级向上、库同目录。
func TestResolveEvalSetsDir(t *testing.T) {
	// ① 从子目录向上找到仓库根
	repo := t.TempDir()
	gd := filepath.Join(repo, "bench", "golden")
	if err := os.MkdirAll(gd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gd, "eval-sets.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "sub", "deeper")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	if got, _ := resolveEvalSetsDir("", ""); got != gd {
		t.Fatalf("应从子目录向上找到 %s，拿到 %q", gd, got)
	}

	// ② 库同目录兜底（cwd 在别处）
	other := t.TempDir()
	ogd := filepath.Join(other, "bench", "golden")
	if err := os.MkdirAll(ogd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ogd, "eval-sets.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	t.Chdir(empty)
	if got, _ := resolveEvalSetsDir("", filepath.Join(other, "mnemo.db")); got != ogd {
		t.Fatalf("应回退到库同目录 %s，拿到 %q", ogd, got)
	}

	// ③ 显式 --dir 不存在：空串 + 试过的路径（错误文案要能告诉人 --dir）
	missing := filepath.Join(t.TempDir(), "nope")
	got, tried := resolveEvalSetsDir(missing, "")
	if got != "" || len(tried) == 0 {
		t.Fatalf("显式目录缺清单应返回空串并带试过路径：got=%q tried=%v", got, tried)
	}
}

// TestBenchAutoDryWarnsMissingExclude a1：bench auto 把排除表解析成绝对路径，
// 读不到就打 ⚠（退出码仍 0）—— 以前是零告警、19 条排除静默失效。
func TestBenchAutoDryWarnsMissingExclude(t *testing.T) {
	dir := t.TempDir()
	set := filepath.Join(dir, "x.jsonl")
	if err := os.WriteFile(set, []byte(`{"q":"沙箱里跑构建脚本","kind":"path","expect_session":"01cli0000"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "auto", "--db", filepath.Join(dir, "mnemo.db"), "--set", set, "--dry")
	if err != nil {
		t.Fatalf("--dry 不该失败（退出码必须 0）：%v\n%s", err, out)
	}
	if !strings.Contains(out, "exclude") || !strings.Contains(out, "⚠") {
		t.Fatalf("排除表读不到时必须打 ⚠：\n%s", out)
	}
}

// TestBenchEvalWarnsMissingExclude a1：eval 显式给了读不到的排除表 → ⚠ 且不失败；
// 线上路径（recall / inject 不带 --exclude-sessions）保持安静。
func TestBenchEvalWarnsMissingExclude(t *testing.T) {
	t.Setenv("MNEMO_PREFLIGHT", "0")
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "x.jsonl")
	if err := os.WriteFile(set, []byte(`{"q":"沙箱里跑构建脚本","kind":"path","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "eval", "--db", dbPath, "--set", set, "--exclude-file", filepath.Join(dir, "nope.txt"), "--show-miss", "0")
	if err != nil {
		t.Fatalf("读不到排除表不该让评测失败：%v\n%s", err, out)
	}
	if !strings.Contains(out, "exclude 表读不到") {
		t.Fatalf("必须打「exclude 表读不到」：\n%s", out)
	}
	// 线上路径：recall 不带 --exclude-sessions 时不得有这行
	out, err = runCLI(t, "recall", "沙箱", "--db", dbPath, "--no-log")
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, out)
	}
	if strings.Contains(out, "exclude") {
		t.Fatalf("recall 没配排除表时不该报警：\n%s", out)
	}
}

// TestBenchSweepExcludeSince a2：--exclude-since 能透传到子 eval（出数），且不落 mode 行。
func TestBenchSweepExcludeSince(t *testing.T) {
	t.Setenv("MNEMO_PREFLIGHT", "0")
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "a.jsonl")
	if err := os.WriteFile(set, []byte(`{"q":"沙箱里跑构建脚本","kind":"path","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 未来时间窗 → 一条都召回不到，但命令必须出数（不是报错）
	out, err := runCLI(t, "bench", "sweep", "--db", dbPath, "--files", set, "--save", "--exclude-since", "2999-01-01", "--quiet")
	if err != nil {
		t.Fatalf("sweep --exclude-since: %v\n%s", err, out)
	}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n, modes int
	if err := db.R().QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE COALESCE(mode,'') <> '') FROM bench_results`).Scan(&n, &modes); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("sweep --save 应落库（冻结口径只是不额外加 mode 行）")
	}
	if modes != 0 {
		t.Fatalf("--exclude-since 不该新增 mode 非空的行：%d 行", modes)
	}
}

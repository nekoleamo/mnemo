package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 集格式判定的三条出口：文档集 / 会话集 / 判不出来（报错）。
//
// 判不出来必须报错：猜错的代价是一个 0 条的空成绩（命令还 exit 0），比失败更难发现。
func TestBenchSetKindDetectsFormat(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// ① 文档集：注释块 + 空行在前（doc-30 就长这样），真值字段是 rel
	docSet := write("doc.jsonl", "# 这套集量什么\n#\n\n"+
		`{"q":"向量超时怎么配","kind":"释义","rel":"docs/环境变量.md","phrase":"MNEMO_VECTOR_TIMEOUT_MS"}`+"\n")
	if k, err := benchSetKind(docSet); err != nil || k != benchSetDoc {
		t.Fatalf("文档集应判成 doc，实际 %q / %v", k, err)
	}

	// ② 会话集：单真值
	oneShot := write("one.jsonl", `{"q":"沙箱里跑构建","kind":"path","expect_session":"01cli0000-aaaa"}`+"\n")
	if k, err := benchSetKind(oneShot); err != nil || k != benchSetSession {
		t.Fatalf("会话集应判成 session，实际 %q / %v", k, err)
	}

	// ③ 会话集：多真值（multi-pages / wf-multihop 只有 expect_sessions）
	multi := write("multi.jsonl", `{"q":"那条页的成员","kind":"multi","expect_sessions":["a","b"]}`+"\n")
	if k, err := benchSetKind(multi); err != nil || k != benchSetSession {
		t.Fatalf("多真值集也应判成 session，实际 %q / %v", k, err)
	}

	// ④ 两个字段都没有：报错（典型是事实型基线，那种集不该进 sweep 清单）
	facts := write("facts.jsonl", `{"id":"s01","kind":"decision","session":"x","expect_facts":["事实"]}`+"\n")
	if k, err := benchSetKind(facts); err == nil {
		t.Fatalf("判不出格式时必须报错，实际返回 %q", k)
	}

	// ⑤ 全是注释/空行：报错，不能当成"0 条的空集"静默通过
	empty := write("empty.jsonl", "# 只有说明\n\n# 还是说明\n")
	if _, err := benchSetKind(empty); err == nil {
		t.Fatal("没有数据行时应报错")
	}
}

// docTotalLine 把 `bench doc` 的表格行改写成与会话集同款的紧凑行。
func TestDocTotalLine(t *testing.T) {
	got := docTotalLine("| **合计** | 30 | 11 | 18 | 25 | 0.52 | 66/68 |")
	want := "11/18/25 MRR 0.52（n=30, 66/68）"
	if got != want {
		t.Fatalf("紧凑行不对：%q != %q", got, want)
	}
	// 表头变了就原样回退（不猜列位置）
	if got := docTotalLine("合计 30 11 18 25"); got != "合计 30 11 18 25" {
		t.Fatalf("列数不够时应原样返回：%q", got)
	}
}

// sweep 必须按集格式分派：doc 集走 `bench doc`，而不是 `bench eval` 撞死在 `#` 注释上。
//
// 这是 P2 的核心行为：`bench auto --all` 的每一套都从这里过，分派错了 doc-30 就永远
// 跑不出成绩（以前 `bench eval --set doc-30.jsonl` 直接 `invalid character '#'`）。
func TestSweepDispatchesDocSet(t *testing.T) {
	t.Setenv("MNEMO_PREFLIGHT", "0")
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()

	// 集里带注释行（真集都有说明块），并给一条 rel
	setPath := filepath.Join(dir, "doc-x.jsonl")
	body := "# 文档层集：真值是文件\n" +
		`{"q":"向量超时怎么配","kind":"释义","rel":"docs/环境变量.md","phrase":"MNEMO_VECTOR_TIMEOUT_MS"}` + "\n"
	if err := os.WriteFile(setPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "bench", "sweep", "--db", dbPath, "--files", setPath, "--save")
	if err != nil {
		t.Fatalf("doc 集在 sweep 里应跑通（分派到 bench doc），实际失败：%v\n%s", err, out)
	}
	if strings.Contains(out, "invalid character") {
		t.Fatalf("doc 集被当成会话集解析了：\n%s", out)
	}
	if !strings.Contains(out, "[doc]") {
		t.Fatalf("合计行要标 [doc]（两层 hit@k 同名不同义）：\n%s", out)
	}

	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM bench_results WHERE kind = 'doc'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatalf("doc 集的合计行（kind=doc）没落库：\n%s", out)
	}
}

// benchScores（doctor / 趋势 / 基线表共用）必须认 doc 集的合计行，并在文案里标口径。
//
// 以前这里只认 kind='合计'：doc-30 一进 eval-sets.txt，doctor 看不见它、
// `--write-doc` 还会以「库里少了 1 套在册集的成绩」整表拒写。
func TestBenchScoresIncludesDocSet(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	set := filepath.Join(t.TempDir(), "doc-30.jsonl")
	if err := db.SaveBenchResults(set, "pro", "", []store.BenchResult{
		{Kind: "释义", N: 12, Hit1: 8, Hit3: 9, Hit8: 11, MRR: 0.73},
		{Kind: "doc", N: 30, Hit1: 11, Hit3: 18, Hit8: 25, MRR: 0.52},
	}, 700, store.BenchProvenance{Version: version, Commit: commit}); err != nil {
		t.Fatal(err)
	}
	scores, err := benchScores(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(scores) != 1 {
		t.Fatalf("应聚合出 1 组，实际 %d 组：%+v", len(scores), scores)
	}
	sc := scores[0]
	if sc.Tot.Kind != benchSetDoc || sc.Tot.N != 30 || sc.Tot.Hit3 != 18 {
		t.Fatalf("Total 取错了行（应取 kind=doc 的合计行）：%+v", sc.Tot)
	}
	if line := sc.Line(); !strings.Contains(line, "doc 集（真值=文件") {
		t.Fatalf("文档集的成绩行要标口径，实际：%s", line)
	}
}

// benchScores 只认默认 mode（空串）：实验口径（mode=since-<日期>）不是现值。
//
// 为什么钉：doctor / 趋势 / 基线表共用这个聚合，按 set+tier 归组。不筛 mode 的话，一旦
// `bench auto --exclude-since --promote` 把实验行搬进活库，它的「合计」行会和地板行争
// 同一个槽位 —— 体检把实验值报成现状（2026-12-12 审查）。
func TestBenchScoresSkipsExperimentalMode(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	set := filepath.Join(t.TempDir(), "en-80.jsonl")
	save := func(mode string, hit1 int) {
		t.Helper()
		if err := db.SaveBenchResults(set, "base", mode, []store.BenchResult{
			{Kind: "合计", N: 80, Hit1: hit1, Hit3: hit1, Hit8: hit1},
		}, 700, store.BenchProvenance{Version: version, Commit: commit}); err != nil {
			t.Fatal(err)
		}
	}
	save("", 43)
	save("since-20261201", 38)
	scores, err := benchScores(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(scores) != 1 {
		t.Fatalf("实验口径不该单独成组也不该顶掉现值，应只聚合出 1 组：%+v", scores)
	}
	if scores[0].Tot.Hit1 != 43 {
		t.Fatalf("体检把实验口径（mode=since-…）当成了现值：期望 43，拿到 %d", scores[0].Tot.Hit1)
	}
}

// --write-doc 的文档表必须含 doc 集，并在表后写口径注（真值是文件不是会话）。
//
// 第四道拒写（"库里少了 N 套在册集的成绩"）会拿清单逐套核对 —— 而基线表只取合计行；
// 求和行口径不统一，doc-30 一登记就变成"整表写不进去"。
func TestBenchBaselineWriteDocIncludesDocSet(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	setDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setDir, "eval-sets.txt"), []byte("needles-950\ndoc-30\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	needles := filepath.Join(setDir, "needles-950.jsonl")
	docSet := filepath.Join(setDir, "doc-30.jsonl")
	save := func(set, tier string, rows []store.BenchResult) {
		t.Helper()
		if err := db.SaveBenchResults(set, tier, "", rows, 700,
			store.BenchProvenance{Version: version, Commit: commit}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tier := range []string{"base", "pro"} {
		save(needles, tier, []store.BenchResult{{Kind: "合计", N: 688, Hit1: 628, Hit3: 638, Hit8: 640}})
		save(docSet, tier, []store.BenchResult{{Kind: "doc", N: 30, Hit1: 11, Hit3: 18, Hit8: 25, MRR: 0.52}})
	}
	dbPath := db.Path()
	db.Close()

	const begin = "<!-- mnemo:baseline:begin（由 mnemo bench baseline --write-doc 生成，别手改）-->"
	const end = "<!-- mnemo:baseline:end -->"
	doc := filepath.Join(t.TempDir(), "baseline.md")
	old := "# 基线\n\n" + begin + "\n\n> 旧表\n\n" + end + "\n"
	if err := os.WriteFile(doc, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "baseline", "--db", dbPath, "--write-doc", doc)
	if err != nil {
		t.Fatalf("登记了 doc 集不该拒写：%v\n%s", err, out)
	}
	got, err := os.ReadFile(doc)
	if err != nil {
		t.Fatal(err)
	}
	body := string(got)
	if body == old {
		t.Fatal("文档表没被写进去")
	}
	if !strings.Contains(body, "| doc-30 | 30 |") {
		t.Fatalf("文档表少了 doc 集那一行：\n%s", body)
	}
	if !strings.Contains(body, "真值文件（`rel`）出现在前 k") {
		t.Fatalf("文档集的口径注没写进表后：\n%s", body)
	}
}

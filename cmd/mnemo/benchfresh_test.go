package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestBenchScoreStaleHintPerKind 过期提示给的重跑命令必须与集种类同源。
//
// 2026-12-09 审查：doc 集已进 benchScores（isTotalKind 认 kind='doc'），但 Stale() 两条提示
// 都无差别用 benchEvalHint()（`bench eval --set …`）—— 文档集用会话读取器跑只会得到 0 条并
// exit 0，那正是 benchkind.go 里写明要避免的"静默空成绩"。
// 同日第二轮审查：判 gap 的档也不能用 SessionsAt —— 文档集的语料是文档索引（文件/段），
// 会话涨过阈值就会给 doc 集报一个理由不成立的"过期"。
func TestBenchScoreStaleHintPerKind(t *testing.T) {
	now := int64(1_800_000_000_000)
	hourAgo := now - int64(time.Hour/time.Millisecond)

	session := benchScore{Set: "needles-950.jsonl", SessionsAt: 1000, CreatedAt: hourAgo}
	session.Tot.Kind = "合计"
	doc := benchScore{Set: "doc-30.jsonl", SessionsAt: 1000, CreatedAt: hourAgo}
	doc.Tot.Kind = benchSetDoc

	// ① 会话集：语料涨一倍该判 gap，重跑命令给 bench eval
	level, note := session.Stale(2000, 0.1, 24*time.Hour, now)
	if level != "gap" {
		t.Fatalf("会话集：语料涨一倍该判 gap，拿到 %q（%s）", level, note)
	}
	if !strings.Contains(note, "bench eval") {
		t.Fatalf("会话集：过期提示该给 bench eval，实际：%s", note)
	}

	// ② 文档集：会话数涨了**不算**语料变了（语料是文档索引，与会话数无关），
	//    既不判 gap，也不该建议用会话读取器（`bench eval` 只会拿到 0 条并 exit 0）。
	if lvl, n := doc.Stale(2000, 0.1, 24*time.Hour, now); lvl == "gap" || strings.Contains(n, "bench eval") {
		t.Fatalf("文档集被会话数判成过期（%q）：%s", lvl, n)
	}

	// ③ 太旧（age 档）同样按种类分派，且文档集提示里要点名索引脏的修法
	level, note = doc.Stale(1000, 0.1, time.Hour, now+2*int64(time.Hour/time.Millisecond))
	if level != "age" {
		t.Fatalf("超时该判 age，拿到 %q（%s）", level, note)
	}
	if !strings.Contains(note, "bench doc") || !strings.Contains(note, "doc index") {
		t.Fatalf("文档集过期提示既要说清怎么重跑、也要点名索引：%s", note)
	}
	if strings.Contains(note, "bench eval") {
		t.Fatalf("文档集不该被建议用会话读取器：%s", note)
	}

	// ④ 没到期时不该提任何命令
	if lvl, n := session.Stale(1000, 0.1, 24*time.Hour, now); lvl != "" || strings.Contains(n, "mnemo") {
		t.Fatalf("没到期不该给重跑命令：%q %s", lvl, n)
	}
}

// TestBenchScoreSameCorpus 血统判定五个分支：只有「空快照 / 就是活库 / 名片 From=活库」算同源。
//
// 2026-12-29 审查 high/medium：以前按路径一名字比，bench auto 的冻结快照行永判跨代；
// 同一个 cross 位又无测试盯，漏填/算错会静默退回旧口径。
func TestBenchScoreSameCorpus(t *testing.T) {
	dir := t.TempDir()
	livePath := filepath.Join(dir, "live.db")
	db, err := store.Open(livePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	mk := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := mk("other.db")
	frozen := mk("bench-auto-from-live.db")
	if err := writeSnapshotMarker(frozen, livePath, store.SchemaVersion); err != nil {
		t.Fatal(err)
	}
	frozenOther := mk("bench-auto-from-other.db")
	if err := writeSnapshotMarker(frozenOther, other, store.SchemaVersion); err != nil {
		t.Fatal(err)
	}
	noMarker := mk("no-marker.db")

	cases := []struct {
		name     string
		snapshot string
		want     bool
	}{
		{"空快照（v20 之前 / promote 搬运的不可归因行）", "", true},
		{"就是活库", livePath, true},
		{"冻结快照名片 From=活库", frozen, true},
		{"冻结快照名片 From=别的库", frozenOther, false},
		{"没有名片（无从判定代次）", noMarker, false},
	}
	for _, tc := range cases {
		b := benchScore{Tot: store.BenchResult{Snapshot: tc.snapshot}}
		if got := b.SameCorpus(db); got != tc.want {
			t.Fatalf("SameCorpus(%s)：got %v，want %v", tc.name, got, tc.want)
		}
	}
}

// TestBenchScoreCrossGeneration 语料或 embedding 模型任一不同就是另一代次；
// 空 embed_model（base 档/没记）不算换模型。
func TestBenchScoreCrossGeneration(t *testing.T) {
	dir := t.TempDir()
	livePath := filepath.Join(dir, "live.db")
	db, err := store.Open(livePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	otherSnap := filepath.Join(dir, "fixed-corpus.db")
	if err := os.WriteFile(otherSnap, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name              string
		snapshot          string
		rowModel, liveMod string
		want              bool
	}{
		{"同源同模型", livePath, "m1", "m1", false},
		{"同源行没记模型（base 档）", livePath, "", "m1", false},
		{"同源但换了 embedding 模型", livePath, "m1", "m2", true},
		{"活库没配模型（无从比）", livePath, "m1", "", false},
		{"另一份库（模型相同也是另一代）", otherSnap, "m1", "m1", true},
		{"另一份库且模型不同", otherSnap, "m1", "m2", true},
	}
	for _, tc := range cases {
		b := benchScore{Tot: store.BenchResult{Snapshot: tc.snapshot, EmbedModel: tc.rowModel}}
		if got := b.CrossGeneration(db, tc.liveMod); got != tc.want {
			t.Fatalf("CrossGeneration(%s)：got %v，want %v", tc.name, got, tc.want)
		}
	}
}

// TestBenchGenIndexBaseAndProSameGeneration 同快照的 base（空模型）行归一到 pro 的代次键里，
// 不同快照/不同模型才是不同代次。
func TestBenchGenIndexBaseAndProSameGeneration(t *testing.T) {
	rows := []store.BenchResult{
		{Snapshot: "/s/a.db", EmbedModel: ""},   // base 行（不调模型）
		{Snapshot: "/s/a.db", EmbedModel: "m1"}, // pro 行
		{Snapshot: "/s/b.db", EmbedModel: "m1"},
		{Snapshot: "/s/b.db", EmbedModel: "m2"},
	}
	ix := newBenchGenIndex(rows)
	k0, l0 := ix.gen(rows[0])
	k1, l1 := ix.gen(rows[1])
	if k0 != k1 {
		t.Fatalf("同快照 base 空模型应与 pro 同一代次键：%q vs %q", k0, k1)
	}
	if l0 != l1 || !strings.Contains(l0, "embed=m1") {
		t.Fatalf("base 行标签应归一成 pro 的模型：%q vs %q", l0, l1)
	}
	k2, _ := ix.gen(rows[2])
	k3, _ := ix.gen(rows[3])
	if k0 == k2 {
		t.Fatalf("不同快照应是不同代次：%q", k2)
	}
	if k2 == k3 {
		t.Fatalf("同快照不同模型应是不同代次：%q", k2)
	}
}

// TestBenchScoreStaleCrossSkipsGapButAges 跨代次的成绩不拿会话数判 gap，但 age 照报，
// 且两句 note 都点明「另一代次」（doctor 与 /trend 显示的是同一条 note）。
func TestBenchScoreStaleCrossSkipsGapButAges(t *testing.T) {
	now := int64(1_800_000_000_000)
	hourAgo := now - int64(time.Hour/time.Millisecond)
	cross := benchScore{Set: "needles-950.jsonl", SessionsAt: 100, CreatedAt: hourAgo, cross: true}
	cross.Tot.Kind = "合计"

	// ① 会话数涨 10 倍也不判 gap，note 要说清跨代而不提「当时 N 个会话」
	level, note := cross.Stale(1000, 0.1, 24*time.Hour, now)
	if level == "gap" {
		t.Fatalf("跨代次不该拿会话数判 gap：%q %s", level, note)
	}
	if level != "" || !strings.Contains(note, "另一代次") || !strings.Contains(note, "不拿会话数比") {
		t.Fatalf("最近跑的跨代次应判可用并说明跨代（%q）：%s", level, note)
	}
	if strings.Contains(note, "当时") {
		t.Fatalf("跨代次不该再拿会话数说事：%s", note)
	}

	// 对照组：同样参数，不跨代就是 gap（证明上面不是判定失灵）
	plain := cross
	plain.cross = false
	if lvl, n := plain.Stale(1000, 0.1, 24*time.Hour, now); lvl != "gap" {
		t.Fatalf("不跨代时应判 gap，实际 %q（%s）", lvl, n)
	}

	// ② 跨代次照旧按年龄判 age，且文案点明「只按年龄判」
	level, note = cross.Stale(1000, 0.1, time.Hour, now+2*int64(time.Hour/time.Millisecond))
	if level != "age" {
		t.Fatalf("跨代次超龄仍应判 age，实际 %q（%s）", level, note)
	}
	if !strings.Contains(note, "另一代次") || !strings.Contains(note, "只按年龄判") {
		t.Fatalf("age 的跨代次 note 应点明只按年龄判：%s", note)
	}

	// ③ doc 集 + 跨代次：既不判 gap，note 也要点明「另一代次」（且不提会话数）
	doc := benchScore{Set: "doc-30", SessionsAt: 100, CreatedAt: hourAgo, cross: true}
	doc.Tot.Kind = benchSetDoc
	level, note = doc.Stale(1000, 0.1, 24*time.Hour, now)
	if level != "" {
		t.Fatalf("doc 集跨代次应判可用，实际 %q（%s）", level, note)
	}
	if !strings.Contains(note, "另一代次") {
		t.Fatalf("doc 集跨代次的 note 应点明另一代次：%s", note)
	}
	if strings.Contains(note, "个会话") {
		t.Fatalf("doc 集跨代次不该拿会话数说事：%s", note)
	}
}

// TestBenchCrossGenerationDoctorAndTrendAgree 同一条跨代次成绩在 doctor 与 /trend 的判定一致：
// 会话数暴涨不判 gap、超龄两边都判 age，页面上有跨代次位、note 都来自 Stale。
func TestBenchCrossGenerationDoctorAndTrendAgree(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	dir := t.TempDir()
	livePath := filepath.Join(dir, "live.db")
	db, err := store.Open(livePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatalf("插 source: %v", err)
	}
	for i := 0; i < 20; i++ {
		if _, err := db.W().Exec(`INSERT INTO sessions (id, source_id, harness, project, started_at) VALUES (?,?,?,?,?)`,
			fmt.Sprintf("s%d", i), "pi", "pi", "/tmp/proj", 1789000000000+i); err != nil {
			t.Fatalf("插 session: %v", err)
		}
	}
	// 另一份库（没有冻结名片）→ SameCorpus=false → cross=true
	otherSnap := filepath.Join(dir, "fixed-corpus.db")
	if err := os.WriteFile(otherSnap, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	freshSet := filepath.Join(dir, "needles-950.jsonl")
	oldSet := filepath.Join(dir, "paraphrase-60.jsonl")
	row := []store.BenchResult{{Kind: "合计", N: 10, Hit1: 8, Hit3: 9, Hit8: 10, MRR: 0.8}}
	prov := store.BenchProvenance{Version: "v9", Commit: "abc", Snapshot: otherSnap}
	// 跑时 1 个会话、现在 20 个（涨 1900%）：不是跨代就会判 gap
	for _, set := range []string{freshSet, oldSet} {
		if err := db.SaveBenchResults(set, "base", "", row, 1, prov); err != nil {
			t.Fatalf("SaveBenchResults: %v", err)
		}
	}
	old := time.Now().Add(-30 * 24 * time.Hour).UnixMilli()
	if _, err := db.W().Exec(`UPDATE bench_results SET created_at = ? WHERE set_path LIKE '%paraphrase-60%'`, old); err != nil {
		t.Fatalf("改 created_at: %v", err)
	}

	// doctor 侧
	var buf bytes.Buffer
	var warns, oks []string
	benchFreshCheck(&buf,
		func(f string, a ...any) { warns = append(warns, fmt.Sprintf(f, a...)) },
		func(f string, a ...any) { oks = append(oks, fmt.Sprintf(f, a...)) }, db, 20, 0.1, 24*time.Hour)

	// /trend 侧
	s, err := newUIServer(db)
	if err != nil {
		t.Fatalf("newUIServer: %v", err)
	}
	vm, err := s.trendVM()
	if err != nil {
		t.Fatalf("trendVM: %v", err)
	}
	// 模板行上也要真渲染出跨代次标签（不只是 JSON 字段）
	if rec := doUI(t, s.routes(), "GET", "/trend", uiTestHost); rec.Code != 200 || !strings.Contains(rec.Body.String(), "另一代次") {
		t.Fatalf("/trend 页面应渲染跨代次标签（%d）：%s", rec.Code, rec.Body.String())
	}
	byName := map[string]uiTrendRow{}
	for _, r := range vm.Rows {
		byName[r.Name] = r
	}

	has := func(xs []string, sub string) bool {
		for _, x := range xs {
			if strings.Contains(x, sub) {
				return true
			}
		}
		return false
	}

	// ① 新近的跨代次成绩：两边都不判过期，且都点明「另一代次」
	fresh := byName["needles-950.jsonl[base]"]
	if !fresh.Cross {
		t.Fatalf("/trend 应该把跨代次行标出来：%+v", fresh)
	}
	if fresh.Level != "" || !strings.Contains(fresh.Note, "另一代次") {
		t.Fatalf("/trend 对跨代次应判可用并说明跨代（%q）：%s", fresh.Level, fresh.Note)
	}
	if has(warns, "needles-950") {
		t.Fatalf("doctor 不该把新近的跨代次成绩判成过期：%v", warns)
	}
	if !strings.Contains(buf.String(), "needles-950") || !strings.Contains(buf.String(), "另一代次") {
		t.Fatalf("doctor 应报可用并点明另一代次：%s", buf.String())
	}

	// ② 超龄的跨代次成绩：两边都判 age，文案都点明「另一代次」
	staleRow := byName["paraphrase-60.jsonl[base]"]
	if !staleRow.Cross || staleRow.Level != "age" || !strings.Contains(staleRow.Note, "另一代次") {
		t.Fatalf("/trend 对超龄跨代次应判 age 并说明跨代（%+v）：%s", staleRow, staleRow.Note)
	}
	if !has(warns, "paraphrase-60") || !has(warns, "另一代次") {
		t.Fatalf("doctor 应把超龄跨代次判 age 并点明另一代次：%v", warns)
	}

	// ③ 两个入口给的是同一条 note（口径只写在 Stale 一处）
	if !strings.Contains(buf.String(), fresh.Note) {
		t.Fatalf("doctor 的可用行应包含 /trend 同一条 note %q：%s", fresh.Note, buf.String())
	}
	if !has(warns, staleRow.Note) {
		t.Fatalf("doctor 的过期行应包含 /trend 同一条 note %q：%v", staleRow.Note, warns)
	}
}

// TestBenchScoresFiltersModeBeforeGenIndex 实验口径（mode 非空）的行不进 benchScores、
// 也不该污染默认行的代次归一（先筛 mode 再建 benchGenIndex）。
func TestBenchScoresFiltersModeBeforeGenIndex(t *testing.T) {
	dir := t.TempDir()
	livePath := filepath.Join(dir, "live.db")
	db, err := store.Open(livePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	snap := filepath.Join(dir, "snap.db")
	if err := os.WriteFile(snap, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	prov := store.BenchProvenance{Version: "v9", Commit: "abc", Snapshot: snap}
	row := []store.BenchResult{{Kind: "合计", N: 10, Hit1: 8, Hit3: 9, Hit8: 10, MRR: 0.8}}
	set := filepath.Join(dir, "needles-950.jsonl")
	if err := db.SaveBenchResults(set, "base", "", row, 5, prov); err != nil {
		t.Fatalf("SaveBenchResults 默认: %v", err)
	}
	exp := []store.BenchResult{{Kind: "合计", N: 10, Hit1: 8, Hit3: 9, Hit8: 10, MRR: 0.8, EmbedModel: "m-exp"}}
	if err := db.SaveBenchResults(set, "base", "since-2026-01-01", exp, 5, prov); err != nil {
		t.Fatalf("SaveBenchResults 实验: %v", err)
	}
	scores, err := benchScores(db)
	if err != nil {
		t.Fatalf("benchScores: %v", err)
	}
	if len(scores) != 1 {
		t.Fatalf("只应留下默认 mode 的 1 组，实际 %d：%+v", len(scores), scores)
	}
	if scores[0].Tot.Mode != "" {
		t.Fatalf("剩下的应是默认 mode 行，实际 %q", scores[0].Tot.Mode)
	}
	// 实验行的 m-exp 不该被代次归一器拿去盖掉默认行的空模型
	ix := newBenchGenIndex(benchScoreRows(scores))
	if _, label := ix.gen(scores[0].Tot); strings.Contains(label, "m-exp") {
		t.Fatalf("实验行的模型污染了默认行标签：%s", label)
	}
}

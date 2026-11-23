package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// P0：评测查询不能落进 query_log（2026-11-27 实测污染 1304/1406 = 93%）。
//
// 两个后果都要有人守着：
//  1. `mnemo feedback` 的零命中/被反复问会变成"评测集漏召报告"；
//  2. `store.NoteHits` 从 query_log.picked_ids 数笔记命中，评测命中会被
//     `promoteNotesByFeedback` 当成"真实命中"把临时笔记转正。

// writeTinySet 造一个小评测集（两题：一题命中 fixture 里的会话，一题不用管真值）。
func writeTinySet(t *testing.T, dir string) (path, q string) {
	t.Helper()
	path = filepath.Join(dir, "tiny.jsonl")
	q = "沙箱里跑构建脚本" // fixture 的会话正文里有这句
	rows := []needle{
		{Q: q, Kind: "path", Expect: "01cli0000-aaaa-bbbb-cccc-dddddddddddd"},
		{Q: "zzq不属于任何会话的串", Kind: "nohit"},
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, r := range rows {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	return path, q
}

// TestBenchEvalDoesNotLog 跑一次 bench eval，query_log 一行都不该多。
func TestBenchEvalDoesNotLog(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setPath, _ := writeTinySet(t, t.TempDir())

	if out, err := runCLI(t, "bench", "eval", "--db", dbPath, "--set", setPath); err != nil {
		t.Fatalf("bench eval: %v\n%s", err, out)
	}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM query_log`).Scan(&n); err != nil {
		t.Fatalf("count query_log: %v", err)
	}
	if n != 0 {
		t.Fatalf("bench eval 不该写 query_log，实际多了 %d 行（会让 NoteHits/feedback 把评测题当真实提问）", n)
	}
}

// TestFeedbackPurgeEval 清场：只删**整串精确匹配**评测集的那些行，真实查询一条不动。
func TestFeedbackPurgeEval(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setDir := t.TempDir()
	_, evalQ := writeTinySet(t, setDir)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rows := []store.QueryLogRow{
		{Mode: "recall", Q: evalQ, ResultN: 2, Bytes: 100, PickedIDs: "1,2"},     // 污染行
		{Mode: "inject", Q: evalQ, ResultN: 1, Bytes: 50, PickedIDs: "note:7"},   // 污染行（还带 note 命中）
		{Mode: "recall", Q: "真实用户问过的一句话", ResultN: 1, Bytes: 80, PickedIDs: "3"}, // 真实行
	}
	for _, r := range rows {
		if err := db.LogQuery(r); err != nil {
			t.Fatalf("LogQuery: %v", err)
		}
	}
	db.Close()

	// dry：只报数，不删
	out, err := runCLI(t, "feedback", "purge-eval", "--db", dbPath, "--set-dir", setDir)
	if err != nil {
		t.Fatalf("purge-eval --dry: %v\n%s", err, out)
	}
	if !strings.Contains(out, "会删 2 条") {
		t.Fatalf("dry 应报 2 条：\n%s", out)
	}
	if n := countQueryLog(t, dbPath); n != 3 {
		t.Fatalf("dry 不该真删，实际剩下 %d 行", n)
	}

	// 真删：只留下真实那一行
	out, err = runCLI(t, "feedback", "purge-eval", "--db", dbPath, "--set-dir", setDir, "--dry=false")
	if err != nil {
		t.Fatalf("purge-eval: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已删 2 条") {
		t.Fatalf("应删 2 条：\n%s", out)
	}
	if n := countQueryLog(t, dbPath); n != 1 {
		t.Fatalf("真实查询应保留，实际剩 %d 行", n)
	}
	db2, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db2.Close()
	var q string
	if err := db2.R().QueryRow(`SELECT q FROM query_log`).Scan(&q); err != nil {
		t.Fatalf("读剩下那行: %v", err)
	}
	if q != "真实用户问过的一句话" {
		t.Fatalf("留下的是 %q，应保留真实查询", q)
	}
	// 再跑一次：0 条（幂等）
	out, err = runCLI(t, "feedback", "purge-eval", "--db", dbPath, "--set-dir", setDir, "--dry=false")
	if err != nil || !strings.Contains(out, "已删 0 条") {
		t.Fatalf("再跑应是 0 条：%v\n%s", err, out)
	}
}

// TestPurgeQueriesBatches 参数超过 SQLite 变量上限（999）也要能跑完。
func TestPurgeQueriesBatches(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if err := db.LogQuery(store.QueryLogRow{Mode: "recall", Q: "q0"}); err != nil {
		t.Fatalf("LogQuery: %v", err)
	}
	qs := make([]string, 1200)
	for i := range qs {
		qs[i] = "q" + strconv.Itoa(i)
	}
	n, err := db.PurgeQueries(qs, false)
	if err != nil {
		t.Fatalf("PurgeQueries: %v", err)
	}
	if n != 1 {
		t.Fatalf("应删 1 条（q0），实际 %d", n)
	}
}

// TestEvalSetQueriesReadsQ 只要 q 字段（各评测集结构不同，共同的只有"问的那句话"）。
func TestEvalSetQueriesReadsQ(t *testing.T) {
	dir := t.TempDir()
	writeTinySet(t, dir)
	// 加一个结构不同的集 + 一行坏的
	if err := os.WriteFile(filepath.Join(dir, "other.jsonl"), []byte(
		"{\"q\":\"另一个问题\",\"kind\":\"en\",\"expect_facts\":[\"x\"]}\n不是 JSON\n{\"kind\":\"nohit\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	qs, err := evalSetQueries(dir)
	if err != nil {
		t.Fatalf("evalSetQueries: %v", err)
	}
	got := map[string]bool{}
	for _, q := range qs {
		got[q] = true
	}
	if len(qs) != 3 || !got["沙箱里跑构建脚本"] || !got["另一个问题"] || !got["zzq不属于任何会话的串"] {
		t.Fatalf("应读出 3 个问题，实际 %v", qs)
	}
	for _, q := range qs {
		if strings.TrimSpace(q) == "" {
			t.Fatal("空 q 不该进来")
		}
	}
}

func countQueryLog(t *testing.T, dbPath string) int {
	t.Helper()
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM query_log`).Scan(&n); err != nil {
		t.Fatalf("count query_log: %v", err)
	}
	return n
}

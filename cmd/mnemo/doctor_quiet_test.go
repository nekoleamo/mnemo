package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 已停用的评测集不该让体检报警（2026-12-05）。
//
// 知识分两处：成绩行在 bench_results，"哪几套集算数"在 eval-sets.txt。
// 失联时体检会天天拿一套已退出分母的集（queries-v2：27/30 条真值不唯一）的旧分数报"过期"，
// 于是真问题混在常驻噪声里。这里钉住：白名单在 → 不在名单里的集标 retired、不报警；
// 没有白名单 → 退回现行为（不能把"没清单"当"全停用"）。
func TestBenchRetiredSetsDoNotWarn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "eval-sets.txt"), []byte("needles-950\n# 注释行\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	old := time.Now().Add(-30 * 24 * time.Hour).UnixMilli() // 30 天前：在用的那套也"太旧"了
	rows := []store.BenchResult{
		{Set: dir + "/needles-950.jsonl", Kind: "合计", N: 10, Hit1: 9},
		{Set: dir + "/queries-v2.jsonl", Kind: "合计", N: 8, Hit1: 0},
	}
	for _, set := range []string{dir + "/needles-950.jsonl", dir + "/queries-v2.jsonl"} {
		one := rows
		if set == dir+"/queries-v2.jsonl" {
			one = rows[1:]
		} else {
			one = rows[:1]
		}
		if err := db.SaveBenchResults(set, "pro", "", one, 500, store.BenchProvenance{Version: "test-build", Commit: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.W().Exec(`UPDATE bench_results SET created_at = ?1`, old); err != nil {
		t.Fatal(err)
	}

	scores, err := benchScores(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(scores) != 2 {
		t.Fatalf("应有 2 组成绩，实际 %d", len(scores))
	}
	byName := map[string]benchScore{}
	for _, s := range scores {
		byName[s.Name()] = s
	}
	retired, ok := byName["queries-v2.jsonl[pro]"]
	if !ok || !retired.Retired {
		t.Fatalf("切出白名单的集应标 retired：%+v", retired)
	}
	if lvl, note := retired.Stale(500, 0.1, time.Hour, time.Now().UnixMilli()); lvl != "retired" || !strings.Contains(note, "已停用") {
		t.Fatalf("停用集不该判过期，实际 level=%q note=%q", lvl, note)
	}
	if live := byName["needles-950.jsonl[pro]"]; live.Retired {
		t.Fatal("白名单里的集不该被标停用")
	}
}

// 没有 eval-sets.txt 时退回现行为：谁都不标停用。
func TestBenchNoManifestKeepsAllLive(t *testing.T) {
	dir := t.TempDir()
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveBenchResults(dir+"/x.jsonl", "base", "", []store.BenchResult{
		{Set: dir + "/x.jsonl", Kind: "合计", N: 3, Hit1: 3}}, 10, store.BenchProvenance{Version: "test-build", Commit: "test"}); err != nil {
		t.Fatal(err)
	}
	scores, err := benchScores(db)
	if err != nil || len(scores) != 1 {
		t.Fatalf("应有一组成绩：%v %v", scores, err)
	}
	if scores[0].Retired {
		t.Fatal("没有白名单时不该把任何集标成停用")
	}
}

// 长事件截断是**已量过的取舍**，不是体检问题：doctor 该报事实但不计为 problem。
func TestDoctorTruncationIsNotAProblem(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	full := strings.Repeat("长事件正文。", 400) // > 2048 字节
	res, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES (?1, 99, 99, 'assistant', 'turn', ?2, ?2, 'longevt1')`, sid, full)
	if err != nil {
		t.Fatal(err)
	}
	eid, _ := res.LastInsertId()
	if _, err := db.W().Exec(`INSERT INTO event_blobs(event_id, codec, data) VALUES (?1, 'zstd', ?2)`,
		eid, []byte("尾巴")); err != nil {
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("长事件截断不该让体检失败：%v\n%s", err, out)
	}
	if !strings.Contains(out, "已量过的取舍") {
		t.Fatalf("该报成取舍而不是问题：\n%s", out)
	}
}

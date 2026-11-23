package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestBenchSweepAndScheduleDir P1：判据采集自动化 —— 登记一个**目录**，每周由 maintain
// 到期自动把里面每一套都跑一遍（并落库）。
//
// 为什么需要：替代判据里有"全量评测集有没有漂"，而 `bench eval` 一次只跑一套；
// 手工每周跑八套这件事已经断过（trend.jsonl 停在 11-24/11-26 两次手动跑的 10 行）。
func TestBenchSweepAndScheduleDir(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()

	// 两个小集 + 一个别的子命令用的集（不该被 sweep 跑到）
	writeSet := func(name string, rows []needle) {
		f, err := os.Create(filepath.Join(dir, name))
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
	}
	exp := "01cli0000-aaaa-bbbb-cccc-dddddddddddd"
	writeSet("a.jsonl", []needle{{Q: "沙箱里跑构建脚本", Kind: "path", Expect: exp}})
	writeSet("b.jsonl", []needle{{Q: "沙箱", Kind: "path", Expect: exp}})
	writeSet("not-eval.jsonl", []needle{{Q: "不该跑", Kind: "nohit"}})
	if err := os.WriteFile(filepath.Join(dir, "eval-sets.txt"), []byte("a\nb\n# 注释\nmissing.jsonl\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1) sweep 只跑清单里的（missing 跳过，not-eval 不在清单里）
	out, err := runCLI(t, "bench", "sweep", "--db", dbPath, "--dir", dir, "--save")
	if err != nil {
		t.Fatalf("bench sweep: %v\n%s", err, out)
	}
	if strings.Contains(out, "not-eval") {
		t.Fatalf("清单外的集不该被跑：\n%s", out)
	}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	var sets int
	if err := db.R().QueryRow(`SELECT COUNT(DISTINCT set_path) FROM bench_results`).Scan(&sets); err != nil {
		t.Fatalf("数落库集: %v", err)
	}
	if sets != 2 {
		t.Fatalf("两套集都应落库，实际 %d", sets)
	}
	db.Close()

	// 2) 登记目录：meta 里存目录，且刚跑过 → 不再到期
	if out, err := runCLI(t, "bench", "schedule", "--db", dbPath, "--set", dir); err != nil {
		t.Fatalf("schedule 目录: %v\n%s", err, out)
	}
	db2, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	if set, due := evalDue(db2); set != dir || due {
		t.Fatalf("刚跑完不该到期：set=%q due=%v", set, due)
	}
	db2.Close()

	// 3) 删掉其中一套的成绩 → 目录里"有一套没跑过"就该重新到期（用最旧的一套判断）
	db3, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := db3.W().Exec(`DELETE FROM bench_results WHERE set_path LIKE '%b.jsonl'`); err != nil {
		t.Fatalf("删成绩: %v", err)
	}
	db3.Close()
	db4, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db4.Close()
	if _, due := evalDue(db4); !due {
		t.Fatal("目录里有一套没成绩时应算到期")
	}
}

// TestSweepSetsManifest 清单缺文件时跳过而不是报错（别人克隆下来常常缺真机集）。
func TestSweepSetsManifest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "only.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "eval-sets.txt"), []byte("only\nnot-there\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := sweepSets(dir)
	if err != nil {
		t.Fatalf("sweepSets: %v", err)
	}
	if len(files) != 1 || !strings.HasSuffix(files[0], "only.jsonl") {
		t.Fatalf("应只留下存在的那个集，实际 %v", files)
	}
	// 没有清单时退化成"目录下所有 *.jsonl"
	if err := os.Remove(filepath.Join(dir, "eval-sets.txt")); err != nil {
		t.Fatal(err)
	}
	files, err = sweepSets(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("没清单时应列全部：%v %v", files, err)
	}
}

// TestLabelIssueCount sweep 的体检：真值不唯一的集必须被数出来（否则坏分母会伪装成"退步"）。
//
// 2026-11-29 实测：queries.jsonl 27/27 条真值不唯一（"记忆"出现在 278 个会话里），
// 它的 hit@1 5/27 结构性无意义，但 sweep 一直在报这个数字。
func TestLabelIssueCount(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 造一套：一条真值唯一（查询够长、只说一件事），一条真值不唯一（高频词）
	setPath := filepath.Join(t.TempDir(), "set.jsonl")
	rows := []map[string]any{
		{"q": "沙箱里跑构建脚本总失败该怎么改", "kind": "cjk", "expect": "", "sessions": []string{}, "truth": ""},
		{"q": "构建", "kind": "cjk2", "expect": "", "sessions": []string{}, "truth": ""},
	}
	var buf strings.Builder
	for _, r := range rows {
		b, _ := json.Marshal(r)
		buf.Write(b)
		buf.WriteString("\n")
	}
	if err := os.WriteFile(setPath, []byte(buf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	bad, total := labelIssueCount(db, setPath)
	if total == 0 {
		t.Fatalf("应能读出这套集（格式参考 needles 生成器）：%d", total)
	}
	if bad == 0 {
		t.Fatalf("「构建」这种高频词应被判为真值不唯一：bad=%d total=%d", bad, total)
	}
}

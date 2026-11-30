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

// TestBenchEvalMultiTruth 多真值：hit@k 认**任一个**真值，R@8 报**覆盖比例**。
//
// 为什么守这条：单真值集上 R@8 恒等于 hit@8，掺进平均只会稀释信号 —— 所以它的分母
// 只算多真值条目（单真值集必须是 "-"）。这条测试同时钉住"两个指标共用同一份真值"。
func TestBenchEvalMultiTruth(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "multi.jsonl")
	rows := []needle{
		// 真值：本 fixture 里只有一个会话，就把它自己当第二个真值（模拟"证据分布"）
		{Q: "沙箱里跑构建脚本", Kind: "multi",
			ExpectSessions: []string{"01cli0000-aaaa-bbbb-cccc-dddddddddddd", "ffffffff-0000-0000-0000-000000000000"}},
		// 单真值行：R@8 那一列必须是 "-"
		{Q: "沙箱", Kind: "path", Expect: "01cli0000-aaaa-bbbb-cccc-dddddddddddd"},
	}
	f, err := os.Create(set)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, r := range rows {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()

	out, err := runCLI(t, "bench", "eval", "--db", dbPath, "--set", set, "--show-miss", "0")
	if err != nil {
		t.Fatalf("bench eval: %v\n%s", err, out)
	}
	if !strings.Contains(out, "R@8") {
		t.Fatalf("表格该有 R@8 列：\n%s", out)
	}
	// 多真值行：读到 1/2 个真值 → 合计 R@8 = 0.50；命中任一个 → hit@1
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "| multi ") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("没有 multi 行：\n%s", out)
	}
	if !strings.Contains(line, "| 0.50 |") {
		t.Fatalf("多真值覆盖 1/2 应为 0.50：%s", line)
	}
	if strings.Contains(out, "| path | 1 | 0 ") {
		t.Fatalf("单真值行的 hit@1 不该变：\n%s", out)
	}
}

// TestVerifyMultiTruth verify 对多真值走"逐条还在/还提证据词"，不套唯一性判据。
func TestVerifyMultiTruth(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	live := "01cli0000-aaaa-bbbb-cccc-dddddddddddd"
	cases := []needle{
		// 好的一条：真值在库里，证据词也在
		{Q: "沙箱 构建", Kind: "multi", ExpectSessions: []string{live}, EvidenceTerms: []string{"沙箱"}},
		// 会话没了
		{Q: "沙箱 构建", Kind: "multi", ExpectSessions: []string{live, "ffffffff-dead-dead-dead-ffffffffffff"}},
		// 证据词已不在该会话里
		{Q: "沙箱 构建", Kind: "multi", ExpectSessions: []string{live}, EvidenceTerms: []string{"zzq不存在的证据词"}},
	}
	res, err := VerifySet(db, cases, nil)
	if err != nil {
		t.Fatalf("VerifySet: %v", err)
	}
	if len(res) != 3 {
		t.Fatalf("应回 3 条：%d", len(res))
	}
	if !res[0].OK {
		t.Fatalf("第一条该过：%s", res[0].Reason)
	}
	if res[1].OK || !strings.Contains(res[1].Reason, "不在库里") {
		t.Fatalf("真值会话缺失该报：%+v", res[1])
	}
	if res[2].OK || !strings.Contains(res[2].Reason, "证据词") {
		t.Fatalf("证据词失效该报：%+v", res[2])
	}
}

// TestGenMultiNeedles 多证据集生成：真值是**几个**会话，且证据词真的出现在它们里。
//
// 为什么守：这条路的真值是算出来的（"成员会话里出现过该页关键词"），不是人工标的 ——
// 算错了 R@8 就是假数（真值多一个，覆盖率就永远到不了 1）。
func TestGenMultiNeedles(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 造两个会话：都提 "es8311"，其中一个还提 "mobile"
	var srcID string
	if err := db.R().QueryRow(`SELECT id FROM sources LIMIT 1`).Scan(&srcID); err != nil {
		t.Fatalf("取源: %v", err)
	}
	mk := func(sid, text string) {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, facts_at)
			VALUES(?1, ?2, 'pi', 'p', 1, 0)`, sid, srcID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, hash, text_norm)
			VALUES(?1, 0, 1, 'user', 'turn', ?2, ?3, ?4)`, sid, text, "h-"+sid, strings.ToLower(text)); err != nil {
			t.Fatal(err)
		}
	}
	mk("s1-multi", "es8311 麦克风接线，mobile 端也看了一眼")
	mk("s2-multi", "es8311 的寄存器手册")
	// 再造一个只提别的词的会话（不该进真值）
	mk("s3-multi", "完全无关的一句话")

	if _, err := db.AddPage(store.Page{
		Project: "p", Slug: "mic", Question: "es8311 麦克风",
		ContentMD: "x", Keywords: "es8311 mobile 音频", Source: "manual",
		Sessions: []string{"s1-multi", "s2-multi"},
	}); err != nil {
		t.Fatalf("AddPage: %v", err)
	}

	got, err := genMultiNeedles(db)
	if err != nil {
		t.Fatalf("genMultiNeedles: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("该生成出多证据题")
	}
	for _, n := range got {
		if n.Kind != "multi" || len(n.ExpectSessions) < 2 {
			t.Fatalf("每条都该是多真值：%+v", n)
		}
		for _, sid := range n.ExpectSessions {
			if sid == "s3-multi" {
				t.Fatalf("没提证据词的会话不该进真值：%+v", n)
			}
		}
	}
	// 组合词 "es8311 · mobile" 的真值只该有 s1
	for _, n := range got {
		if n.Q == "es8311 · mobile" {
			if len(n.ExpectSessions) != 1 {
				t.Fatalf("只有 s1 同时提两个词：%+v", n.ExpectSessions)
			}
		}
	}
}

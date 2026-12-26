package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	if due := evalDue(db2); len(due) != 0 {
		t.Fatalf("刚跑完不该到期：%v", due)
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
	if due := evalDue(db4); len(due) != 1 || !strings.HasSuffix(due[0], "b.jsonl") {
		t.Fatalf("目录里有一套没成绩 → 只该补跑那一套（拿到 %v）", due)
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
	bad, total := labelIssueCount(db, setPath, "")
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
	// 同 TestBenchEvalSavesProvenance：评测落库与本机 preflight 环境无关，先关掉闸门
	t.Setenv("MNEMO_PREFLIGHT", "0")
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

// TestBenchEvalSavesProvenance v20：一次 `bench eval --save` 必须把"谁跑的、跑在哪"落进四列。
//
// 2026-12-06 复核的前提就是这个：成绩不可归因时，"库里的数是旧版本跑的"只能靠人记，
// 而文档、库内、真机三套数就是这么分叉的。
func TestBenchEvalSavesProvenance(t *testing.T) {
	// preflight 会读真实环境（本机 shell 常驻 MNEMO_RERANK_URL 时 probe 失败会硬拦）：
	// 评测落库的用例与前置校验无关，直接关掉闸门（2026-12-08 审查 low）。
	t.Setenv("MNEMO_PREFLIGHT", "0")
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "prov.jsonl")
	exp := "01cli0000-aaaa-bbbb-cccc-dddddddddddd"
	f, err := os.Create(set)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(f).Encode(needle{Q: "沙箱里跑构建脚本", Kind: "path", Expect: exp}); err != nil {
		t.Fatal(err)
	}
	f.Close()

	// 临时目录 = 快照/测试库的地盘，guardLiveDB 不拦
	out, err := runCLI(t, "bench", "eval", "--db", dbPath, "--set", set, "--save")
	if err != nil {
		t.Fatalf("bench eval: %v\n%s", err, out)
	}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	var tot *store.BenchResult
	for i := range rows {
		if rows[i].Kind == "合计" {
			tot = &rows[i]
		}
	}
	if tot == nil {
		t.Fatalf("没落成合计行：%+v", rows)
	}
	if tot.Version != version {
		t.Fatalf("mnemo_version = %q，期望 %q", tot.Version, version)
	}
	if tot.Commit != commit {
		t.Fatalf("build_commit = %q，期望 %q", tot.Commit, commit)
	}
	if tot.BinPath == "" {
		t.Fatal("bin_path 不该为空（它回答「这份成绩是谁跑出来的」）")
	}
	if !filepath.IsAbs(tot.Snapshot) {
		t.Fatalf("db_snapshot 应是绝对路径（拿到 %q）", tot.Snapshot)
	}
}

// TestBenchBaselineShow `bench baseline --show`：地板只认同版本行，别版本的行标出来但不作地板。
//
// 注意存储语义：同一套集 + 档位只留最近一次（SaveBenchResults 覆盖式写）。所以"库里同时有
// 两个版本的同套集成绩"这件事**不会发生** —— 真正会发生的是：装的是旧二进制、库里是新版本
// 跑出来的行。这时地板必须说清"这行不是本版本跑的"，否则 A/B 拿两个二进制比。
func TestBenchBaselineShow(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	// ① 另一套集：旧版本跑的（真实场景里这是升级前留下的那行）
	if err := db.SaveBenchResults("bench/golden/needles-950.jsonl", "pro", "", []store.BenchResult{
		{Kind: "合计", N: 684, Hit1: 629, Hit3: 634, Hit8: 636, MRR: 0.71},
	}, 680, store.BenchProvenance{Version: "v0.4.4", Commit: "old"}); err != nil {
		t.Fatal(err)
	}
	// ② 本版本：地板应该取这一行
	if err := db.SaveBenchResults("bench/golden/paraphrase-60.jsonl", "pro", "", []store.BenchResult{
		{Kind: "合计", N: 28, Hit1: 17, Hit3: 21, Hit8: 27, MRR: 0.72},
	}, 678, store.BenchProvenance{Version: version, Commit: commit, BinPath: "/usr/local/bin/mnemo", Snapshot: "/tmp/snap.db"}); err != nil {
		t.Fatal(err)
	}
	// ③ 同版本、**不同 commit**（另一个构建）：默认列表要标注，且 --md 不把它当地板
	// （2026-12-08 审查：默认列表只比 Version，同一条命令给了两种地板口径）。
	if err := db.SaveBenchResults("bench/golden/notes-20.jsonl", "pro", "", []store.BenchResult{
		{Kind: "合计", N: 20, Hit1: 1, Hit3: 2, Hit8: 3},
	}, 679, store.BenchProvenance{Version: version, Commit: "deadbee"}); err != nil {
		t.Fatal(err)
	}
	dbPath := db.Path()
	db.Close()

	out, err := runCLI(t, "bench", "baseline", "--db", dbPath)
	if err != nil {
		t.Fatalf("bench baseline: %v\n%s", err, out)
	}
	if !strings.Contains(out, version) || !strings.Contains(out, "17/21/27") {
		t.Fatalf("应列出本版本那行：\n%s", out)
	}
	// 旧版本行也要列出（便于对照），但必须标"非本版本"
	if !strings.Contains(out, "v0.4.4") || !strings.Contains(out, "非本版本") {
		t.Fatalf("别版本行应可见并标注：\n%s", out)
	}
	if !strings.Contains(out, "snap.db") {
		t.Fatalf("应显示快照名：\n%s", out)
	}
	// 同版本不同 commit：不能冒充本版本地板
	if !strings.Contains(out, "同版本不同构建") {
		t.Fatalf("同版本不同 commit 的行应标注：\n%s", out)
	}
	// --md 与默认列表同一口径：只收「版本 + commit」都相同的行
	md, err := runCLI(t, "bench", "baseline", "--db", dbPath, "--md")
	if err != nil {
		t.Fatalf("bench baseline --md: %v\n%s", err, md)
	}
	if strings.Contains(md, "notes-20") {
		t.Fatalf("--md 不该把别的构建的行当本版本地板：\n%s", md)
	}
	// --set 过滤
	out2, err := runCLI(t, "bench", "baseline", "--db", dbPath, "--set", "bench/golden/paraphrase-60.jsonl")
	if err != nil {
		t.Fatalf("bench baseline --set: %v\n%s", err, out2)
	}
	if strings.Contains(out2, "needles-950") {
		t.Fatalf("--set 应过滤掉别的集：\n%s", out2)
	}
}

// TestBenchBaselineUnattributed 没有版本标记的旧行只能标"不可归因"，不能当地板。
func TestBenchBaselineUnattributed(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("bench/golden/x.jsonl", "base", "", []store.BenchResult{
		{Kind: "合计", N: 10, Hit1: 1, Hit3: 2, Hit8: 3},
	}, 10, store.BenchProvenance{}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	out, err := runCLI(t, "bench", "baseline", "--db", db.Path())
	if err != nil {
		t.Fatalf("bench baseline: %v\n%s", err, out)
	}
	if !strings.Contains(out, "不可归因") {
		t.Fatalf("空版本行应标「不可归因」：\n%s", out)
	}
}

// TestBenchBaselineWriteDocRefuses 文档表不许被"单集"或"空表"覆盖（2026-12-07 审查 medium）。
//
// 这条是当天真踩过的：拿一个没版本印记的 dev 二进制跑 `bench baseline --write-doc`，
// 整张 8 套集的表被替换成 0 行，命令还打印"已写入"、exit 0 —— "数字口径的唯一出处"
// 就这样被一条只读命令悄悄清空了。
func TestBenchBaselineWriteDocRefuses(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	// 文档表按 <dir>/eval-sets.txt 的**在册集**核对，所以这里自带一份清单（两套集）。
	setDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setDir, "eval-sets.txt"), []byte("needles-950\nnotes-20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	needles := filepath.Join(setDir, "needles-950.jsonl")
	notes := filepath.Join(setDir, "notes-20.jsonl")
	if err := db.SaveBenchResults(needles, "base", "", []store.BenchResult{
		{Kind: "合计", N: 688, Hit1: 628, Hit3: 638, Hit8: 640},
	}, 700, store.BenchProvenance{Version: version, Commit: commit}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults(notes, "base", "", []store.BenchResult{
		{Kind: "合计", N: 20, Hit1: 7, Hit3: 10, Hit8: 10},
	}, 700, store.BenchProvenance{Version: version, Commit: commit}); err != nil {
		t.Fatal(err)
	}
	// 文档表是"两档并排"：只有 base 会被拒写（见下面 ②b），所以正常路径两档都要有。
	for _, set := range []string{needles, notes} {
		if err := db.SaveBenchResults(set, "pro", "", []store.BenchResult{
			{Kind: "合计", N: 20, Hit1: 9, Hit3: 10, Hit8: 10},
		}, 700, store.BenchProvenance{Version: version, Commit: commit}); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := db.Path()
	db.Close()

	const begin = "<!-- mnemo:baseline:begin（由 mnemo bench baseline --write-doc 生成，别手改）-->"
	const end = "<!-- mnemo:baseline:end -->"
	doc := filepath.Join(t.TempDir(), "baseline.md")
	body := "# 基线\n\n" + begin + "\n\n> 旧表\n\n| 集 | n |\n|---|---|\n| needles-950 | 688 |\n\n" + end + "\n"
	if err := os.WriteFile(doc, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	// ① 带 --set：拒写，且文档一个字节都不变
	if out, err := runCLI(t, "bench", "baseline", "--db", dbPath, "--set", notes, "--write-doc", doc); err == nil {
		t.Fatalf("单集写文档应报错，实际成功：\n%s", out)
	}
	if got, _ := os.ReadFile(doc); string(got) != body {
		t.Fatalf("单集被写进去了：\n%s", got)
	}

	// ②b 缺整档：拒写（一次只钉一档会把另半张表抹成 —）
	// 2026-12-08 审查：拒写以前只判 len(rows)==0，只跑 base 也能 exit 0 覆盖唯一出处。
	half := filepath.Join(t.TempDir(), "half.db")
	hdb, err := store.Open(half)
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range []string{needles, notes} {
		if err := hdb.SaveBenchResults(set, "base", "", []store.BenchResult{
			{Kind: "合计", N: 10, Hit1: 5, Hit3: 8, Hit8: 9},
		}, 700, store.BenchProvenance{Version: version, Commit: commit}); err != nil {
			t.Fatal(err)
		}
	}
	hdb.Close()
	if out, err := runCLI(t, "bench", "baseline", "--db", half, "--write-doc", doc); err == nil {
		t.Fatalf("缺 pro 整档应拒写，实际成功：\n%s", out)
	} else if !strings.Contains(err.Error(), "tiers base,pro") {
		t.Fatalf("拒写提示要给出两档重跑命令：%v", err)
	}
	if got, _ := os.ReadFile(doc); string(got) != body {
		t.Fatalf("半表被写进去了：\n%s", got)
	}

	// ② 正常路径：全部在册集一起写
	out, err := runCLI(t, "bench", "baseline", "--db", dbPath, "--write-doc", doc)
	if err != nil {
		t.Fatalf("本版本有成绩时应写成功：%v\n%s", err, out)
	}
	first, _ := os.ReadFile(doc)
	if !strings.Contains(string(first), "needles-950") || !strings.Contains(string(first), "notes-20") {
		t.Fatalf("写出来的表应同时含两套集：\n%s", first)
	}

	// ③ 本版本一行成绩都没有（换了个二进制 = 换了版本）：拒写，文档保持上一版
	old := filepath.Join(t.TempDir(), "mnemo-old.db")
	odb, err := store.Open(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := odb.SaveBenchResults("bench/golden/needles-950.jsonl", "base", "", []store.BenchResult{
		{Kind: "合计", N: 684, Hit1: 629, Hit3: 634, Hit8: 636},
	}, 680, store.BenchProvenance{Version: "v0.0.1-old"}); err != nil {
		t.Fatal(err)
	}
	odb.Close()
	if out, err := runCLI(t, "bench", "baseline", "--db", old, "--write-doc", doc); err == nil {
		t.Fatalf("本版本 0 行时应报错，实际成功：\n%s", out)
	}
	if got, _ := os.ReadFile(doc); string(got) != string(first) {
		t.Fatalf("0 行时不该动文档：\n%s", got)
	}
}

// TestBaselineRowsKeepsModesApart 同一 (集, 档位) 下不同 mode 的成绩不许互相顶掉。
//
// 2026-12-07 审查 low：去重 key 只有 (set,tier)，`--mode orient --save` 与默认 mode 的行
// 会按 created_at 谁新显示谁，而两者分母可以不同（库里 multi-pages/pro 就是 n=20 与 n=14）。
func TestBaselineRowsKeepsModesApart(t *testing.T) {
	all := []store.BenchResult{
		{Set: "bench/golden/multi-pages.jsonl", Tier: "pro", Kind: "合计", Mode: "", Version: "v9", N: 14, Hit1: 7},
		{Set: "bench/golden/multi-pages.jsonl", Tier: "pro", Kind: "合计", Mode: "orient", Version: "v9", N: 20, Hit1: 3},
	}
	rows := baselineRows(all, "v9", "", "")
	if len(rows) != 1 {
		t.Fatalf("应只有一套集：%+v", rows)
	}
	m := rows[0]
	if m.n != 14 || m.pro == nil || m.pro.N != 14 || m.pro.Hit1 != 7 {
		t.Fatalf("文档表应取默认 mode 那行（n=14 / hit@1 7），拿到 %+v", m)
	}
	if len(m.others) != 1 || m.others[0].Mode != "orient" {
		t.Fatalf("orient 的行应进 others 备查：%+v", m.others)
	}
}

// TestBenchBaselinePromoteKeepsCreatedAt promote 只搬行、不改时间戳，且拒绝同库搬运。
//
// 2026-12-08 审查 medium：以前 SaveBenchResults 一律用 now 作 created_at，上周的快照
// 被搬进活库后就"刚跑过"，evalDue / doctor 的过期判定因此永远不触发；`--promote` 传同一个库
// 也没有 sameFile 校验，等于纯刷时间戳。
func TestBenchBaselinePromoteKeepsCreatedAt(t *testing.T) {
	dir := t.TempDir()
	snapPath := filepath.Join(dir, "snap.db")
	snap, err := store.Open(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-72 * time.Hour).UnixMilli()
	if err := snap.SaveBenchResults("bench/golden/needles-950.jsonl", "base", "", []store.BenchResult{
		{Kind: "合计", N: 688, Hit1: 600, Hit3: 630, Hit8: 640, CreatedAt: when},
	}, 700, store.BenchProvenance{Version: version, Commit: commit, Snapshot: snapPath}); err != nil {
		t.Fatal(err)
	}
	snap.Close()

	livePath := filepath.Join(dir, "live.db")
	live, err := store.Open(livePath)
	if err != nil {
		t.Fatal(err)
	}
	live.Close()

	if out, err := runCLI(t, "bench", "baseline", "--db", livePath, "--promote", snapPath); err != nil {
		t.Fatalf("promote: %v\n%s", err, out)
	}
	rdb, err := store.OpenRead(livePath)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	rows, err := rdb.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("活库应有 1 行：%+v", rows)
	}
	if rows[0].CreatedAt != when {
		t.Fatalf("promote 应保留原 created_at（%d），拿到 %d", when, rows[0].CreatedAt)
	}

	// 源与目标是同一个库：拒跑（否则只是把行重写一遍）
	if out, err := runCLI(t, "bench", "baseline", "--db", livePath, "--promote", livePath); err == nil {
		t.Fatalf("同库 promote 应报错，实际成功：\n%s", out)
	}
}

// TestBaselineDocBlockRerank 文档表头部必须写重排口径；同档位口径不一致/降级过就要明说不可比。
//
// 纪律③（docs/实测与基线.md §0）：重排是纯重排器，只动 @1 不动 @8 —— 不知道它开没开，
// "hit@1 掉了"就无法归因。另：**base 档零模型（重排恒 off），与 pro 的 on-local 不是不一致**，
// 因此表头按档位分开写（2026-12-08 审查：只按环境变量记，base 行全被标成 on-local）。
func TestBaselineDocBlockRerank(t *testing.T) {
	rows := []baselineMatrix{
		{
			set: "/tmp/needles-950.jsonl", n: 688,
			base: &store.BenchResult{Kind: "合计", N: 688, Hit1: 1, Hit3: 2, Hit8: 3, Rerank: "off"},
			pro:  &store.BenchResult{Kind: "合计", N: 688, Hit1: 2, Hit3: 3, Hit8: 4, Rerank: "on-local", RerankDegraded: 3},
		},
	}
	got := baselineDocBlock(rows, "2026-12-08 15:00", "v9", "abc", true)
	if !strings.Contains(got, "base=off") || !strings.Contains(got, "pro=on-local") {
		t.Fatalf("两档应按档位分别写口径：\n%s", got)
	}
	if strings.Contains(got, "不一致") {
		t.Fatalf("base=off / pro=on-local 是设计差异，不该报不一致：\n%s", got)
	}
	if !strings.Contains(got, "降级 3 次") || !strings.Contains(got, "不可归因") {
		t.Fatalf("降级过要标不可归因：\n%s", got)
	}

	// 同档位内不一致（两套集的 pro 口径不同）：必须标出来
	rows = append(rows, baselineMatrix{
		set: "/tmp/other.jsonl", n: 10,
		base: &store.BenchResult{Kind: "合计", N: 10, Rerank: "off"},
		pro:  &store.BenchResult{Kind: "合计", N: 10, Rerank: "off"},
	})
	got = baselineDocBlock(rows, "2026-12-08 15:00", "v9", "abc", true)
	if !strings.Contains(got, "pro 不一致") {
		t.Fatalf("同档位内口径不同必须标出来：\n%s", got)
	}

	// 旧行（v23 之前）：全部没记录 → 明说未记录
	for _, m := range rows {
		if m.base != nil {
			m.base.Rerank = ""
		}
		if m.pro != nil {
			m.pro.Rerank = ""
			m.pro.RerankDegraded = 0
		}
	}
	got = baselineDocBlock(rows, "2026-12-08 15:00", "v9", "abc", true)
	if !strings.Contains(got, "重排未记录") {
		t.Fatalf("没有重排记录时要明说：\n%s", got)
	}
}

// TestRerankStateOf base 档零模型：即使配了重排地址，base 也从未重排（2026-12-08 审查）。
//
// 以前只看 MNEMO_RERANK_URL，真库里 8 套集的 base 行全被记成 on-local ——
// v23 这一列的核心用途（回答"这条数当时重排开没开"）当场失效。
func TestRerankStateOf(t *testing.T) {
	t.Setenv("MNEMO_TIER", "") // 不让环境里的档位覆盖污染判定
	t.Setenv("MNEMO_RERANK_URL", "http://127.0.0.1:18202/rerank")
	if got := rerankStateOf("base"); got != "off" {
		t.Fatalf("base 档是零模型铁律，应记 off，拿到 %q", got)
	}
	if got := rerankStateOf("pro"); got != "on-local" {
		t.Fatalf("pro 档 + 本机地址应记 on-local，拿到 %q", got)
	}
	t.Setenv("MNEMO_RERANK_URL", "https://example.com/rerank")
	if got := rerankStateOf("pro"); got != "on-remote" {
		t.Fatalf("远端地址应记 on-remote，拿到 %q", got)
	}
	t.Setenv("MNEMO_RERANK_URL", "")
	if got := rerankStateOf("pro"); got != "off" {
		t.Fatalf("没配地址应记 off，拿到 %q", got)
	}
}

// TestBaselineDocBlockEmptyRows 零行地板不能谎报原因（2026-12-08 审查两轮）。
//
// 两种零行要分开说：① 库里一条成绩都没有 → 指向评测命令；② 有成绩但身份（版本+commit）
// 不匹配 → 才是"换构建"。以前统统说成"活库/旧行"，默认列表那边又说"先跑 bench eval"，
// 同一状态两种归因。
func TestBaselineDocBlockEmptyRows(t *testing.T) {
	// ① 全新库：没有任何成绩行
	got := baselineDocBlock(nil, "2026-12-08 16:30", "v0.0.1-dev", "none", false)
	if !strings.Contains(got, "还没有任何成绩行") {
		t.Fatalf("全新库应指向评测命令：\n%s", got)
	}
	for _, want := range []string{"db backup", "bench eval", "promote"} {
		if !strings.Contains(got, want) {
			t.Fatalf("提示链条缺 %q（活库上直接 eval 会被 guardLiveDB 拒）：\n%s", want, got)
		}
	}
	if strings.Contains(got, "换构建") {
		t.Fatalf("没有成绩时不该说「换构建」：\n%s", got)
	}

	// ② 有成绩但身份不匹配
	got = baselineDocBlock(nil, "2026-12-08 16:30", "v0.0.1-dev", "none", true)
	if !strings.Contains(got, "没有 v0.0.1-dev@none 的成绩行") || !strings.Contains(got, "--promote") {
		t.Fatalf("身份不匹配要直说并给出路：\n%s", got)
	}
	for _, bad := range []string{"活库/旧行", "v23 之前的旧行", "schema v"} {
		if strings.Contains(got, bad) {
			t.Fatalf("不该出现 %q 这句归因：\n%s", bad, got)
		}
	}
}

// TestBenchBaselineNormalizedTrace 读路径归一必须留痕：列表记一行、--json 带原值。
func TestBenchBaselineNormalizedTrace(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	// 模拟 a7b3ee4 写坏的行：base 档却记 on-local/9
	if err := db.SaveBenchResults("bench/golden/needles-950.jsonl", "base", "", []store.BenchResult{
		{Kind: "合计", N: 10, Hit1: 5, Hit3: 8, Hit8: 9},
	}, 100, store.BenchProvenance{Version: version, Commit: commit, Rerank: "on-local", RerankDegraded: 9}); err != nil {
		t.Fatal(err)
	}
	dbPath := db.Path()
	db.Close()

	out, err := runCLI(t, "bench", "baseline", "--db", dbPath)
	if err != nil {
		t.Fatalf("bench baseline: %v\n%s", err, out)
	}
	if !strings.Contains(out, "重排口径按档位归一") || !strings.Contains(out, "1 行") {
		t.Fatalf("归一要在列表里留痕：\n%s", out)
	}
	js, err := runCLI(t, "bench", "baseline", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("bench baseline --json: %v\n%s", err, js)
	}
	if !strings.Contains(js, `"rerank_state":"off"`) || !strings.Contains(js, `"rerank_state_raw":"on-local"`) {
		t.Fatalf("--json 要同时给归一值与盘上原值：\n%s", js)
	}
}

// TestPromoteKeepsRerankRaw promote 是唯一跨库写通道：必须搬**盘上原值**，不能搬归一后的视图。
//
// 2026-12-08 审查：以前 promote 用 LatestBenchResults 归一后的 r.Rerank/r.RerankDegraded 落库，
// 源库 base 行 on-local/9 经搬运变成 off/0，"按档位归一"的提示与原证据同时消失。
func TestPromoteKeepsRerankRaw(t *testing.T) {
	dir := t.TempDir()
	snapPath := filepath.Join(dir, "snap.db")
	snap, err := store.Open(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.SaveBenchResults("bench/golden/needles-950.jsonl", "base", "", []store.BenchResult{
		{Kind: "合计", N: 10, Hit1: 5, Hit3: 8, Hit8: 9},
	}, 100, store.BenchProvenance{Version: version, Commit: commit, Snapshot: snapPath,
		Rerank: "on-local", RerankDegraded: 9}); err != nil {
		t.Fatal(err)
	}
	snap.Close()

	livePath := filepath.Join(dir, "live.db")
	live, err := store.Open(livePath)
	if err != nil {
		t.Fatal(err)
	}
	live.Close()

	if out, err := runCLI(t, "bench", "baseline", "--db", livePath, "--promote", snapPath); err != nil {
		t.Fatalf("promote: %v\n%s", err, out)
	}
	// 目标库盘上应是原值（不是归一后的 off/0）
	db, err := store.OpenRead(livePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var state string
	var degraded int
	if err := db.R().QueryRow(`SELECT rerank_state, rerank_degraded FROM bench_results`).Scan(&state, &degraded); err != nil {
		t.Fatal(err)
	}
	if state != "on-local" || degraded != 9 {
		t.Fatalf("promote 应保留盘上原值 on-local/9，实际 %q/%d", state, degraded)
	}
	// 读视图仍是 off/0，且原值在 raw 里（列表会显示"按档位归一"）
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Rerank != "off" || rows[0].RerankRaw != "on-local" || rows[0].RerankDegradedRaw != 9 {
		t.Fatalf("读视图应 off + 原值 on-local/9：%+v", rows)
	}
}

// TestBenchAutoFreezeRunPromote `bench auto`：冻结快照 → 在快照上跑 → 搬回活库。
//
// 为什么要有它（2026-12-08 审查）：maintain 与 UI 以前直接 spawn `bench eval/sweep --db 活库`，
// 会被 guardLiveDB/preflight 拒，后台任务注定失败。这条用例把整条链走一遍。
func TestBenchAutoFreezeRunPromote(t *testing.T) {
	t.Setenv("MNEMO_PREFLIGHT", "0") // 不依赖机器负载
	t.Setenv("MNEMO_HOME", t.TempDir())
	dbPath, _ := fixtureDB(t)
	set := filepath.Join(t.TempDir(), "auto.jsonl")
	body := `{"q":"沙箱里跑构建脚本","kind":"path","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd"}
`
	if err := os.WriteFile(set, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "bench", "auto", "--db", dbPath, "--set", set, "--quiet")
	if err != nil {
		t.Fatalf("bench auto: %v\n%s", err, out)
	}
	for _, want := range []string{"已冻结快照", "已把", "搬回"} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺 %q（要能看出走了快照链路）：\n%s", want, out)
		}
	}
	// --quiet 也要留下每集成绩行（日志是后台任务唯一的证据）
	if !strings.Contains(out, "合计") {
		t.Fatalf("--quiet 也要留 | 合计 | 行：\n%s", out)
	}
	// 快照落在 MNEMO_HOME/weekly-snap，用**与周任务 glob 互斥的名字**（bench-auto- 不以 mnemo- 开头）
	snaps, err := filepath.Glob(filepath.Join(os.Getenv("MNEMO_HOME"), "weekly-snap", "bench-auto-*.db"))
	if err != nil || len(snaps) != 1 {
		t.Fatalf("应留下 1 份 bench-auto- 快照：%v %v", snaps, err)
	}
	if weekly, _ := filepath.Glob(filepath.Join(os.Getenv("MNEMO_HOME"), "weekly-snap", "mnemo-[0-9]*.db")); len(weekly) != 0 {
		t.Fatalf("不该写出周任务族的快照名：%v", weekly)
	}
	if _, ok := readSnapshotMarker(snaps[0]); !ok {
		t.Fatalf("快照缺冻结名片：%s", snaps[0])
	}
	// 活库拿得到成绩（promote 成功），且 created_at 是测量时刻（不是搬进去的 now）
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	var got *store.BenchResult
	for i := range rows {
		if rows[i].Kind == "合计" && filepath.Base(rows[i].Set) == "auto.jsonl" {
			got = &rows[i]
		}
	}
	if got == nil {
		t.Fatalf("活库里没有 auto.jsonl 的成绩：%+v", rows)
	}
	if got.N != 1 || got.Hit1 != 1 {
		t.Fatalf("成绩不对：%+v", got)
	}
}

// TestBenchAutoTiersBoth 钉地板必须两档一起：`--tiers base,pro` 在同一份快照上跑两遍。
//
// 2026-12-08 审查：纪律④/发布提示只给了单条 `bench auto --files …`，而它一次只跑一档 ——
// 只钉 base 后 `--md` 少掉整列 pro，`--write-doc` 以前还会 exit 0 覆盖文档表。
func TestBenchAutoTiersBoth(t *testing.T) {
	t.Setenv("MNEMO_PREFLIGHT", "0")
	t.Setenv("MNEMO_HOME", t.TempDir())
	t.Setenv("MNEMO_TIER", "")
	dbPath, _ := fixtureDB(t)
	set := filepath.Join(t.TempDir(), "tiers.jsonl")
	body := `{"q":"沙箱里跑构建脚本","kind":"path","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd"}
`
	if err := os.WriteFile(set, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "auto", "--db", dbPath, "--set", set, "--tiers", "base,pro", "--quiet")
	if err != nil {
		t.Fatalf("bench auto --tiers: %v\n%s", err, out)
	}
	if !strings.Contains(out, "两档") {
		t.Fatalf("应打出两档口径：\n%s", out)
	}
	// 同一份快照跑两档：只该留 1 份快照
	snaps, _ := filepath.Glob(filepath.Join(os.Getenv("MNEMO_HOME"), "weekly-snap", "bench-auto-*.db"))
	if len(snaps) != 1 {
		t.Fatalf("两档应共用同一份快照：%v", snaps)
	}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		if r.Kind == "合计" && filepath.Base(r.Set) == "tiers.jsonl" {
			got[r.Tier] = true
		}
	}
	if !got["base"] || !got["pro"] {
		t.Fatalf("活库应同时有 base 与 pro 的成绩：%v", got)
	}
	// 环境变量要还原（auto 内部会临时设 MNEMO_TIER）
	if v := os.Getenv("MNEMO_TIER"); v != "" {
		t.Fatalf("auto 跑完应还原 MNEMO_TIER，实际 %q", v)
	}
	// 非法档位直接报错
	if out, err := runCLI(t, "bench", "auto", "--db", dbPath, "--set", set, "--tiers", "base,foo"); err == nil {
		t.Fatalf("非法档位应报错：\n%s", out)
	}
}

// TestBenchAutoAllAndDedupTiers --all 按 eval-sets.txt 的在册集跑；--tiers 重复档位只跑一次。
//
// 2026-12-08 审查：钉地板只能手抄 --files 时，漏一套不会有任何报错（文档表少一行、命令
// 照样 exit 0）；`--tiers base,base` 也会把同一档跑两遍。
func TestBenchAutoAllAndDedupTiers(t *testing.T) {
	t.Setenv("MNEMO_PREFLIGHT", "0")
	t.Setenv("MNEMO_HOME", t.TempDir())
	t.Setenv("MNEMO_TIER", "")
	dbPath, _ := fixtureDB(t)

	setDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setDir, "eval-sets.txt"),
		[]byte("# 注释\nset-a\nset-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `{"q":"沙箱里跑构建脚本","kind":"path","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd"}
`
	for _, n := range []string{"set-a", "set-b"} {
		if err := os.WriteFile(filepath.Join(setDir, n+".jsonl"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 重复档位：只应跑一遍（否则后者覆盖前者，日志也会出现两轮）
	out, err := runCLI(t, "bench", "auto", "--db", dbPath, "--dir", setDir, "--all",
		"--tiers", "base,base", "--quiet")
	if err != nil {
		t.Fatalf("bench auto --all: %v\n%s", err, out)
	}
	// 真跑也要打出解析到的清单路径：兜底捡到另一份 eval-sets.txt 时能归因（2026-12-09 审查）
	if want := "清单：" + filepath.Join(setDir, "eval-sets.txt"); !strings.Contains(out, want) {
		t.Fatalf("真跑输出缺清单路径 %q：\n%s", want, out)
	}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ set, tier string }
	got := map[key]bool{}
	for _, r := range rows {
		if r.Kind == "合计" {
			got[key{setBaseName(r.Set), r.Tier}] = true
		}
	}
	if !got[key{"set-a", "base"}] || !got[key{"set-b", "base"}] {
		t.Fatalf("--all 应把两套在册集都跑上：%v", got)
	}
	if len(got) != 2 {
		t.Fatalf("重复档位不该产生额外行：%v", got)
	}

	// 没有 eval-sets.txt 的目录：直接报错（而不是静默跑 0 套）
	if out, err := runCLI(t, "bench", "auto", "--db", dbPath, "--dir", t.TempDir(), "--all"); err == nil {
		t.Fatalf("缺 eval-sets.txt 应报错：\n%s", out)
	}
}

// TestBenchBaselineWriteDocRefusesMissingSet 在册集少了就不许写文档表。
//
// 2026-12-08 审查：漏跑一套集时，文档表会把那一行**整行抹掉**，而命令 exit 0 ——
// "数字口径的唯一出处"就这样少了一套集，且没人看得出来。
func TestBenchBaselineWriteDocRefusesMissingSet(t *testing.T) {
	setDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setDir, "eval-sets.txt"),
		[]byte("set-a\nset-b\nset-c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"set-a", "set-b"} { // set-c 没跑
		for _, tr := range []string{"base", "pro"} {
			if err := db.SaveBenchResults(filepath.Join(setDir, n+".jsonl"), tr, "", []store.BenchResult{
				{Kind: "合计", N: 10, Hit1: 5, Hit3: 8, Hit8: 9},
			}, 100, store.BenchProvenance{Version: version, Commit: commit}); err != nil {
				t.Fatal(err)
			}
		}
	}
	dbPath := db.Path()
	db.Close()

	doc := filepath.Join(t.TempDir(), "baseline.md")
	body := "<!-- mnemo:baseline:begin（由 mnemo bench baseline --write-doc 生成，别手改）-->\n\n> 旧表\n\n<!-- mnemo:baseline:end -->\n"
	if err := os.WriteFile(doc, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "baseline", "--db", dbPath, "--write-doc", doc)
	if err == nil {
		t.Fatalf("缺在册集应拒写：\n%s", out)
	}
	if !strings.Contains(err.Error(), "set-c") {
		t.Fatalf("拒写要点名缺了哪套集：%v", err)
	}
	if got, _ := os.ReadFile(doc); string(got) != body {
		t.Fatalf("拒写时文档不该被改：\n%s", got)
	}
}

// TestBenchAutoDry --dry 只打印计划：不冻结快照、不评测、不落库。
//
// 2026-12-08：验证 `--all` 兜底时误触发了一次真评测（8 套 + 1 GB 快照）。dry-run 让
// "会跑什么"在动手前就能看一遍（集清单/档位/快照目录），也顺手标出缺文件的集。
func TestBenchAutoDry(t *testing.T) {
	t.Setenv("MNEMO_PREFLIGHT", "0")
	t.Setenv("MNEMO_HOME", t.TempDir())
	t.Setenv("MNEMO_TIER", "")
	dbPath, _ := fixtureDB(t)

	setDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setDir, "eval-sets.txt"), []byte("set-a\nset-ghost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `{"q":"沙箱里跑构建脚本","kind":"path","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd"}
`
	if err := os.WriteFile(filepath.Join(setDir, "set-a.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// set-ghost 故意不建：dry 要标出来

	out, err := runCLI(t, "bench", "auto", "--db", dbPath, "--dir", setDir, "--all",
		"--tiers", "base,pro", "--dry")
	if err != nil {
		t.Fatalf("bench auto --dry: %v\n%s", err, out)
	}
	for _, want := range []string{"dry：不冻结", "base / pro", "set-a.jsonl", "set-ghost.jsonl", "文件不存在"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry 输出缺 %q：\n%s", want, out)
		}
	}
	// 没有快照产生
	if snaps, _ := filepath.Glob(filepath.Join(os.Getenv("MNEMO_HOME"), "weekly-snap", "*.db")); len(snaps) != 0 {
		t.Fatalf("dry 不该冻结快照：%v", snaps)
	}
	// 没有成绩落库
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("dry 不该落库：%+v", rows)
	}
}

// TestBaselineDocBlockLiveDBSnapshot 活库不能被当成快照写进文档（2026-12-08 审查 medium）。
//
// 非空 Snapshot ≠ 快照：benchProvenance 对活库也记绝对路径。以前只看"非空"就写
// 「· 快照 `live.db`」，等于在"数字口径的唯一出处 + 纪律①只在快照上量"那一页
// 把活库数标成快照。判定必须走 readSnapshotMarker（同 --md 表格那一列）。
func TestBaselineDocBlockLiveDBSnapshot(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.db")
	if err := os.WriteFile(live, []byte("not a db"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(dir, "bench-auto-20261209-031217-34549.db")
	if err := os.WriteFile(snap, []byte("not a db"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeSnapshotMarker(snap, live, store.SchemaVersion); err != nil {
		t.Fatal(err)
	}

	rows := []baselineMatrix{{
		set: "/tmp/needles-950.jsonl", n: 688,
		base: &store.BenchResult{Kind: "合计", N: 688, Hit1: 628, Hit3: 638, Hit8: 640, Rerank: "off", Snapshot: live},
		pro:  &store.BenchResult{Kind: "合计", N: 688, Hit1: 632, Hit3: 641, Hit8: 643, Rerank: "on-local", Snapshot: live},
	}}
	got := baselineDocBlock(rows, "2026-12-09 04:00", "v9", "abc", true)
	if strings.Contains(got, "快照 `live.db`") {
		t.Fatalf("活库被标成快照：\n%s", got)
	}
	if !strings.Contains(got, "活库/未冻结") {
		t.Fatalf("无名片要明说活库/未冻结（不可归因）：\n%s", got)
	}

	// 有名片的快照：照常写「快照 `名字`」
	for _, r := range []*store.BenchResult{rows[0].base, rows[0].pro} {
		r.Snapshot = snap
	}
	got = baselineDocBlock(rows, "2026-12-09 04:00", "v9", "abc", true)
	if !strings.Contains(got, "快照 `"+filepath.Base(snap)+"`") {
		t.Fatalf("有名片的快照要写出名字：\n%s", got)
	}
}

// TestBenchBaselineWriteDocDirtyVersion --write-doc 必须与 doctor 共用同一处 -dirty 退化
// （2026-12-08 审查 medium）。
//
// 开发构建上 doctor 会退化到去 `-dirty` 的版本核对并提示「跑 --write-doc」；而这条命令
// 以前只认严格版本，同一条提示原样执行必失败（"库里没有本版本的成绩行"）——
// 用户拿不到出路，文档表也永远更新不了。
func TestBenchBaselineWriteDocDirtyVersion(t *testing.T) {
	oldV, oldC := version, commit
	version, commit = "v9.9.9-dirty", "c0ffee"
	defer func() { version, commit = oldV, oldC }()

	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	// 文档表按 <dir>/eval-sets.txt 的在册集核对，自带一份两套集的清单
	setDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setDir, "eval-sets.txt"), []byte("needles-950\nnotes-20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 库里只有**去掉 -dirty** 的 v9.9.9 行（模拟"上周用发版二进制跑的成绩"）
	for _, set := range []string{filepath.Join(setDir, "needles-950.jsonl"), filepath.Join(setDir, "notes-20.jsonl")} {
		for tier, r := range map[string]store.BenchResult{
			"base": {Kind: "合计", N: 688, Hit1: 628, Hit3: 638, Hit8: 640},
			"pro":  {Kind: "合计", N: 688, Hit1: 632, Hit3: 641, Hit8: 643},
		} {
			if err := db.SaveBenchResults(set, tier, "", []store.BenchResult{r},
				700, store.BenchProvenance{Version: "v9.9.9", Commit: "c0ffee"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	dbPath := db.Path()
	db.Close()

	const begin = "<!-- mnemo:baseline:begin（由 mnemo bench baseline --write-doc 生成，别手改）-->"
	const end = "<!-- mnemo:baseline:end -->"
	doc := filepath.Join(t.TempDir(), "baseline.md")
	if err := os.WriteFile(doc, []byte("# 基线\n\n"+begin+"\n\n> 旧表\n\n"+end+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "bench", "baseline", "--db", dbPath, "--write-doc", doc)
	if err != nil {
		t.Fatalf("dirty 版本应退化到去 -dirty 的 v9.9.9 写文档，实际报错：%v\n%s", err, out)
	}
	body, _ := os.ReadFile(doc)
	if !strings.Contains(string(body), "mnemo v9.9.9`（commit `c0ffee`）") {
		t.Fatalf("块首要写**实际用的**版本 v9.9.9：\n%s", body)
	}
	if strings.Contains(string(body), "v9.9.9-dirty") {
		t.Fatalf("退化后不该再把 -dirty 写进块首（那是没成绩的身份）：\n%s", body)
	}
	if !strings.Contains(out, "版本 v9.9.9") {
		t.Fatalf("命令输出要写明用的是哪个版本：%s", out)
	}
}

// TestVerifyAppendExcludesRefusesWithoutTruth 真值保护为空时 --append-excludes 必须拒绝写盘。
//
// 为什么钉（2026-12-12 审查）：只警告就继续追加，等于在零保护下把「其它题的真值」当脏会话
// 写进排除表 —— 那些题之后的命中会被永久拦掉，且全程没有提示。确需零保护要显式
// --allow-no-truth，把代价写进命令行。
func TestVerifyAppendExcludesRefusesWithoutTruth(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	live := "01cli0000-aaaa-bbbb-cccc-dddddddddddd"
	var srcID string
	if err := db.R().QueryRow(`SELECT id FROM sources LIMIT 1`).Scan(&srcID); err != nil {
		t.Fatal(err)
	}
	// 第二条会话带同一句题面 → n=2 →「真值不唯一」，从而走到 append 分支
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, facts_at)
		VALUES('s-other', ?1, 'pi', 'p', 1, 0)`, srcID); err != nil {
		t.Fatal(err)
	}
	text := "沙箱里跑构建脚本总失败"
	if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, hash, text_norm)
		VALUES('s-other', 0, 1, 'user', 'turn', ?1, 'h-other', ?1)`, text); err != nil {
		t.Fatal(err)
	}
	db.Close()

	dir := t.TempDir()
	setPath := filepath.Join(dir, "one.jsonl")
	if err := os.WriteFile(setPath, []byte(`{"q":"`+text+`","kind":"freshness","expect_session":"`+live+`"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exclPath := filepath.Join(dir, "exclude-sessions.txt")
	const orig = "# 没有条目\n"
	if err := os.WriteFile(exclPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"bench", "verify", "--db", dbPath, "--set", setPath,
		"--exclude-file", exclPath, "--expect-dir", filepath.Join(dir, "没有这个目录"), "--append-excludes"}
	out, err := runCLI(t, args...)
	if err == nil || !strings.Contains(err.Error(), "--allow-no-truth") {
		t.Fatalf("零真值保护下追加排除会话应被拒绝（提示 --allow-no-truth）：err=%v\n%s", err, out)
	}
	if raw, rerr := os.ReadFile(exclPath); rerr != nil || string(raw) != orig {
		t.Fatalf("被拒绝时不得改排除表：%q err=%v", raw, rerr)
	}
	out, err = runCLI(t, append(args, "--allow-no-truth")...)
	if err != nil {
		t.Fatalf("显式 --allow-no-truth 时应照常追加：%v\n%s", err, out)
	}
	raw, _ := os.ReadFile(exclPath)
	if !strings.Contains(string(raw), "s-other") {
		t.Fatalf("显式允许后应把脏会话追加进排除表：\n%s", raw)
	}
}

// TestClassifyMissThreeClasses 漏召归因三条分支（beyond_k / dropped_gate / semantic_gap）
// 是 `bench eval --diagnose` 的输出契约：判据改了这里先红，别让归因和实际闸门口径漂移。
func TestClassifyMissThreeClasses(t *testing.T) {
	cases := []struct {
		name    string
		rank    int
		inPool  bool
		pseudo  bool
		cov     float64
		wantCls string
		wantHas string
	}{
		{"池里排后面", 7, true, false, 0, "beyond_k", "rank@40=7"},
		{"覆盖够却没进池", 0, false, false, 0.62, "dropped_gate", "覆盖 0.62"},
		{"覆盖不够", 0, false, false, 0.21, "semantic_gap", "覆盖 0.21"},
		{"边界 0.5 算闸门", 0, false, false, 0.5, "dropped_gate", "覆盖 0.50"},
		{"伪会话无覆盖度", 0, false, true, 0, "semantic_gap", "伪会话"},
	}
	for _, c := range cases {
		cls, detail := classifyMiss(c.rank, c.inPool, c.pseudo, c.cov)
		if cls != c.wantCls {
			t.Errorf("%s: class=%q want %q (detail=%q)", c.name, cls, c.wantCls, detail)
		}
		if !strings.Contains(detail, c.wantHas) {
			t.Errorf("%s: detail=%q 应包含 %q", c.name, detail, c.wantHas)
		}
	}
}

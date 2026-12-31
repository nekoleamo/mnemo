package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// TestCalibrateWritesRollbackableWeights 校准产物必须是"可 source 的 shell 片段"：
// 它不写库、不改变默认行为，删掉即回滚 —— 与"默认值零代价"的纪律一致。
func TestCalibrateWritesRollbackableWeights(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// fixture 只有一个会话 —— 再造两个，否则 12 条查询全指向同一目标，校准无意义
	for _, extra := range []string{"s-cal-a", "s-cal-b"} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p', 1, '校准用会话', 1)`, extra); err != nil {
			t.Fatal(err)
		}
	}
	var sids []string
	rows, err := db.R().Query(`SELECT id FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		sids = append(sids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
	}
	db.Close()
	if len(sids) < 2 {
		t.Fatalf("fixture 会话太少：%v", sids)
	}

	// 12 条带真值的查询（≥10 才能切 dev/holdout）
	dir := t.TempDir()
	set := filepath.Join(dir, "set.jsonl")
	var b strings.Builder
	qs := []string{"沙箱里跑构建脚本总失败", "沙箱执行用 tools/sandbox.sh 别直跑宿主",
		"记忆系统 bigram 预切实现", "报错处理要看哪里", "会话标题有什么用",
		"向量表要不要重建", "笔记权重是多少", "页层怎么做", "文档层默认开吗",
		"合成问怎么生成", "评测集怎么造", "删掉的通道有哪些"}
	for i, q := range qs {
		b.WriteString(`{"q":"` + q + `","kind":"para","expect_session":"` + sids[i%len(sids)] + `"}` + "\n")
	}
	if err := os.WriteFile(set, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "weights.conf")
	msg, err := runCLI(t, "bench", "calibrate", "--db", dbPath, "--set", set,
		"--rounds", "1", "--out", out)
	if err != nil {
		t.Fatalf("calibrate: %v\n%s", err, msg)
	}
	if !strings.Contains(msg, "dev") || !strings.Contains(msg, "留出集") {
		t.Fatalf("应报 dev 与留出集：\n%s", msg)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("没写产物：%v", err)
	}
	body := string(raw)
	for _, want := range []string{"source 本文件", "export MNEMO_PRIOR_NOTE=", "export MNEMO_RRF_K="} {
		if !strings.Contains(body, want) {
			t.Fatalf("产物缺 %q：\n%s", want, body)
		}
	}
	// 不写库：校准不该改变库里的任何状态（回滚 = 删文件）。
	//
	// 真键名是 meta.weights_json（见 internal/store/weights.go）；原先查的
	// MNEMO_PRIOR_NOTE 全仓无人写入、永远为空，断言怛真且又吞了 err。
	// （2026-12-31 审查 · class=test-assertion-weak）。
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	w, err := db2.Weights()
	if err != nil {
		t.Fatalf("读库内权重失败（不能吞 err）：%v", err)
	}
	if len(w) != 0 {
		t.Fatalf("默认路径不写库，库内权重却有 %v", w)
	}
	// 底层键也得直接钉一遍：经 Weights() 的空 map 可能掩盖「库里存了但解析失败」。
	metaRaw, err := db2.MetaGet("weights_json")
	if err != nil {
		t.Fatalf("读 meta.weights_json 失败（不能吞 err）：%v", err)
	}
	if metaRaw != "" {
		t.Fatalf("默认路径不写库，meta.weights_json 却有 %q", metaRaw)
	}
}

// TestCalibrateRejectsTinySet 少于 10 条无法切 dev/holdout，必须明确报错（而不是静默出一组假权重）。
func TestCalibrateRejectsTinySet(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "tiny.jsonl")
	if err := os.WriteFile(set, []byte(`{"q":"沙箱","kind":"para","expect_session":"s0"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := runCLI(t, "bench", "calibrate", "--db", dbPath, "--set", set)
	if err == nil || !strings.Contains(err.Error(), "dev/holdout") {
		t.Fatalf("样本太少应报错：%v", err)
	}
}

// TestCalibrateHelpers 稳定切分与数值格式化（切分必须可复现，否则两次校准结论不同）。
func TestCalibrateHelpers(t *testing.T) {
	// 稳定：同一个输入两次哈希必然相同（切分可复现的前提）
	first := fnv1a("同样的查询")
	if fnv1a("同样的查询") != first {
		t.Fatal("哈希不稳定")
	}
	// 不同输入不应落到同一侧（极少数碰撞可接受，但不该在样本里出现）
	if fnv1a("a")%2 == fnv1a("b")%2 && fnv1a("a")%2 == fnv1a("c")%2 {
		t.Log("三个短串落在同一侧（可能碰撞，不影响正确性）")
	}
	cases := map[float64]string{0.4: "0.4", 60: "60", 1: "1", 0.35: "0.35", 0: "0"}
	for in, want := range cases {
		if got := trimFloat(in); got != want {
			t.Fatalf("trimFloat(%v)=%q，期望 %q", in, got, want)
		}
	}
	t.Setenv("MNEMO_TEST_FLOAT", "0.42")
	if got := envFloatDefault("MNEMO_TEST_FLOAT", 0.1); got != 0.42 {
		t.Fatalf("读环境变量失败：%v", got)
	}
	if got := envFloatDefault("MNEMO_TEST_FLOAT_MISSING", 0.1); got != 0.1 {
		t.Fatalf("缺失时应回默认：%v", got)
	}
}

// TestCalibrateApplyWritesDB --apply 把权重写进 meta.weights_json（MCP 也生效），
// 而默认路径仍然"不写库"（回滚 = 删文件）。
func TestCalibrateApplyWritesDB(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{"s-app-a", "s-app-b"} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p', 1, '校准用会话', 1)`, extra); err != nil {
			t.Fatal(err)
		}
	}
	var sids []string
	rows, err := db.R().Query(`SELECT id FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		sids = append(sids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
	}
	db.Close()

	dir := t.TempDir()
	set := filepath.Join(dir, "set.jsonl")
	var b strings.Builder
	qs := []string{"沙箱里跑构建脚本总失败", "沙箱执行用 tools/sandbox.sh 别直跑宿主",
		"记忆系统 bigram 预切实现", "报错处理要看哪里", "会话标题有什么用",
		"向量表要不要重建", "笔记权重是多少", "页层怎么做", "文档层默认开吗",
		"合成问怎么生成", "评测集怎么造", "删掉的通道有哪些"}
	for i, q := range qs {
		b.WriteString(`{"q":"` + q + `","kind":"para","expect_session":"` + sids[i%len(sids)] + `"}` + "\n")
	}
	if err := os.WriteFile(set, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// 排除表显式给（且为空）：缺表时 --apply 现在拒写（没有排除口径的权重不写库），
	// 而测试的 cwd 是包目录，默认相对路径本来就读不到。
	excl := filepath.Join(dir, "exclude.txt")
	if err := os.WriteFile(excl, []byte("# 空表\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	msg, err := runCLI(t, "bench", "calibrate", "--db", dbPath, "--set", set, "--exclude-file", excl, "--rounds", "1", "--apply")
	if err != nil {
		t.Fatalf("calibrate --apply: %v\n%s", err, msg)
	}
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	w, err := db2.Weights()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := w["MNEMO_PRIOR_NOTE"]; !ok {
		t.Fatalf("--apply 应把整组权重写库，得到 %v\n%s", w, msg)
	}
	// 过拟合保护：留出集变差时明确拒绝写库
	if strings.Contains(msg, "holdout 变差") && strings.Contains(msg, "已写库") {
		t.Fatalf("过拟合时不该写库：\n%s", msg)
	}
}

// TestCalibParamsAreRealKnobs 每个 calibParams 键都必须**真的被某处读过**。
//
// 事故现场：calibParams 里一度有 MNEMO_NOTE_W / MNEMO_PAGE_W / MNEMO_DOC_W，
// 全仓无人读（真实键名是 MNEMO_PRIOR_NOTE 等）—— 9 个维度里 3 个空转，
// 每次设值都白跑一轮召回，报告里的"dev MRR 0.544→0.631"却把它们算进功劳，
// `--apply` 还把死键写进 meta.weights_json。字符串表是数据，原来的
// TestRegistryCoversCode 只扫 `envFloat("…")` 调用，扫不到它。
//
// 两道判据，任何一道不满足就是死键：
//  1. 键在权重注册表里（注册表 ←→ 代码调用点由 retrieve 包的测试保证一致）；
//  2. 全仓非测试 .go 文件里，确实有某个"读环境变量"的调用把它当字面量参数。
func TestCalibParamsAreRealKnobs(t *testing.T) {
	readers := envReaders(t, filepath.Join("..", ".."))
	if len(readers) < 20 {
		t.Fatalf("只扫到 %d 个环境变量读取点，AST 扫描大概率坏了", len(readers))
	}
	for _, p := range calibParams {
		if _, ok := retrieve.WeightSpecOf(p.Env); !ok {
			t.Errorf("%s（%s）不在权重注册表里 —— 大概率是笔误的死键", p.Env, p.Label)
			continue
		}
		if _, ok := calibDefaultOf(p.Env); !ok {
			t.Errorf("%s 的注册表默认值不是数字，校准没有起点", p.Env)
		}
		if _, ok := readers[p.Env]; !ok {
			t.Errorf("%s（%s）全仓没人读 —— 这个校准维度是空转的", p.Env, p.Label)
			continue
		}
		if len(p.Values) < 2 {
			t.Errorf("%s 的候选值只有 %d 个，坐标上升无从选择", p.Env, len(p.Values))
		}
		seen := map[float64]bool{}
		for _, v := range p.Values {
			if seen[v] {
				t.Errorf("%s 的候选值 %v 重复", p.Env, v)
			}
			seen[v] = true
		}
	}
}

// envReaders 扫全仓非测试 .go 文件，收集"被某个读环境变量的调用当成字面量参数"的键 → 位置。
//
// 判据与 retrieve 包的 TestRegistryCoversCode 相同（函数名含 env + 第一个参数是 MNEMO_ 字面量），
// 但范围是整个仓库：校准的键可能在任何包里被读。间接读取（键在变量里）扫不到，这是已知边界。
func envReaders(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "dist" || name == "bin") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		af, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", path, err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			name := ""
			switch f := call.Fun.(type) {
			case *ast.Ident:
				name = f.Name
			case *ast.SelectorExpr:
				name = f.Sel.Name
			}
			if !strings.Contains(strings.ToLower(name), "env") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			key, err := strconv.Unquote(lit.Value)
			if err != nil || !strings.HasPrefix(key, "MNEMO_") {
				return true
			}
			out[key] = fset.Position(call.Pos()).String()
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("扫 %s: %v", root, err)
	}
	return out
}

// TestAssessCalibration 两道闸门的判定（单集校准骗人的自动拦截）。
//
// 历史证据两次：§60.4 合成问权重 0.8→0.4 单看复述变好，notes-20 却 10/10/10 → 3/4/5；
// §65.1 死键修完后 dev 0.581→0.631、holdout 0.565→0.562 直接变差。所以否决集要有一票否决权。
func TestAssessCalibration(t *testing.T) {
	near := func(m float64) moduleScore { return moduleScore{mrr: m} }
	cases := []struct {
		name       string
		holdBefore float64
		holdAfter  float64
		vetos      []vetoOutcome
		eps        float64
		wantAccept bool
		wantIn     string
	}{
		{
			name: "两闸都过", holdBefore: 0.50, holdAfter: 0.60, eps: 0.01,
			vetos:      []vetoOutcome{{name: "notes-20.jsonl", before: near(1.0), after: near(1.0)}},
			wantAccept: true, wantIn: "可应用",
		},
		{
			name: "holdout 变差", holdBefore: 0.565, holdAfter: 0.562, eps: 0.01,
			wantAccept: false, wantIn: "过拟合",
		},
		{
			// 主集留出集其实变好了（0.50→0.52），但否决集崩了 —— 这才是否决集的用处
			name: "否决集崩了（notes-20 1.000→0.000）", holdBefore: 0.50, holdAfter: 0.52,
			vetos: []vetoOutcome{{name: "notes-20.jsonl", before: near(1.0), after: near(0)}},
			eps:   0.01, wantAccept: false, wantIn: "notes-20.jsonl",
		},
		{
			name: "否决集只是抖动（掉 0.005 < eps）", holdBefore: 0.50, holdAfter: 0.52,
			vetos: []vetoOutcome{{name: "xling-69.jsonl", before: near(0.90), after: near(0.895)}},
			eps:   0.01, wantAccept: true, wantIn: "可应用",
		},
		{
			name: "holdout 原地不动也算过（不可比抖）", holdBefore: 0.50, holdAfter: 0.50, eps: 0.01,
			wantAccept: true, wantIn: "可应用",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			accept, verdict := assessCalibration(c.holdBefore, c.holdAfter, c.vetos, c.eps)
			if accept != c.wantAccept {
				t.Fatalf("accept=%v，期望 %v（verdict=%q）", accept, c.wantAccept, verdict)
			}
			if !strings.Contains(verdict, c.wantIn) {
				t.Fatalf("verdict %q 应含 %q", verdict, c.wantIn)
			}
		})
	}
}

// TestCalibrateVetoSetRefusesApply 带 --veto-set 时，只要结论不是"可应用"，--apply 就不写库。
//
// 这条守的是"报告说不可接受、库却已经被改了"这种最难看的事故（§65.1 之前 --apply 会写死键）。
func TestCalibrateVetoSetRefusesApply(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{"s-vet-a", "s-vet-b"} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p', 1, '校准用会话', 1)`, extra); err != nil {
			t.Fatal(err)
		}
	}
	var sids []string
	rows, err := db.R().Query(`SELECT id FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		sids = append(sids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
	}
	db.Close()

	dir := t.TempDir()
	qs := []string{"沙箱里跑构建脚本总失败", "沙箱执行用 tools/sandbox.sh 别直跑宿主",
		"记忆系统 bigram 预切实现", "报错处理要看哪里", "会话标题有什么用",
		"向量表要不要重建", "笔记权重是多少", "页层怎么做", "文档层默认开吗",
		"合成问怎么生成", "评测集怎么造", "删掉的通道有哪些"}
	write := func(name string, n int) string {
		p := filepath.Join(dir, name)
		var b strings.Builder
		for i, q := range qs {
			if n > 0 && i >= n {
				break
			}
			b.WriteString(`{"q":"` + q + `","kind":"para","expect_session":"` + sids[i%len(sids)] + `"}` + "\n")
		}
		if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	set := write("set.jsonl", 0)
	veto := write("veto.jsonl", 8)
	excl := filepath.Join(dir, "exclude.txt")
	if err := os.WriteFile(excl, []byte("# 空表\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "bench", "calibrate", "--db", dbPath, "--set", set,
		"--veto-set", veto, "--exclude-file", excl, "--rounds", "1", "--apply")
	if err != nil {
		t.Fatalf("calibrate: %v\n%s", err, out)
	}
	if !strings.Contains(out, "否决集") {
		t.Fatalf("应打出否决集表：\n%s", out)
	}
	// 只要结论是"变差/过拟合"，库就不能被改
	if !strings.Contains(out, "可应用") && strings.Contains(out, "已写库") {
		t.Fatalf("结论不可接受却写了库：\n%s", out)
	}
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	w, err := db2.Weights()
	if err != nil {
		t.Fatalf("读权重失败（断言不能吞掉 err 静默跳过）：%v", err)
	}
	if len(w) > 0 && !strings.Contains(out, "可应用") {
		t.Fatalf("不该写权重：%v\n%s", w, out)
	}
}

// TestDefaultVetoSets 默认否决集的组合（"换谁看着谁"）。
//
// 默认就该拦：单集校准撒谎两次都是"主集变好、别的任务类型崩了"。让人记得加 --veto-set
// 本身就是个设计问题，所以给了默认组合，只想临时关掉时才 --no-veto。
func TestDefaultVetoSets(t *testing.T) {
	cases := map[string][]string{
		"bench/golden/paraphrase-60.jsonl": {"notes-20.jsonl", "needles-950.jsonl"},
		"bench/golden/needles-950.jsonl":   {"notes-20.jsonl", "paraphrase-60.jsonl"},
		"bench/golden/notes-20.jsonl":      {"paraphrase-60.jsonl", "needles-950.jsonl"},
		"bench/golden/en-holdout.jsonl":    {"needles-950.jsonl", "paraphrase-60.jsonl"},
		"bench/golden/我自己的集.jsonl":         {"notes-20.jsonl"},
	}
	for primary, want := range cases {
		got := defaultVetoSets(primary)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%s 的默认否决集是 %v，期望 %v", primary, got, want)
		}
		for i, name := range got {
			if want[i] == name && name == filepath.Base(primary) {
				t.Fatalf("%s 不该否决自己", primary)
			}
		}
	}
}

// TestCalibrateDefaultVetoApplies 不给 --veto-set 时，同目录的默认否决集要自动生效，
// 并且 --no-veto 能关掉（别人克隆下来没有这些集时也不该报错）。
func TestCalibrateDefaultVetoApplies(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{"s-def-a", "s-def-b"} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p', 1, '校准用会话', 1)`, extra); err != nil {
			t.Fatal(err)
		}
	}
	var sids []string
	rows, err := db.R().Query(`SELECT id FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		sids = append(sids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
	}
	db.Close()

	dir := t.TempDir()
	qs := []string{"沙箱里跑构建脚本总失败", "沙箱执行用 tools/sandbox.sh 别直跑宿主",
		"记忆系统 bigram 预切实现", "报错处理要看哪里", "会话标题有什么用",
		"向量表要不要重建", "笔记权重是多少", "页层怎么做", "文档层默认开吗",
		"合成问怎么生成", "评测集怎么造", "删掉的通道有哪些"}
	write := func(name string, n int) string {
		p := filepath.Join(dir, name)
		var b strings.Builder
		for i, q := range qs {
			if n > 0 && i >= n {
				break
			}
			b.WriteString(`{"q":"` + q + `","kind":"para","expect_session":"` + sids[i%len(sids)] + `"}` + "\n")
		}
		if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	set := write("paraphrase-60.jsonl", 0) // 文件名决定默认组合
	write("notes-20.jsonl", 8)             // 同目录 → 会被自动加进来

	out, err := runCLI(t, "bench", "calibrate", "--db", dbPath, "--set", set, "--rounds", "1")
	if err != nil {
		t.Fatalf("calibrate: %v\n%s", err, out)
	}
	if !strings.Contains(out, "默认否决集：notes-20.jsonl") {
		t.Fatalf("应自动带上默认否决集：\n%s", out)
	}
	if !strings.Contains(out, "否决集（不参与拟合") {
		t.Fatalf("应有否决集小节：\n%s", out)
	}

	out, err = runCLI(t, "bench", "calibrate", "--db", dbPath, "--set", set, "--rounds", "1", "--no-veto")
	if err != nil {
		t.Fatalf("calibrate --no-veto: %v\n%s", err, out)
	}
	if strings.Contains(out, "默认否决集") || strings.Contains(out, "否决集（不参与拟合") {
		t.Fatalf("--no-veto 应关掉默认组合：\n%s", out)
	}
}

// TestAssessCalibrationReportsAllReasons 两条闸门都不过时一次说清。
//
// 只报第一条会误导："修掉留出集就能应用"——其实否决集也崩了。实测（paraphrase-60 拟合）
// 就是两条同时不过：holdout 0.565→0.564、notes-20 MRR 1.000→0.325。
func TestAssessCalibrationReportsAllReasons(t *testing.T) {
	accept, verdict := assessCalibration(0.565, 0.564, []vetoOutcome{{
		name: "notes-20.jsonl", before: moduleScore{mrr: 1.0}, after: moduleScore{mrr: 0.325},
	}}, 0.01)
	if accept {
		t.Fatal("两条都不过时不该接受")
	}
	for _, want := range []string{"留出集变差", "notes-20.jsonl"} {
		if !strings.Contains(verdict, want) {
			t.Fatalf("结论应同时提到 %q：%q", want, verdict)
		}
	}
}

// TestSampleStable 搜索期否决用的抽样必须稳定（同一份集合两次抽到同一批）+ 不改动入参顺序。
func TestSampleStable(t *testing.T) {
	var cases []goldenQuery
	for i := 0; i < 300; i++ {
		cases = append(cases, goldenQuery{Q: fmt.Sprintf("问题 %d", i), Expect: "s"})
	}
	orig := append([]goldenQuery(nil), cases...)
	a := sampleStable(cases, 50)
	b := sampleStable(cases, 50)
	if len(a) != 50 {
		t.Fatalf("应抽 50 条，得到 %d", len(a))
	}
	for i := range a {
		if a[i].Q != b[i].Q {
			t.Fatalf("抽样不稳定：第 %d 条 %q vs %q", i, a[i].Q, b[i].Q)
		}
	}
	for i := range orig {
		if cases[i].Q != orig[i].Q {
			t.Fatalf("不该改动入参顺序（第 %d 条变了）", i)
		}
	}
	// n<=0 或集合本来就小 → 原样返回（整集）
	if got := sampleStable(cases, 0); len(got) != len(cases) {
		t.Fatalf("n=0 应返回整集，得到 %d", len(got))
	}
	small := cases[:20]
	if got := sampleStable(small, 50); len(got) != 20 {
		t.Fatalf("集合比 n 小应原样返回，得到 %d", len(got))
	}
}

// TestCalibrateVetoInSearchSearch 搜索期否决要真的接进坐标上升（并且可关）。
//
// 为什么必须有：事后否决只能"不接受"，本语料上连续三次拟合都被否（notes-20 MRR 1.000→0.325）。
// 让否决集以抽样代理参与搜索，候选值必须先不劣于基线才被考虑 —— 拟合结果才会落在可接受区域。
func TestCalibrateVetoInSearchSearch(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{"s-vis-a", "s-vis-b"} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/p', 1, '校准用会话', 1)`, extra); err != nil {
			t.Fatal(err)
		}
	}
	var sids []string
	rows, err := db.R().Query(`SELECT id FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		sids = append(sids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
	}
	db.Close()

	dir := t.TempDir()
	qs := []string{"沙箱里跑构建脚本总失败", "沙箱执行用 tools/sandbox.sh 别直跑宿主",
		"记忆系统 bigram 预切实现", "报错处理要看哪里", "会话标题有什么用",
		"向量表要不要重建", "笔记权重是多少", "页层怎么做", "文档层默认开吗",
		"合成问怎么生成", "评测集怎么造", "删掉的通道有哪些"}
	write := func(name string, n int) string {
		p := filepath.Join(dir, name)
		var b strings.Builder
		for i, q := range qs {
			if n > 0 && i >= n {
				break
			}
			b.WriteString(`{"q":"` + q + `","kind":"para","expect_session":"` + sids[i%len(sids)] + `"}` + "\n")
		}
		if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	set := write("set.jsonl", 0)
	veto := write("veto.jsonl", 8)

	out, err := runCLI(t, "bench", "calibrate", "--db", dbPath, "--set", set,
		"--veto-set", veto, "--rounds", "1")
	if err != nil {
		t.Fatalf("calibrate: %v\n%s", err, out)
	}
	if !strings.Contains(out, "搜索期否决") {
		t.Fatalf("默认应启用搜索期否决：\n%s", out)
	}

	out, err = runCLI(t, "bench", "calibrate", "--db", dbPath, "--set", set,
		"--veto-set", veto, "--rounds", "1", "--veto-in-search=false")
	if err != nil {
		t.Fatalf("calibrate 2: %v\n%s", err, out)
	}
	if strings.Contains(out, "搜索期否决") {
		t.Fatalf("--veto-in-search=false 应关掉：\n%s", out)
	}
}

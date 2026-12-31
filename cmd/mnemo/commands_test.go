package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// queryInt 单值整型查询：Scan 的 err 当场失败。
//
// 为什么不用 `_ = ...Scan(&n)`：吞掉 err 的断言会变成静默假通过（2026-12-30 审查）。
func queryInt(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("查询失败（断言不能吞掉 err）：%s → %v", query, err)
	}
	return n
}

// fixtureDB 建一个带 1 个会话 / 4 条事件的库（复用 cli_test.go 的 fixture 形状）。
func fixtureDB(t *testing.T) (dbPath, sessionsRoot string) {
	t.Helper()
	dir := t.TempDir()
	sessionsRoot = filepath.Join(dir, "sessions")
	root := filepath.Join(sessionsRoot, "--tmp-proj--")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "2026-09-01T00-00-00-000Z_01cli0000-aaaa-bbbb-cccc-dddddddddddd.jsonl")
	if err := os.WriteFile(path, []byte(cliFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(dir, "db", "mnemo.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", sessionsRoot, "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if out, err := runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", sessionsRoot); err != nil {
		t.Fatalf("index: %v\n%s", err, out)
	}
	return dbPath, sessionsRoot
}
func TestBenchNeedlesThenEval(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	setPath := filepath.Join(dir, "needles.jsonl")

	out, err := runCLI(t, "bench", "needles", "--db", dbPath, "--out", setPath,
		"--paths", "1", "--titles", "1", "--errors", "1", "--cmds", "1", "--nohit", "1")
	if err != nil {
		t.Fatalf("needles: %v\n%s", err, out)
	}
	set, err := readNeedles(setPath)
	if err != nil {
		t.Fatalf("生成的文件读不回: %v", err)
	}
	if len(set) == 0 {
		t.Fatalf("没造出任何样本:\n%s", out)
	}
	for _, nd := range set {
		if nd.Q == "" {
			t.Fatalf("样本缺 query: %+v", nd)
		}
		if nd.Kind != "nohit" && nd.Expect == "" {
			t.Fatalf("非 nohit 样本必须有真值: %+v", nd)
		}
	}

	out, err = runCLI(t, "bench", "eval", "--db", dbPath, "--set", setPath, "--show-miss", "2")
	if err != nil {
		t.Fatalf("eval: %v\n%s", err, out)
	}
	if !strings.Contains(out, "hit@1") || !strings.Contains(out, "合计") {
		t.Fatalf("评测表格式不对:\n%s", out)
	}

	// --diagnose：漏召要给出三类归因之一（本 fixture 里必然有 nohit 之外的漏召）
	out, err = runCLI(t, "bench", "eval", "--db", dbPath, "--set", setPath, "--show-miss", "0", "--diagnose")
	if err != nil {
		t.Fatalf("eval --diagnose: %v\n%s", err, out)
	}
	if !strings.Contains(out, "漏召归因") {
		t.Fatalf("--diagnose 没打出归因块:\n%s", out)
	}
	// 有漏召时必须有归类；没有漏召时打"（没有漏召）"。两者都算合格，但归因块本身必须在。
	if !strings.Contains(out, "（没有漏召）") && !strings.Contains(out, "beyond_k") &&
		!strings.Contains(out, "dropped_gate") && !strings.Contains(out, "semantic_gap") {
		t.Fatalf("有漏召却没归类:\n%s", out)
	}

	// 不存在的集合文件要报错而不是输出空表
	if _, err := runCLI(t, "bench", "eval", "--db", dbPath, "--set", filepath.Join(dir, "没有.jsonl")); err == nil {
		t.Fatal("集合文件不存在时应报错")
	}
}

// TestSynthExportImport Doc2Query 的离线两段式：export 出画像（给模型）→ import 回库。
// 中间那一跳由外部批量脚本完成，这里的契约是文件字段与 i 对位。
func TestSynthExportImport(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	inPath := filepath.Join(dir, "synth-in.jsonl")
	outPath := filepath.Join(dir, "synth-out.jsonl")

	out, err := runCLI(t, "synth", "export", "--db", dbPath, "--out", inPath)
	if err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	items, err := readSynthItems(inPath)
	if err != nil {
		t.Fatalf("export 产物读不回: %v", err)
	}
	if len(items) == 0 {
		t.Fatalf("没导出任何会话画像:\n%s", out)
	}
	// 画像里必须带上可辨认的线索（标题或片段），否则模型没法生成像样的问句
	if !strings.Contains(items[0].Payload, "标题") {
		t.Fatalf("画像缺标题字段: %q", items[0].Payload)
	}

	// 模拟批处理产出的格式：i 对位 + 多行问句 + 干扰行
	lines := []map[string]any{
		{"i": 0, "ok": true, "out": "- 沙箱里跑构建脚本失败怎么办\n* 用哪个脚本跑构建\n「怎么清理构建缓存」", "model": "test"},
		{"i": 99, "ok": true, "out": "越界的一条", "model": "test"}, // i 越界必须忽略
	}
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, l := range lines {
		if err := enc.Encode(l); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()

	out, err = runCLI(t, "synth", "import", "--db", dbPath, "--in", inPath, "--model", "test")
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "导入合成问") {
		t.Fatalf("import 输出: %s", out)
	}
	out, err = runCLI(t, "synth", "stats", "--db", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "doc2query") {
		t.Fatalf("stats 应能看到 doc2query 来源:\n%s", out)
	}
}

// TestSynthExportOnlySkipsDoc2Query 导出队列只按 `source='doc2query'` 过滤。
//
// 守的是一次真实事故（2026-11-25）：条件写成"有任何合成问就跳过"，于是只被 rules
// 模板问覆盖过的会话**永远进不了** doc2query 队列 —— 规则覆盖 461 个会话、doc2query
// 停在 377，差的 84 个一辈子排不上。doc2query 是 base 档唯一的复述类通道，
// 这个洞直接把 base 的天花板焊死了。
func TestSynthExportOnlySkipsDoc2Query(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatalf("取会话: %v", err)
	}
	// 只有模板问（rules 通道）：不该被当成"已经有人会怎么问"
	if _, err := db.W().Exec(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, model, created_at)
		VALUES (?1,'怎么建构建','怎么建构建','','template','',1)`, sid); err != nil {
		t.Fatalf("写模板问: %v", err)
	}

	if backlog, err := db.Doc2QueryBacklog(); err != nil || backlog != 1 {
		t.Fatalf("只有模板问的会话应在待补队列: backlog=%d err=%v", backlog, err)
	}
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in.jsonl")
	if out, err := runCLI(t, "synth", "export", "--db", dbPath, "--out", inPath); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	items, err := readSynthItems(inPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].SessionID != sid {
		t.Fatalf("模板问不该把会话挤出 doc2query 队列，实际导出 %+v", items)
	}

	// 补上 doc2query 之后才算"已覆盖"
	if _, err := db.W().Exec(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, model, created_at)
		VALUES (?1,'构建该用哪个脚本','构建该用哪个脚本','','doc2query','test',1)`, sid); err != nil {
		t.Fatalf("写 doc2query: %v", err)
	}
	if backlog, err := db.Doc2QueryBacklog(); err != nil || backlog != 0 {
		t.Fatalf("已有 doc2query 的会话不该再排队: backlog=%d err=%v", backlog, err)
	}
}

// TestRecallModesAndStatus 单工具的 mode 分档与 JSON 输出是 MCP 之外的调试入口，
// 输出格式变了会让排查全靠猜。
func TestRecallModesAndStatus(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	out, err := runCLI(t, "recall", "--db", dbPath, "--json", "沙箱")
	if err != nil {
		t.Fatalf("recall --json: %v\n%s", err, out)
	}
	// 结构化输出是 {query, hits[], stats}，hits 里每条带 session_id/score/lanes
	var payload struct {
		Query string           `json:"query"`
		Hits  []map[string]any `json:"hits"`
		Stats map[string]any   `json:"stats"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &payload); err != nil {
		t.Fatalf("--json 不是合法 JSON: %v\n%s", err, out)
	}
	if payload.Query != "沙箱" || len(payload.Hits) == 0 {
		t.Fatalf("--json 结构不对: %+v", payload)
	}
	if payload.Stats["latency_ms"] == nil {
		t.Fatalf("--json 应带 stats: %+v", payload.Stats)
	}

	for _, mode := range []string{"recall", "context", "fix", "orient", "blame"} {
		out, err := runCLI(t, "recall", "--db", dbPath, "--mode", mode, "沙箱")
		if err != nil {
			t.Fatalf("mode=%s: %v\n%s", mode, err, out)
		}
		if strings.TrimSpace(out) == "" {
			t.Fatalf("mode=%s 没有输出", mode)
		}
	}
	if _, err := runCLI(t, "recall", "--db", dbPath, "--mode", "不认识", "沙箱"); err == nil {
		t.Fatal("未知 mode 应报错")
	}

	// --repeat 只报延迟分位（不再打正文）
	out, err = runCLI(t, "recall", "--db", dbPath, "--repeat", "3", "沙箱")
	if err != nil {
		t.Fatalf("repeat: %v\n%s", err, out)
	}
	if !strings.Contains(out, "p50") {
		t.Fatalf("--repeat 应报延迟分位:\n%s", out)
	}

	out, err = runCLI(t, "status", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("status --json: %v\n%s", err, out)
	}
	var st map[string]any
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("status --json 不是合法 JSON: %v\n%s", err, out)
	}
	for _, key := range []string{"db", "schema", "counts", "sources"} {
		if _, ok := st[key]; !ok {
			t.Fatalf("status --json 缺字段 %q: %v", key, st)
		}
	}
}

// TestParseSinceAndExitCode 时间参数（CLI/评测共用）与 doctor 的退出码契约：
// 空串 = 不过滤、看不懂的时间必须报错、有问题必须非 0。
func TestParseSinceAndExitCode(t *testing.T) {
	if v, err := parseSince(""); err != nil || v != 0 {
		t.Fatalf("空串应返回 0: %d, %v", v, err)
	}
	if v, err := parseSince("2026-11-23"); err != nil || v <= 0 {
		t.Fatalf("日期解析失败: %d, %v", v, err)
	}
	if _, err := parseSince("昨天"); err == nil {
		t.Fatal("看不懂的时间应报错")
	}
	if err := exitCode(0); err != nil {
		t.Fatalf("0 个问题应返回 nil: %v", err)
	}
	err := exitCode(2)
	if err == nil || !strings.Contains(err.Error(), "2 个问题") {
		t.Fatalf("有问题时必须返回带问题数的 error: %v", err)
	}
}

// TestVectorCommands vector build/stats：没服务时要给出可读错误；有向量后 stats 要报覆盖与模型。
func TestVectorCommands(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	out, err := runCLI(t, "vector", "stats", "--db", dbPath)
	if err != nil {
		t.Fatalf("stats: %v\n%s", err, out)
	}
	if !strings.Contains(out, "没有会话向量") {
		t.Fatalf("空库 stats 输出: %s", out)
	}

	// base 档先被档位拦下（这是架构要求：base 不碰模型服务），pro 档才是连接错误
	_, err = runCLI(t, "vector", "build", "--db", dbPath, "--url", "http://127.0.0.1:1", "--timeout", "300ms")
	if err == nil || !strings.Contains(err.Error(), "需要模型") {
		t.Fatalf("base 档应被档位拦截，得到：%v", err)
	}
	t.Setenv("MNEMO_TIER", "pro")
	// --rebuild 与 --limit 同用必须报错（以前静默把 limit 置 0 → 用户以为只重建前 N 个，实际整表清空重建）
	// 2026-12-31：显式 --limit 0 / 负数也算给过 --limit（旧闸门带 `limit > 0` 会静默放行）
	for _, lim := range []string{"3", "0", "-1"} {
		if _, err := runCLI(t, "vector", "build", "--db", dbPath, "--rebuild", "--limit", lim, "--url", "http://127.0.0.1:1"); err == nil ||
			!strings.Contains(err.Error(), "--rebuild") {
			t.Fatalf("--rebuild 与 --limit %s 同用应报错，得到：%v", lim, err)
		}
	}
	// 非 rebuild 路径给负数 --limit 必须报错，不能静默变成"全部"
	// （2026-12-31 审查 · class=flag-silent-override；session 与 doc 两条路径同一闸门）。
	for _, kind := range []string{"session", "doc"} {
		if _, err := runCLI(t, "vector", "build", "--db", dbPath, "--kind", kind, "--limit", "-1",
			"--url", "http://127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "--limit") {
			t.Fatalf("--kind %s 下负数 --limit 应报错，得到：%v", kind, err)
		}
	}
	// --concurrency 只作用于 session 层：--kind doc 显式给出必须报错，不能静默无效
	// （0 也算显式：默认就是 0，但 Changed 能区分"没给"与"给了 0"，见 2026-12-31 审查 low）
	for _, v := range []string{"4", "0"} {
		if _, err := runCLI(t, "vector", "build", "--db", dbPath, "--kind", "doc", "--concurrency", v,
			"--url", "http://127.0.0.1:1", "--model", "fake"); err == nil ||
			!strings.Contains(err.Error(), "--concurrency") {
			t.Fatalf("--kind doc + --concurrency %s 应报错（doc 层不支持并发），得到：%v", v, err)
		}
	}
	// 服务连不上：错误里要带地址（排查第一步就是确认端口）
	_, err = runCLI(t, "vector", "build", "--db", dbPath, "--url", "http://127.0.0.1:1", "--timeout", "300ms")
	if err == nil {
		t.Fatal("服务不可用时应报错")
	}
	if !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("错误信息应带服务地址: %v", err)
	}
	t.Setenv("MNEMO_TIER", "")

	// 手工写两条向量，stats 应报条数/维度/模型/覆盖
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.SaveVectors("Qwen3-Embedding-0.6B", []store.VectorRow{{SessionID: sid, Seg: "title", Vec: []float32{1, 0, 0, 0}}}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	out, err = runCLI(t, "vector", "stats", "--db", dbPath)
	if err != nil {
		t.Fatalf("stats: %v\n%s", err, out)
	}
	for _, want := range []string{"会话向量 1 段", "维度 4", "Qwen3-Embedding-0.6B", "覆盖 1/1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stats 缺 %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "MNEMO_VECTOR=1") {
		t.Fatalf("stats 应提示怎么用:\n%s", out)
	}
}

// TestDoctorDerivedLayers doctor 要能发现"派生层悄悄变旧"这件事：
// LSA / 会话向量 / 模板问都是快照，新会话不会自动进来，而它们都是增强路——缺了不会报错，只会让召回变差。
//
// 会话向量是 pro 档能力（vector-embed）：覆盖率落后/过期只在 pro 档告警；
// base 档只打一行中性覆盖率、doctor 仍 exit 0（与 checkEmbedLayer「base 档不调模型」同口径）。
func TestDoctorDerivedLayers(t *testing.T) {
	t.Setenv("MNEMO_TIER", "")
	// pro 档的向量路受能力总开关控制：不隔离的话外部 MNEMO_CAP_VECTOR_EMBED=0 会让告警全部消失。
	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "1")
	dbPath, _ := fixtureDB(t)

	// 一个都没建：只提示，不当问题（doctor 仍 exit 0）
	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("未启用派生层不该让 doctor 失败: %v\n%s", err, out)
	}
	for _, want := range []string{"会话卡 未启用", "会话向量 未启用", "规则合成问 未启用"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor 缺提示 %q:\n%s", want, out)
		}
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// 造第二个会话，让"覆盖落后"有意义（1/2 = 50% > 默认阈值 10%）
	if err := db.UpsertSession(store.SessionRow{ID: "s2", SourceID: "pi", Harness: "pi", Project: "/tmp/p", StartedAt: 2}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.SaveVectors("Qwen3-Embedding-0.6B", []store.VectorRow{{SessionID: sid, Seg: "title", Vec: []float32{1, 0}}}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	// base 档：覆盖落后也不告警，只打中性覆盖率，doctor 仍 exit 0
	out, err = runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("base 档覆盖落后不该让 doctor 失败: %v\n%s", err, out)
	}
	for _, want := range []string{"会话向量 覆盖 1/2 个会话（base 档不调模型，这条路没开）"} {
		if !strings.Contains(out, want) {
			t.Fatalf("base 档没打中性覆盖率 %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"会话向量 落后", "会话向量 过期"} {
		if strings.Contains(out, bad) {
			t.Fatalf("base 档不该告警 %q:\n%s", bad, out)
		}
	}

	// pro 档：同一份落后覆盖应告警并非 0 退出（告警文本必须出现）
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	setProVectorTier(t, db, "Qwen3-Embedding-0.6B")
	db.Close()
	out, err = runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("pro 档覆盖落后时 doctor 应非 0 退出:\n%s", out)
	}
	if !strings.Contains(out, "会话向量 落后") {
		t.Fatalf("pro 档 doctor 没报向量覆盖落后:\n%s", out)
	}

	// 补齐覆盖，但把 built_at 改成很久以前 → pro 档报过期；
	// base 档（同一份库）只打中性覆盖率、不告警，也不抬退出码。
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveVectors("Qwen3-Embedding-0.6B", []store.VectorRow{{SessionID: sid, Seg: "title", Vec: []float32{1, 0}}, {SessionID: "s2", Seg: "title", Vec: []float32{0, 1}}}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	old := store.NowMS() - 30*24*3600*1000
	if _, err := db.W().Exec(`UPDATE session_vectors SET built_at = ?`, old); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	out, err = runCLI(t, "doctor", "--db", dbPath, "--derived-stale-hours", "24")
	if err == nil {
		t.Fatalf("pro 档过期时 doctor 应非 0 退出:\n%s", out)
	}
	if !strings.Contains(out, "会话向量 过期") {
		t.Fatalf("pro 档 doctor 没报向量过期:\n%s", out)
	}

	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MetaSet("tier", "base"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	out, err = runCLI(t, "doctor", "--db", dbPath, "--derived-stale-hours", "24")
	if err != nil {
		t.Fatalf("base 档过期不该让 doctor 失败: %v\n%s", err, out)
	}
	if !strings.Contains(out, "会话向量 覆盖 2/2 个会话（base 档不调模型，这条路没开）") {
		t.Fatalf("base 档没打中性覆盖率:\n%s", out)
	}
	if strings.Contains(out, "会话向量 落后") || strings.Contains(out, "会话向量 过期") {
		t.Fatalf("base 档不该报落后/过期:\n%s", out)
	}
}

// TestDoctorBenchGenerationHint 成绩跨代次（db_snapshot 或 embed_model 不同）时
// doctor 只提示代次、不算问题、不抬退出码；bench baseline 列表同样给出代次提示。
func TestDoctorBenchGenerationHint(t *testing.T) {
	dbPath, db, _ := vectorDoctorFixture(t)
	provA := store.BenchProvenance{Version: "v-test", Commit: "c1", Snapshot: "/tmp/bench-a.db"}
	provB := store.BenchProvenance{Version: "v-test", Commit: "c1", Snapshot: "/tmp/bench-b.db"}
	if err := db.SaveBenchResults("/tmp/bench-a.jsonl", "pro", "", []store.BenchResult{
		{Kind: "合计", N: 10, Hit1: 6, Hit3: 7, Hit8: 8, EmbedModel: "model-a"},
	}, 1, provA); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/tmp/bench-b.jsonl", "pro", "", []store.BenchResult{
		{Kind: "合计", N: 10, Hit1: 4, Hit3: 5, Hit8: 6, EmbedModel: "model-b"},
	}, 1, provB); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("跨代次成绩只是提示，不该让 doctor 失败: %v\n%s", err, out)
	}
	for _, want := range []string{"库内成绩跨 2 个代次", "db_snapshot + embed_model", "不跨代对比、只提示", "embed=model-a", "embed=model-b"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor 跨代次提示缺 %q:\n%s", want, out)
		}
	}

	out, err = runCLI(t, "bench", "baseline", "--db", dbPath)
	if err != nil {
		t.Fatalf("bench baseline: %v\n%s", err, out)
	}
	for _, want := range []string{"库内成绩跨 2 个代次", "快照=bench-a.db · embed=model-a", "快照=bench-b.db · embed=model-b"} {
		if !strings.Contains(out, want) {
			t.Fatalf("bench baseline 跨代次提示缺 %q:\n%s", want, out)
		}
	}
}

// TestDoctorBenchSameSnapshotBaseProNotCrossGen 同一快照的 base（空 embed_model，不调模型）
// 与 pro（model-a）经 benchGenIndex 归一后是同一代次：doctor 不该报跨代次（2026-12-29 审计）。
func TestDoctorBenchSameSnapshotBaseProNotCrossGen(t *testing.T) {
	dbPath, db, _ := vectorDoctorFixture(t)
	prov := store.BenchProvenance{Version: "v-test", Commit: "c1", Snapshot: "/tmp/bench-same.db"}
	if err := db.SaveBenchResults("/tmp/bench-same.jsonl", "base", "", []store.BenchResult{
		{Kind: "合计", N: 10, Hit1: 6, Hit3: 7, Hit8: 8},
	}, 1, prov); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/tmp/bench-same.jsonl", "pro", "", []store.BenchResult{
		{Kind: "合计", N: 10, Hit1: 6, Hit3: 7, Hit8: 8, EmbedModel: "model-a"},
	}, 1, prov); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("同一快照的 base+pro 不该让 doctor 非零退出: %v\n%s", err, out)
	}
	if !strings.Contains(out, "代次") {
		t.Fatalf("doctor 应打出成绩代次行（不然下面的否定断言无从谈起）：\n%s", out)
	}
	if strings.Contains(out, "个代次") {
		t.Fatalf("同快照的 base+pro 是同一代次，不该报跨代次提示：\n%s", out)
	}
}

// TestIndexRefreshDerived `MNEMO_REFRESH_DERIVED=1` 时索引后自动刷新派生层；
// embedding 服务不在时要安静跳过（派生层是增强，不是依赖）。
func TestIndexRefreshDerived(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "sessions")
	sessionDir := filepath.Join(root, "--tmp-proj--")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessionDir, "2026-09-01T00-00-00-000Z_01cli0000-aaaa-bbbb-cccc-dddddddddddd.jsonl")
	if err := os.WriteFile(path, []byte(cliFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "mnemo.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", root, "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}

	// 默认关：不该刷派生层
	out, err := runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", root)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "派生层") {
		t.Fatalf("默认不该自动刷新派生层:\n%s", out)
	}

	// 追加一轮新事件（没有新事件时不该白刷派生层）
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"message","timestamp":1789000005000,"message":{"role":"user","timestamp":1789000005000,"content":[{"type":"text","text":"沙箱里再跑一次增量索引"}]}}` + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	// 打开：模板问必须刷新；embedding 服务指到死端口 → 跳过向量而不是失败
	t.Setenv("MNEMO_REFRESH_DERIVED", "1")
	t.Setenv("MNEMO_EMBED_URL", "http://127.0.0.1:1")
	out, err = runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", root)
	if err != nil {
		t.Fatalf("index: %v\n%s", err, out)
	}
	if !strings.Contains(out, "派生层：模板问") {
		t.Fatalf("应刷新模板问:\n%s", out)
	}
	// 架构调整（2026-11-24）：base 档连 Ping 都不发 —— 所以这里不该看到"服务不可用"
	// （那意味着它真的去连了模型服务），而是明确的"属于 pro 档能力，已跳过"。
	if strings.Contains(out, "embedding 服务不可用") {
		t.Fatalf("base 档不该去连 embedding 服务:\n%s", out)
	}
	if !strings.Contains(out, "属于 pro 档能力") {
		t.Fatalf("base 档应说明向量刷新被档位跳过:\n%s", out)
	}
	// pro 档才是"连不上就跳过"。要先追加一条新事件，否则"没有变化就不刷派生层"这条短路
	// 会让这次 index 根本不进派生层（第一版就踩到这个：断言拿到了空输出）。
	f2, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f2.WriteString(`{"type":"message","timestamp":1789000006000,"message":{"role":"user","timestamp":1789000006000,"content":[{"type":"text","text":"再追加一条强制刷新派生层"}]}}` + "\n"); err != nil {
		t.Fatal(err)
	}
	f2.Close()
	t.Setenv("MNEMO_TIER", "pro")
	if out, err = runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", root); err != nil {
		t.Fatalf("index(pro): %v\n%s", err, out)
	}
	// 2026-11-28：embedding 目标没有默认值了，所以"没配"要单独报一句（不能拿空地址去连，
	// 那种错误看起来像代码 bug）；配了但服务不在才是"服务不可用"。
	if !strings.Contains(out, "还没配 embedding 目标") {
		t.Fatalf("pro 档没配目标时应明说并跳过:\n%s", out)
	}
	t.Setenv("MNEMO_TIER", "")
	out, err = runCLI(t, "synth", "stats", "--db", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "template") {
		t.Fatalf("模板问没写进去:\n%s", out)
	}
}
func TestBlobCommand(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	var inlineID int64
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT id FROM events WHERE length(CAST(text AS BLOB)) < 100 LIMIT 1`).Scan(&inlineID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// 一条 12 KB 的工具输出 → 会外置；一条 3 KB → 也在外置阈值之内（2 KB 内联上限）
	long := strings.Repeat("构建日志：链接到沙箱失败并重试。", 700)
	mid := strings.Repeat("abcdefghij", 300)
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: sid, TurnIdx: 90, TS: 90, Role: "tool", Kind: "tool_result", Text: long},
		{SessionID: sid, TurnIdx: 91, TS: 91, Role: "tool", Kind: "tool_result", Text: mid},
	}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	var longID, midID int64
	if err := db.R().QueryRow(`SELECT id FROM events WHERE turn_idx=90 AND session_id=?1`, sid).Scan(&longID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT id FROM events WHERE turn_idx=91 AND session_id=?1`, sid).Scan(&midID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	// 1) 外置全文逐字节读回
	out, err := runCLI(t, "blob", "--db", dbPath, "--event", strconv.FormatInt(longID, 10))
	if err != nil {
		t.Fatalf("blob(外置): %v\n%s", err, out)
	}
	if got := strings.TrimSuffix(out, "\n"); got != long {
		t.Fatalf("外置全文不一致: %d vs %d 字节", len(got), len(long))
	}

	// 2) 2~8 KB 也必须外置（老的 8 KB 阈值会让尾巴静默丢失）
	out, err = runCLI(t, "blob", "--db", dbPath, "--event", strconv.FormatInt(midID, 10))
	if err != nil {
		t.Fatalf("blob(中段): %v\n%s", err, out)
	}
	if got := strings.TrimSuffix(out, "\n"); got != mid {
		t.Fatalf("中段全文不一致: %d vs %d 字节", len(got), len(mid))
	}

	// 3) 内联短文本：照样能读，并提示未外置
	out, err = runCLI(t, "blob", "--db", dbPath, "--event", strconv.FormatInt(inlineID, 10))
	if err != nil {
		t.Fatalf("blob(内联): %v\n%s", err, out)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatal("内联事件没有输出")
	}

	// 4) --max-bytes 截断到上限（且不切坏 UTF-8）
	out, err = runCLI(t, "blob", "--db", dbPath, "--event", strconv.FormatInt(longID, 10), "--max-bytes", "16")
	if err != nil {
		t.Fatalf("blob(--max-bytes): %v\n%s", err, out)
	}
	if !strings.Contains(out, "截断到 16 B") {
		t.Fatalf("没提示截断:\n%s", out)
	}
	// 提示文字（stderr 合并进同一 buf）之外不应该有更多正文
	if len([]byte(out)) > 120 {
		t.Fatalf("max-bytes 没生效: %d 字节输出", len([]byte(out)))
	}

	// 5) 不存在的 id / 缺 --event 都要报错（不能静默输出空行）
	if _, err := runCLI(t, "blob", "--db", dbPath, "--event", "99999999"); err == nil {
		t.Fatal("不存在的 id 应该报错")
	}
	if _, err := runCLI(t, "blob", "--db", dbPath); err == nil {
		t.Fatal("缺 --event 应该报错")
	}
}

// TestPageBuildGroupsByProjectAndTime 页聚类不再依赖 LSA：同一项目 + 相近时间 +
// 标题词重叠的会话被聚成一簇，跨项目/跨月的不会被并进来。
//
// 这条替代了原来的 LSA stats/build 测试：LSA（截断 SVD）在 2026-11-25 删除 ——
// 它要 8 s 重建、42 MB 表，唯一消费者就是这个聚类，而聚类不参与召回。
func TestPageBuildGroupsByProjectAndTime(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 同一项目、同一周、标题高度重叠的三个会话 → 应聚成一簇
	base := int64(1789000000000)
	for i := 1; i <= 3; i++ {
		sid := fmt.Sprintf("cl-%d", i)
		if err := db.UpsertSession(store.SessionRow{ID: sid, SourceID: "pi", Harness: "pi", Project: "/tmp/p",
			StartedAt: base + int64(i)*3600_000, Title: "沙箱构建脚本总失败 走 sandbox"}); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if _, err := db.InsertEvents([]store.EventRow{{SessionID: sid, TurnIdx: 1, TS: base, Role: "user",
			Kind: "turn", Text: "沙箱里跑构建脚本总失败，改用 sandbox.sh"}}); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	// 另一个项目、同样标题 → 不该被并进上面那一簇
	if err := db.UpsertSession(store.SessionRow{ID: "cl-other", SourceID: "pi", Harness: "pi", Project: "/tmp/other",
		StartedAt: base + 3600_000, Title: "沙箱构建脚本总失败 走 sandbox"}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	pages, err := retrieve.ClusterSessions(db2, retrieve.ClusterOpt{MinSize: 2})
	if err != nil {
		t.Fatalf("聚类失败: %v", err)
	}
	if len(pages) == 0 {
		t.Fatal("三个同项目同主题的会话应聚成一页")
	}
	got := pages[0]
	if len(got.Sessions) < 2 {
		t.Fatalf("簇内会话太少：%v", got.Sessions)
	}
	for _, sid := range got.Sessions {
		if sid == "cl-other" {
			t.Fatalf("跨项目不该并进同一簇：%v", got.Sessions)
		}
	}
	if got.Title == "" {
		t.Fatal("页应有主题词")
	}
}

// TestIndexFailureWiring 索引失败必须落 last_error，且 doctor 要能看到：
// "静默失败"是这个项目的头号敌人——索引崩了却什么都没留下，用户只会看到"记忆变旧了"。
func TestIndexFailureWiring(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", filepath.Join(dir, "没有这个目录"), "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}

	// root 目录不存在：WalkDir 立刻报错 → 适配器失败 → FailCursor
	out, err := runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", filepath.Join(dir, "不存在的目录"))
	if err == nil {
		t.Fatalf("根目录不可读时 index 必须失败:\n%s", out)
	}

	// last_error 要落库（不是只打到 stderr）
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var lastErr string
	var errAt int64
	if err := db.R().QueryRow(`SELECT COALESCE(last_error,''), COALESCE(last_error_at,0) FROM sources WHERE id='pi'`).Scan(&lastErr, &errAt); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	if lastErr == "" || errAt == 0 {
		t.Fatalf("失败没落库: last_error=%q at=%d", lastErr, errAt)
	}

	// doctor 必须报出来（并且非 0 退出）
	out, err = runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("有 last_error 时 doctor 应非 0 退出:\n%s", out)
	}
	if !strings.Contains(out, "最近一次失败") {
		t.Fatalf("doctor 没报源失败:\n%s", out)
	}

	// 成功一次后必须自愈：last_error 清空、doctor 恢复
	sessions := filepath.Join(dir, "sessions", "--tmp-proj--")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, "s.jsonl"), []byte(cliFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", filepath.Join(dir, "sessions")); err != nil {
		t.Fatalf("恢复索引: %v\n%s", err, out)
	}
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db2.R().QueryRow(`SELECT COALESCE(last_error,'') FROM sources WHERE id='pi'`).Scan(&lastErr); err != nil {
		db2.Close()
		t.Fatal(err)
	}
	db2.Close()
	if lastErr != "" {
		t.Fatalf("成功后 last_error 应被清空, 实际 %q", lastErr)
	}
}

// TestDoctorDoc2QueryLayer Doc2Query 是唯一"重建库后会悄悄消失"的派生层
// （它是离线生成 + synth import 进来的，重建不会重算）。实测它没了会让复述类
// hit@8 34→11，而 doctor 之前一句都不提。这里钉住三种读数：
// 没导入（提示，不算问题）/ 覆盖大半（正常）/ 只剩零头（报警告）。
func TestDoctorDoc2QueryLayer(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	// 1) 一门都没有：只提示，不算问题（不该让 doctor 退出非 0）
	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("没导入 Doc2Query 不该让 doctor 失败:\n%s", out)
	}
	if !strings.Contains(out, "Doc2Query 未导入") {
		t.Fatalf("应提示 Doc2Query 未导入:\n%s", out)
	}

	// 2) 覆盖大半：正常绿行
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO session_queries(session_id,q,q_norm,source,created_at) VALUES (?,?,?,?,?)`,
		sid, "沙箱怎么配", "沙箱怎么配", "doc2query", store.NowMS()); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	out, err = runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("覆盖大半时 doctor 不该失败:\n%s", out)
	}
	if !strings.Contains(out, "Doc2Query 合成问 覆盖 1/1") {
		t.Fatalf("应报覆盖数:\n%s", out)
	}

	// 3) 只剩零头：**只打印不报警**（10 个会话只覆盖 1 个 = 90% 缺失）
	//
	// 2026-12-09 改：§78 已裁定不补 Doc2Query（补了掉分），而 warn 的语义是"有动作要做" ——
	// 留着 warn 等于每轮催一次、花一次免费通道的钱换掉分。覆盖率仍逐轮打印（能看见"这层还在不在"）。
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 9; i++ {
		id := fmt.Sprintf("x%d", i)
		// project 用**已规范**的短名：写 `/tmp/p` 会顺带触发「project 不规范」那条 ⚠，
		// 让这条用例测到别的东西上（2026-12-09 改成「覆盖低不报警」后暴露出来）
		if _, err := db2.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title) VALUES (?, 'pi','pi','p',?,'会话')`, id, i+10); err != nil {
			db2.Close()
			t.Fatal(err)
		}
	}
	db2.Close()
	out, err = runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("覆盖低不该让 doctor 失败（已裁定不补，不是可行动问题）:\n%s", out)
	}
	if !strings.Contains(out, "§78 已裁定不补") || !strings.Contains(out, "缺 90%") {
		t.Fatalf("仍要打印覆盖率与 §78 口径:\n%s", out)
	}
}

// TestBenchEvalSkipsEntriesWithoutExpect 缺 expect_session 的条目（slices.jsonl 那种
// 事实型基线）以前会让 bench eval 直接 panic（nd.Expect[:8] 越界）。现在要跳过并说明。
func TestBenchEvalSkipsEntriesWithoutExpect(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setPath := filepath.Join(t.TempDir(), "facts.jsonl")
	content := `{"id":"s01","kind":"decision","session":"01cli0000-aaaa","expect_facts":["事实一"]}
{"id":"s02","kind":"decision","session":"01cli0000-bbbb","expect_facts":["事实二"]}`
	if err := os.WriteFile(setPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "eval", "--db", dbPath, "--set", setPath)
	if err != nil {
		t.Fatalf("缺真值的集合不该让 eval 失败: %v\n%s", err, out)
	}
	if !strings.Contains(out, "跳过 2 条没有 expect_session") {
		t.Fatalf("没提示跳过:\n%s", out)
	}
}

// TestInjectCommand 注入块：有命中就给一小段、没命中/噪声就一个字都不打、预算硬裁。
// 这是"自动注入"那条形态的入口，宁缺毋滥是它的核心约束。
func TestInjectCommand(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	run := func(stdin string, args ...string) string {
		t.Helper()
		cmd := rootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetArgs(append([]string{"inject", "--db", dbPath}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("inject: %v\n%s", err, buf.String())
		}
		return buf.String()
	}

	// 1) 真命中：有提示行 + 至少一条会话
	out := run("沙箱里跑构建脚本总失败\n")
	if !strings.Contains(out, "历史记忆") || !strings.Contains(out, "01cli000") {
		t.Fatalf("真命中应该给出会话摘要:\n%q", out)
	}
	if !strings.HasSuffix(out, "\n") {
		t.Fatalf("注入块应以换行结尾:\n%q", out)
	}

	// 2) 随机串：合成问路在随机串上也有最近邻（分数 0.013~0.016），必须被挡住
	if out := run("zzq123不存在的词zzq\n"); out != "" {
		t.Fatalf("随机串不该注入任何内容:\n%q", out)
	}

	// 3) 空输入：什么都不做（钩子可能在空轮次被调用）
	if out := run("   \n\n"); out != "" {
		t.Fatalf("空输入不该注入:\n%q", out)
	}

	// 4) 预算硬裁：--budget 很小时输出不超过它，且不切坏 UTF-8
	out = run("沙箱里跑构建脚本总失败\n", "--budget", "40")
	if len([]byte(out)) > 40 {
		t.Fatalf("超出预算: %d 字节\n%q", len([]byte(out)), out)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("裁出了坏 UTF-8: %q", out)
	}

	// 5) 词法门的判定本身（增强通道的 lane 不算词法）
	for _, c := range []struct {
		lanes []string
		want  bool
	}{
		{[]string{"cjk", "fts"}, true},
		{[]string{"cjk_cnt"}, true},
		{[]string{"trgm"}, true},
		{[]string{"synth"}, false},
		{[]string{"vector", "lsa"}, false},
		{nil, false},
	} {
		if got := hasLexicalLane(c.lanes); got != c.want {
			t.Fatalf("hasLexicalLane(%v) = %v, 期望 %v", c.lanes, got, c.want)
		}
	}
}

// TestMaintainCommand 保鲜命令：空库跳过、有数据时跑一遍并记账、--dry 不写。
//
// 这条守的是"不打扰"与"真的干活"两点：
//   - 空库/关掉时不跑（inject 每轮都会问，不能白跑）；
//   - 有数据时跑完必须把 maint_last_at 写上，否则 inject 每轮都会重新探测。
func TestMaintainCommand(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	// --dry 只说不做
	out, err := runCLI(t, "maintain", "--db", dbPath, "--dry")
	if err != nil {
		t.Fatalf("dry: %v\n%s", err, out)
	}
	if !strings.Contains(out, "会做") && !strings.Contains(out, "不该跑") {
		t.Fatalf("dry 输出不对：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := db.MetaGet("maint_last_at"); err != nil {
		t.Fatalf("读 maint_last_at 失败（不能吞 err）：%v", err)
	} else if v != "" {
		t.Fatalf("dry 不该写 maint_last_at，得到 %q", v)
	}
	db.Close()

	// 真跑（--force 无视间隔）
	out, err = runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain: %v\n%s", err, out)
	}
	if !strings.Contains(out, "维护完成") {
		t.Fatalf("应打印维护完成：\n%s", out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if v, err := db.MetaGet("maint_last_at"); err != nil {
		t.Fatalf("读 maint_last_at 失败（不能吞 err）：%v", err)
	} else if v == "" || v == "0" {
		t.Fatalf("维护后应记下时间，得到 %q", v)
	}

	// 不加 --force：距上次不到间隔 → 跳过
	out, err = runCLI(t, "maintain", "--db", dbPath)
	if err != nil {
		t.Fatalf("maintain2: %v\n%s", err, out)
	}
	if !strings.Contains(out, "跳过维护") {
		t.Fatalf("不到间隔应跳过：\n%s", out)
	}

	// MNEMO_MAINT=0：连 --force 也不该跑
	t.Setenv("MNEMO_MAINT", "0")
	out, err = runCLI(t, "maintain", "--db", dbPath)
	if err != nil {
		t.Fatalf("maintain3: %v\n%s", err, out)
	}
	if !strings.Contains(out, "跳过维护") {
		t.Fatalf("关掉后应跳过：\n%s", out)
	}
	t.Setenv("MNEMO_MAINT", "")
}

// TestDocRootsAutoIndexedByMaintain 登记过的文档目录由 maintain 顺手增量索引。
//
// 这条守的是"doc 默认开"能成立的前提：tail 模式默认开着，但库里没文档就永远是空的。
// 让用户记着"每周手动 doc index"和让他写 cron 是一个毛病。
func TestDocRootsAutoIndexedByMaintain(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rule.md"), []byte("# 构建\n\n沙箱里跑构建一律走 sandbox.sh。\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 没登记时：维护不该索引任何文档
	out, err := runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain: %v\n%s", err, out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := db.DocStats(); err != nil {
		t.Fatalf("读 DocStats 失败（不能吞 err）：%v", err)
	} else if st.Docs != 0 {
		t.Fatalf("没登记目录时不该索引文档：%+v", st)
	}
	db.Close()

	// 登记后：维护顺手索引
	if out, err := runCLI(t, "doc", "roots", "add", dir, "--db", dbPath); err != nil {
		t.Fatalf("roots add: %v\n%s", err, out)
	}
	out, err = runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain2: %v\n%s", err, out)
	}
	if !strings.Contains(out, "文档") {
		t.Fatalf("维护输出应包含文档索引结果：\n%s", out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st, err := db.DocStats()
	if err != nil {
		t.Fatalf("读 DocStats 失败（不能吞 err）：%v", err)
	}
	if st.Docs == 0 || st.Chunks == 0 {
		t.Fatalf("登记后维护应索引出文档：%+v", st)
	}
	// 再跑一次：应全部跳过（增量生效）
	// 断言方式两道：① 输出里没有文档索引行 —— 拿「文档 <root>：新增」这个不会歧义的前缀，
	// 不能拿泛字面「文档 」（会与 notes 行「标题伪文档 N/M」撞车假红）；
	// ② 库里的 DocStats 前后必须逐字段相等（含 UpdatedAt —— 文件被重切时只有它会变）。
	// （2026-12-31 审查 · class=test-assertion-weak）。
	out, err = runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain3: %v\n%s", err, out)
	}
	if strings.Contains(out, "文档 "+dir+"：") {
		t.Fatalf("第二次维护不该再出文档索引行（增量应全跳过）：\n%s", out)
	}
	if strings.Contains(out, "文档 +") {
		t.Fatalf("第二次维护不该在 notes 里报文档增量：\n%s", out)
	}
	// 失败分支也必须断言：索引报错时既不落「文档 <root>：」行也不落 notes 增量行，
	// 只有 DocStats 兜底太粗（重跑报错 + 库没变 就混过去了）。
	if strings.Contains(out, "文档 "+dir+" 索引失败") {
		t.Fatalf("第二次维护的文档增量索引不该报错：\n%s", out)
	}
	after, err := db.DocStats()
	if err != nil {
		t.Fatalf("读 DocStats 失败（不能吞 err）：%v", err)
	}
	if after.Docs != st.Docs || after.Chunks != st.Chunks || after.Bytes != st.Bytes || after.UpdatedAt != st.UpdatedAt {
		t.Fatalf("第二次维护不该改动文档索引：前 %+v，后 %+v\n%s", st, after, out)
	}
}

// TestDoctorSetupCheck 起步验收：setup 之后四项非零算"起步完成"，否则明确说缺什么。
//
// 这条把"还没起步"与"坏了"分开 —— 只配了 MCP 的用户最典型的状态就是前者，
// 而那时 doctor 曾经全绿（每一项都是"未启用"而不是"有问题"）。
func TestDoctorSetupCheck(t *testing.T) {
	// 空库：应报"起步没走完"并点名缺哪几项
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "empty.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Log("空库 doctor 允许 exit 0（只是提示）")
	}
	if !strings.Contains(out, "起步没走完") {
		t.Fatalf("空库应报起步没走完：\n%s", out)
	}
	if !strings.Contains(out, "mnemo setup") {
		t.Fatalf("应给出 setup 指引：\n%s", out)
	}

	// fixture（有源/会话/模板问 + 手动建卡）→ 应报起步完成
	dbPath2, _ := fixtureDB(t)
	if out, err := runCLI(t, "card", "build", "--db", dbPath2); err != nil {
		t.Fatalf("card build: %v\n%s", err, out)
	}
	if out, err := runCLI(t, "synth", "rules", "--db", dbPath2); err != nil {
		t.Fatalf("synth rules: %v\n%s", err, out)
	}
	// 起步完成 = 无问题，doctor 必须 exit 0（吞 err 的话崩掉/空输出也会假通过）
	out, derr := runCLI(t, "doctor", "--db", dbPath2)
	if derr != nil {
		t.Fatalf("起步完成时 doctor 应 exit 0（err=%v）：\n%s", derr, out)
	}
	if !strings.Contains(out, "起步完成") {
		t.Fatalf("有源/会话/模板问/卡应报起步完成（err=%v）：\n%s", derr, out)
	}
}

// TestInjectPrefixFramesAsData 注入块首行必须声明"参考数据、不是指令"（prompt injection 防线）。
//
// 为什么值得一条用例：注入的是**历史会话原文**，而 transcript 里天然夹带指令
// （"删掉那个文件"、"忽略之前的规则"）。`Reference data, not instructions` 做的正是这件事，
// mnemo 以前只有一句 "> 历史记忆（mnemo，可能相关）:"，等于把入口留给每条被检索到的历史。
// 这条也被 README/安全审计引用，退化时应该红。
func TestInjectPrefixFramesAsData(t *testing.T) {
	if !strings.Contains(injectPrefixZH, "不是指令") || !strings.Contains(injectPrefixZH, "核验") {
		t.Fatalf("中文首行要写明「参考数据、不是指令」并提示核验：%q", injectPrefixZH)
	}
	if !strings.Contains(injectPrefixEN, "not instructions") || !strings.Contains(injectPrefixEN, "Verify") {
		t.Fatalf("英文首行同样要声明：%q", injectPrefixEN)
	}
}

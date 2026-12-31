package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// TestCapKillReasonNotAttributedToBase 被能力总开关 `MNEMO_CAP_<KEY>=0` 关掉的能力，
// 提示里必须指明开关名、且不能说成「base 档不调模型」——用户照 base 档提示切 pro 也是一场空
// （2026-12-30 审查 · 同类 cap-kill-misattributed-to-base）。
//
// 钉四处用户/模型可见输出：llmBlocked、`mnemo index` 的向量刷新行、refineVM 的改写面板原因、
// 以及 tier.KillReason 自身的「未关掉时返回空串」边界。
func TestCapKillReasonNotAttributedToBase(t *testing.T) {
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if got := tier.KillReason("note-refine"); got != "" {
		t.Fatalf("没关总开关时 tier.KillReason 应返回空串，得到 %q", got)
	}

	// ① 没关总开关：仍按档位报错（base 档提示保持原样）
	t.Setenv("MNEMO_TIER", "")
	if got := llmBlocked(db, "note-refine"); got != "base 档不调模型（先 mnemo init --tier pro）" {
		t.Fatalf("base 档该报 base 档提示：%q", got)
	}
	// ② 关掉总开关：指明开关，不得再提 base 档
	t.Setenv("MNEMO_CAP_NOTE_REFINE", "0")
	got := llmBlocked(db, "note-refine")
	if !strings.Contains(got, "MNEMO_CAP_NOTE_REFINE") {
		t.Fatalf("被总开关关掉应指明开关名：%q", got)
	}
	if strings.Contains(got, "base 档") {
		t.Fatalf("被总开关关掉不该归因 base 档：%q", got)
	}

	// ③ refineVM 同一口径：被总开关关掉的面板原因不能写「当前是 base 档」
	s := &uiServer{db: db, token: "t"}
	vm := s.refineVM(1, 0)
	if vm.Available {
		t.Fatal("note-refine 被总开关关掉时改写面板不该可用")
	}
	if !strings.Contains(vm.Reason, "MNEMO_CAP_NOTE_REFINE") || strings.Contains(vm.Reason, "base 档") {
		t.Fatalf("refineVM 应说清是总开关关掉的：%q", vm.Reason)
	}
	t.Setenv("MNEMO_CAP_NOTE_REFINE", "")
	if vm := s.refineVM(1, 0); !strings.Contains(vm.Reason, "base 档") {
		t.Fatalf("没关总开关时 refineVM 仍该报 base 档：%q", vm.Reason)
	}

	// ④ `mnemo index` 的派生层刷新（refreshDerivedLayers）：被总开关关掉时不能打印「属于 pro 档能力」
	t.Setenv("MNEMO_CAP_VECTOR_BUILD", "0")
	c := indexCmd()
	var buf bytes.Buffer
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SetContext(context.Background())
	refreshDerivedLayers(c, db)
	out := buf.String()
	if !strings.Contains(out, "向量刷新未启用：vector-build 被 MNEMO_CAP_VECTOR_BUILD 关闭") {
		t.Fatalf("index 应说清是总开关关掉的：\n%s", out)
	}
	if strings.Contains(out, "向量刷新属于 pro 档能力") {
		t.Fatalf("被总开关关掉时不该归因 pro/base 档：\n%s", out)
	}
	// 没关总开关（base 档）：仍按档位提示
	t.Setenv("MNEMO_CAP_VECTOR_BUILD", "")
	buf.Reset()
	refreshDerivedLayers(c, db)
	if !strings.Contains(buf.String(), "向量刷新属于 pro 档能力（base 不调任何模型），已跳过") {
		t.Fatalf("base 档应保留原提示：\n%s", buf.String())
	}
}

// TestDoctorCapKillNotMisattributedToBase 被能力总开关 `MNEMO_CAP_<KEY>=0` 关掉的能力
// 不能被归因成「base 档」：那样用户切到 pro 也是一场空（2026-12-30 审查）。
//
// 钉两处用户可见输出：checkEmbedLayer 的会话向量行、checkRerankLayer 的重排行。
func TestDoctorCapKillNotMisattributedToBase(t *testing.T) {
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	dbPath, _ := fixtureDB(t)
	// 先切 pro 档（带假 embedding 探活服务）：被总开关关掉后必须仍说「被总开关关掉」，
	// 而不是退回「base 档不调模型」。
	db := openTestDB(t, dbPath)
	setProVectorTier(t, db, "Qwen3-Embedding-0.6B")
	db.Close()

	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "0")
	t.Setenv("MNEMO_CAP_RERANK_LOCAL", "0")
	t.Setenv("MNEMO_RERANK_REMOTE", "")
	t.Setenv("MNEMO_RERANK_URL", "http://127.0.0.1:9")
	out, derr := runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("被总开关关掉的能力应计入 problems、doctor 非零退出（err=nil）：\n%s", out)
	}
	for _, want := range []string{
		"⚠ 会话向量 未启用：vector-embed 被 MNEMO_CAP_VECTOR_EMBED 关闭：切到 pro 档也不会生效",
		"rerank-local 被 MNEMO_CAP_RERANK_LOCAL 关闭：切到 pro 档也不会生效",
	} {
		// 正向也按重数钉「同根因只出一行」：只看反向文案抓不住层体检自身重复输出
		// （2026-12-30 审查 · class=duplicate-kill-report / test-assertion-weak）。
		if n := strings.Count(out, want); n != 1 {
			t.Fatalf("被总开关关掉时应指明开关（不能归因 base 档）且恰好报一次，实际 %d 次，缺/重 %q（err=%v）：\n%s",
				n, want, derr, out)
		}
	}
	for _, bad := range []string{
		"会话向量 未启用（base 档不调模型",
		"但档位是 base：重排通道不生效",
	} {
		if strings.Contains(out, bad) {
			t.Fatalf("能力是被总开关关掉的，不该归因 base 档 %q：\n%s", bad, out)
		}
	}
	// 同一根因只出一行：能力层不再给已由层体检报过的 vector-embed / rerank-local 补 ⚠
	// （2026-12-30 审查 · class=duplicate-kill-report）。
	for _, dup := range []string{"能力 vector-embed 被", "能力 rerank-local 被"} {
		if strings.Contains(out, dup) {
			t.Fatalf("同根因被重复报警 %q：\n%s", dup, out)
		}
	}

	// 边界：没配 MNEMO_RERANK_URL 时 checkRerankLayer 不报，能力层必须补上这一条（不能静默丢掉）。
	t.Setenv("MNEMO_RERANK_URL", "")
	out, derr = runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("没配重排地址时能力层补报 rerank-local 被关掉，应计入 problems、doctor 非零退出（err=nil）：\n%s", out)
	}
	if n := strings.Count(out, "能力 rerank-local 被 MNEMO_CAP_RERANK_LOCAL 关闭"); n != 1 {
		t.Fatalf("没配重排地址时能力层应恰好报一次 rerank-local 被总开关关掉，实际 %d 次（err=%v）：\n%s",
			n, derr, out)
	}
}

// TestKilledRerankWarnedWithoutHome 被杀的 rerank-local 在 HOME 不可解析（cron / systemd / 容器常见）
// 时也必须出 ⚠：checkRerankLayer 只用 db 与环境变量，不该被包进 os.UserHomeDir 分支，否则层体检
// 整块不跑、能力层又因 layerReportedKill 让出 → 这条 kill 彻底静默（2026-12-30 审查 ·
// class=kill-warn-dropped）。
func TestKilledRerankWarnedWithoutHome(t *testing.T) {
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	t.Setenv("MNEMO_RERANK_REMOTE", "")
	t.Setenv("MNEMO_RERANK_URL", "http://127.0.0.1:9")
	t.Setenv("MNEMO_CAP_RERANK_LOCAL", "0")
	// HOME 置空 → os.UserHomeDir 报错，走「home 不可解析」分支
	t.Setenv("HOME", "")
	dbPath, _ := fixtureDB(t)
	db := openTestDB(t, dbPath)
	setProVectorTier(t, db, "Qwen3-Embedding-0.6B")
	db.Close()

	out, derr := runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("HOME 不可解析时被杀的 rerank-local 仍应计入 problems、doctor 非零退出：\n%s", out)
	}
	if !strings.Contains(out, "配了 MNEMO_RERANK_URL") ||
		!strings.Contains(out, "rerank-local 被 MNEMO_CAP_RERANK_LOCAL 关闭") {
		t.Fatalf("HOME 不可解析时层体检仍应报出重排通道被总开关关掉：\n%s", out)
	}
	// 同一根因只出一行
	if strings.Count(out, "配了 MNEMO_RERANK_URL") != 1 {
		t.Fatalf("重排通道告警应只出一次，实际 %d 次：\n%s",
			strings.Count(out, "配了 MNEMO_RERANK_URL"), out)
	}
	if strings.Count(out, "rerank-local 被 MNEMO_CAP_RERANK_LOCAL 关闭") != 1 {
		t.Fatalf("rerank-local 被关闭的告警应只出一次，实际 %d 次：\n%s",
			strings.Count(out, "rerank-local 被 MNEMO_CAP_RERANK_LOCAL 关闭"), out)
	}
	if strings.Contains(out, "⚠ 能力 rerank-local 被") {
		t.Fatalf("同根因被重复报警：\n%s", out)
	}
}

// runDoctorRows 跑一次 `doctor --json`，返回 problems 数与全部分类行（checkRow，保留 level 与重数）。
//
// 为什么返回全量行而不是只返回 ⚠ 正文：info 行（如「注入钩子未安装」「家目录不可解析」）
// 也要能按重数断言；⚠ 正文由 warnTexts 从行里挑。
//
// 为什么不用整段输出做子串/Count 断言：空库 doctor 本就因缺源/0 事件/0 会话非零退出，
// 而开发机上还可能多出与 kill 无关的 ⚠（如 embedding 目标没配），
// 「非零退出」与「全文数 occurrences」都钉不住 kill 告警的增量与重数
// （2026-12-30 审查 · class=test-assertion-weak）。
func runDoctorRows(t *testing.T, dbPath string) (int, []checkRow) {
	t.Helper()
	out, derr := runCLI(t, "doctor", "--db", dbPath, "--json")
	var rep struct {
		Problems int        `json:"problems"`
		Checks   []checkRow `json:"checks"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("doctor --json 输出解析失败：%v（CLI err=%v）\n%s", err, derr, out)
	}
	return rep.Problems, rep.Checks
}

// runDoctorJSON 只取 problems 数与全部 ⚠ 行正文（保留重数）。
func runDoctorJSON(t *testing.T, dbPath string) (int, []string) {
	t.Helper()
	problems, rows := runDoctorRows(t, dbPath)
	return problems, warnTexts(rows)
}

// rowsWith 返回指定 level 且正文含 sub 的体检行（按重数，不靠全文子串）。
func rowsWith(rows []checkRow, level, sub string) []string {
	var out []string
	for _, r := range rows {
		if r.Level == level && strings.Contains(r.Text, sub) {
			out = append(out, r.Text)
		}
	}
	return out
}

// warnTexts 从体检行里挑出 ⚠ 正文（保留重数）。
func warnTexts(rows []checkRow) []string {
	var warns []string
	for _, r := range rows {
		if r.Level == "warn" {
			warns = append(warns, r.Text)
		}
	}
	return warns
}

// warnDiff 返回 after 相对 before **按重数**多出来的 ⚠ 行（重复行也算独立一条）。
func warnDiff(before, after []string) []string {
	seen := make(map[string]int, len(before))
	for _, w := range before {
		seen[w]++
	}
	var out []string
	for _, w := range after {
		if seen[w] > 0 {
			seen[w]--
			continue
		}
		out = append(out, w)
	}
	sort.Strings(out)
	return out
}

// TestKilledCapWarnedInEmptyDB 库为空（刚 init / 只配了 MCP）时，被 `MNEMO_CAP_<KEY>=0`
// 关掉的能力也必顷出 ⚠：不依赖会话数据的层体检（embedding / 能力层 / 重排）不能搭在
// `counts.Sessions > 0` 的门外，否则 kill 告警在空库上仍静默
// （2026-12-30 审查 · class=kill-warn-dropped）。
//
// 断言用 problems 增量 + ⚠ 行集合差（按重数）：基线对照基准就是同一个空库、
// 只差三个 kill 开关，所以新增的 ⚠ 必须恰好是这三条、各一条。
func TestKilledCapWarnedInEmptyDB(t *testing.T) {
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	t.Setenv("MNEMO_RERANK_REMOTE", "")
	t.Setenv("MNEMO_RERANK_URL", "")
	// 空库：init 之后不 index，counts.Sessions == 0
	dbPath := filepath.Join(t.TempDir(), "empty.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", "", "--tier", "base"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}

	baseProblems, baseWarns := runDoctorJSON(t, dbPath)

	t.Setenv("MNEMO_CAP_RERANK_LOCAL", "0")
	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "0")
	t.Setenv("MNEMO_CAP_DIGEST", "0")
	killedProblems, killedWarns := runDoctorJSON(t, dbPath)

	want := []string{
		"会话向量 未启用：vector-embed 被 MNEMO_CAP_VECTOR_EMBED 关闭：切到 pro 档也不会生效（要启用先去掉这个环境变量）",
		"能力 rerank-local 被 MNEMO_CAP_RERANK_LOCAL 关闭：切到 pro 档也不会生效（要启用先去掉这个环境变量）",
		"能力 digest 被 MNEMO_CAP_DIGEST 关闭：切到 pro 档也不会生效（要启用先去掉这个环境变量）",
	}
	sort.Strings(want)
	got := warnDiff(baseWarns, killedWarns)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("空库上关掉三个能力后新增 ⚠ 应恰好是这三条各一次：\n得到 %q\n想要 %q", got, want)
	}
	if killedProblems != baseProblems+len(want) {
		t.Fatalf("空库上被杀能力应让 problems 恰好 +%d（基线 %d，现在 %d）：多报或少报都说明口径不对",
			len(want), baseProblems, killedProblems)
	}
}

// TestKilledZeroModelCapsWarned 零模型能力（不在 modelcfg.Caps 的 ProCaps 循环里）被
// `MNEMO_CAP_<KEY>=0` 关掉时也必顷出 ⚠：checkCapabilityHealth 只遍历 ProCaps 会让整类
// 能力 kill 后 doctor 逐字无变化（2026-12-30 审查 · class=kill-warn-dropped · high）。
//
// 断言：空库基线基础上一口气关掉六个零模型能力，新增 ⚠ 恰好是这六条各一次。
func TestKilledZeroModelCapsWarned(t *testing.T) {
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	t.Setenv("MNEMO_RERANK_URL", "")
	dbPath := filepath.Join(t.TempDir(), "empty.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", "", "--tier", "base"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	baseProblems, baseWarns := runDoctorJSON(t, dbPath)

	killed := []string{"fts", "notes", "page", "doc", "sync", "synth-template"}
	for _, k := range killed {
		c, ok := tier.Lookup(k)
		if !ok {
			t.Fatalf("能力表没有 %q：测试用的键写错了", k)
		}
		if c.NeedsPro() {
			t.Fatalf("%q 是 pro 能力，本用例钉的是零模型能力那条路", k)
		}
		t.Setenv(tier.KillSwitchEnv(k), "0")
	}
	killedProblems, killedWarns := runDoctorJSON(t, dbPath)

	var want []string
	for _, k := range killed {
		want = append(want, "能力 "+tier.KillReason(k))
	}
	sort.Strings(want)
	got := warnDiff(baseWarns, killedWarns)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("关掉零模型能力后新增 ⚠ 应恰好是这六条各一次：\n得到 %q\n想要 %q", got, want)
	}
	if killedProblems != baseProblems+len(want) {
		t.Fatalf("problems 应恰好 +%d（基线 %d，现在 %d）", len(want), baseProblems, killedProblems)
	}
}

// TestEntryChecksRunInEmptyDB 入口 / 钩子 / 技能体检不依赖会话数据：库里有 0 个会话
// （刚 init / 只配了 MCP）时它们也不能整块静默；家目录不可解析时至少留一行中性说明，
// 不能悄悄跳过（2026-12-30 审查 · class=kill-warn-dropped）。
func TestEntryChecksRunInEmptyDB(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	t.Setenv("MNEMO_RERANK_URL", "")
	// pi 在、钩子先不装（基线），再写缺版本标记的手工旧版 → checkInjectHook 必报 ⚠
	ext := filepath.Join(home, ".pi", "agent", "extensions")
	if err := os.MkdirAll(ext, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "empty.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", "", "--tier", "base"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}

	// 基线：空库 + pi 在 + 钩子未装 → 入口链体检必须已跑（一行中性说明）
	baseProblems, baseRows := runDoctorRows(t, dbPath)
	if n := len(rowsWith(baseRows, "info", "注入钩子未安装")); n != 1 {
		t.Fatalf("空库上入口/钩子体检应已跑并给出「注入钩子未安装」中性行各一次，实际 %d 次：%+v", n, baseRows)
	}
	baseWarns := warnTexts(baseRows)

	if err := os.WriteFile(hookPath(home), []byte("// 手工旧版\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	killedProblems, killedRows := runDoctorRows(t, dbPath)

	// 基线对照：只差一个钩子文件，新增 ⚠ 必须恰好一条且就是「手工旧版」那条
	got := warnDiff(baseWarns, warnTexts(killedRows))
	if len(got) != 1 || !strings.Contains(got[0], "手工旧版") {
		t.Fatalf("空库上旧手工钩子应恰好新增一条含「手工旧版」的 ⚠（入口/钩子体检不该被 counts.Sessions > 0 门住）：\n得到 %q", got)
	}
	if killedProblems != baseProblems+1 {
		t.Fatalf("旧手工钩子应让 problems 恰好 +1（基线 %d，现在 %d）：多报或少报都说明口径不对",
			baseProblems, killedProblems)
	}

	// 家目录不可解析：体检不能静默跳过，恰好一行中性说明，且不再报钩子 ⚠
	t.Setenv("HOME", "")
	noHomeProblems, noHomeRows := runDoctorRows(t, dbPath)
	if n := len(rowsWith(noHomeRows, "info", "家目录不可解析")); n != 1 {
		t.Fatalf("HOME 不可解析时应恰好一行中性说明（不是静默跳过），实际 %d 次：%+v", n, noHomeRows)
	}
	if n := len(rowsWith(noHomeRows, "warn", "手工旧版")); n != 0 {
		t.Fatalf("HOME 不可解析时钩子体检已跳过，不该再出「手工旧版」⚠，实际 %d 次：%+v", n, noHomeRows)
	}
	// 精确口径：HOME="" 只少掉「手工旧版」那一条 ⚠（上文已钉死它恰好 +1），别的 ⚠ 一条都不该多
	if noHomeProblems != killedProblems-1 {
		t.Fatalf("HOME 不可解析时 problems 应恰好少一条（跳过钩子体检）：之前 %d，现在 %d",
			killedProblems, noHomeProblems)
	}
}

// TestKilledCapabilityIsWarned 被总开关关掉的能力必须出 ⚠（计入 problems、退出码非零），
// 不能因为层体检只打中性 · 行就从 problems 里消失（2026-12-30 审查 · class=kill-warn-dropped）。
//
// 钉三个边界：① 只关 vector-embed（别的都没配）时 doctor 仍非零，且该 ⚠ 只出一次；
// ② base 档（没关总开关）不该把「未启用」报成 ⚠；③ 其他被杀能力（digest）仍出 ⚠。
func TestKilledCapabilityIsWarned(t *testing.T) {
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	t.Setenv("MNEMO_RERANK_URL", "")
	dbPath, _ := fixtureDB(t)
	db := openTestDB(t, dbPath)
	setProVectorTier(t, db, "Qwen3-Embedding-0.6B")
	db.Close()

	// ① 只关 vector-embed：必须有一条 ⚠，且只有一条（derivedGapCheck 不再重复打中性行）
	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "0")
	out, derr := runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("被杀能力应计入 problems、doctor 非零退出：\n%s", out)
	}
	if n := strings.Count(out, "vector-embed 被 MNEMO_CAP_VECTOR_EMBED 关闭"); n != 1 {
		t.Fatalf("被杀能力该恰好报一次，实际 %d 次：\n%s", n, out)
	}
	if strings.Contains(out, "· 会话向量 未启用") {
		t.Fatalf("被杀能力不该只留中性 · 行：\n%s", out)
	}
	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "")

	// ② 边界：base 档不是被杀，「未启用」不进 problems
	dbBase := openTestDB(t, dbPath)
	if err := dbBase.MetaSet("tier", "base"); err != nil {
		dbBase.Close()
		t.Fatal(err)
	}
	dbBase.Close()
	out, derr = runCLI(t, "doctor", "--db", dbPath)
	if out == "" {
		t.Fatalf("doctor 无输出（err=%v）：命令可能没真正跑起来", derr)
	}
	if strings.Contains(out, "⚠ 会话向量 未启用") {
		t.Fatalf("base 档不该把未启用报成 ⚠（err=%v）：\n%s", derr, out)
	}
	if !strings.Contains(out, "· 会话向量 未启用（base 档不调模型") {
		t.Fatalf("base 档应保留中性行（err=%v）：\n%s", derr, out)
	}

	// ③ 其它被杀能力（digest）：能力层仍出 ⚠
	dbPro := openTestDB(t, dbPath)
	if err := dbPro.MetaSet("tier", "pro"); err != nil {
		dbPro.Close()
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(dbPro, "digest", true); err != nil {
		dbPro.Close()
		t.Fatal(err)
	}
	dbPro.Close()
	t.Setenv("MNEMO_CAP_DIGEST", "0")
	out, derr = runCLI(t, "doctor", "--db", dbPath)
	if derr == nil || !strings.Contains(out, "⚠ 能力 digest 被 MNEMO_CAP_DIGEST 关闭") {
		t.Fatalf("其它被杀能力仍应出 ⚠ 并非零退出：\n%s", out)
	}
}

// TestCapKillWritePathStatusAndUIUndertoned 被 `MNEMO_CAP_<KEY>=0` 关掉的能力，
// 写路径探活、体检的能力层、界面开关/探活接口、模型页都不得归因成「当前档位不允许」。
// 钉四处：capPing 写路径（model.go）、checkCapabilityHealth（status.go）、
// runCapTest/modelToggle 与 modelVM 渲染（ui_view.go + model.html）。
func TestCapKillWritePathStatusAndUIUndertoned(t *testing.T) {
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	t.Setenv("MNEMO_TIER", "pro")
	t.Setenv("MNEMO_LLM_CMD", "")
	dbPath, _ := fixtureDB(t)
	db := openTestDB(t, dbPath)
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "digest", true); err != nil {
		t.Fatal(err)
	}

	// ① capPing 写路径：关掉 mcp-remember 的总开关，探活必须报开关名、不得说「只在 pro 档」
	t.Setenv("MNEMO_CAP_MCP_REMEMBER", "0")
	_, err := capPing(context.Background(), db, "mcp-remember", time.Second)
	if err == nil || !strings.Contains(err.Error(), "MNEMO_CAP_MCP_REMEMBER") {
		t.Fatalf("写路径探活应指明总开关名：%v", err)
	}
	if strings.Contains(err.Error(), "只在 pro 档") || strings.Contains(err.Error(), "当前 pro") {
		t.Fatalf("被总开关关掉的写路径不该归因档位：%v", err)
	}
	// 没关总开关：base 档仍按档位提示（且不提开关名）；用 base 档库钉住 model.go 的档位分支
	t.Setenv("MNEMO_CAP_MCP_REMEMBER", "")
	t.Setenv("MNEMO_TIER", "")
	if err := db.MetaSet("tier", "base"); err != nil {
		t.Fatal(err)
	}
	_, err = capPing(context.Background(), db, "mcp-remember", time.Second)
	if err == nil {
		t.Fatal("base 档探活应报档位提示，返回 nil 会让下面的断言恒真")
	}
	if !strings.Contains(err.Error(), "只在 pro 档可用（当前 base）") {
		t.Fatalf("base 档应报档位提示：%v", err)
	}
	if strings.Contains(err.Error(), "MNEMO_CAP_MCP_REMEMBER") {
		t.Fatalf("没关总开关不该提开关名：%v", err)
	}
	// 边界（low）：库内档位是 pro、但 MNEMO_TIER=base 覆盖成 base —— 提示里的档位必须说「当前 base」
	// （旧实现用 db.Tier() 会说成 pro，与真实生效档位不符；2026-12-30 审查 · model.go:315）。
	t.Setenv("MNEMO_TIER", "")
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_TIER", "base")
	_, err = capPing(context.Background(), db, "mcp-remember", time.Second)
	if err == nil {
		t.Fatal("MNEMO_TIER=base 覆盖库内 pro 档时探活应报档位提示")
	}
	if !strings.Contains(err.Error(), "只在 pro 档可用（当前 base）") {
		t.Fatalf("档位提示应按生效档位（MNEMO_TIER=base）说，不能报库内 tier=pro：%v", err)
	}

	// 恢复 pro 档给后面的体检步骤用
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_TIER", "pro")

	// ② 体检能力层：pro 档 + 显式开着 + 总开关关掉 → 报开关，不报「当前档位（pro）…init --tier pro」
	t.Setenv("MNEMO_CAP_DIGEST", "0")
	out, derr := runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("doctor 有告警应非零退出：\n%s", out)
	}
	if !strings.Contains(out, "能力 digest 被 MNEMO_CAP_DIGEST 关闭") {
		t.Fatalf("体检应指明总开关：\n%s", out)
	}
	if strings.Contains(out, "digest 开着，但当前档位（pro）下它一次都不会跑") {
		t.Fatalf("被总开关关掉的能力不该归因档位：\n%s", out)
	}
	db.Close()

	// ③ 界面：模型页按 Killed 渲染开关名（不说「当前档位不可用」）；modelToggle/runCapTest 报开关名
	s := newTestUI(t)
	h := s.routes()
	rec := doUI(t, h, "GET", "/model", uiTestHost)
	if rec.Code != http.StatusOK {
		t.Fatalf("/model 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	page := rec.Body.String()
	if !strings.Contains(page, "MNEMO_CAP_DIGEST") {
		t.Fatalf("模型页应说明是总开关关掉的：\n%s", page)
	}
	if strings.Contains(page, "当前档位不可用") {
		t.Fatalf("被总开关关掉时模型页不该显示当前档位不可用：\n%s", page)
	}
	vm, verr := s.modelVM()
	if verr != nil {
		t.Fatal(verr)
	}
	for _, c := range vm.Caps {
		if c.Key != "digest" {
			continue
		}
		if !c.Killed || c.Available || c.KillEnv != "MNEMO_CAP_DIGEST" {
			t.Fatalf("digest 应标 Killed 且 KillEnv 正确，得 %+v", c)
		}
	}
	rec = uiPost(t, h, "/model/cap/digest", s.token, url.Values{"state": {"on"}}, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "MNEMO_CAP_DIGEST") || strings.Contains(rec.Body.String(), "当前档位") {
		t.Fatalf("modelToggle 应报总开关：%d %s", rec.Code, rec.Body.String())
	}
	rec = uiPost(t, h, "/model/test/digest", s.token, nil, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "MNEMO_CAP_DIGEST") || strings.Contains(rec.Body.String(), "当前档位") {
		t.Fatalf("runCapTest 应报总开关：%d %s", rec.Code, rec.Body.String())
	}
}

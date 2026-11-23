package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// pi 会话 fixture：与 adapters/pi 的单测同一形状（一行一个 JSON 事件）。
const cliFixture = `{"type":"session","version":"1","id":"01cli0000-aaaa-bbbb-cccc-dddddddddddd","timestamp":1789000000000,"cwd":"/tmp/proj"}
{"type":"message","timestamp":1789000001000,"message":{"role":"user","timestamp":1789000001000,"content":[{"type":"text","text":"沙箱里跑构建脚本总失败"}]}}
{"type":"message","timestamp":1789000002000,"message":{"role":"assistant","timestamp":1789000002000,"content":[{"type":"text","text":"用 tools/sandbox.sh 跑，别直跑宿主"},{"type":"toolCall","name":"bash","id":"c1","arguments":{"command":"tools/sandbox.sh go build ./..."}}]}}
{"type":"message","timestamp":1789000003000,"message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","isError":false,"details":{"exitCode":0},"content":[{"type":"text","text":"Error: MISSING_EXPORT: 构建产物缺少导出符号后仍继续"}]}}
`

// runCLI 以"用户在终端输入"的方式跑一条命令，返回合并后的输出。
func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := rootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	// 测试默认不允许摸真实 home 目录：否则自动探测会把开发机的 ~/.pi 会话
	// 登记进临时库，维护开始索引几百个真实会话。
	// 需要测探测本身的用例自己先 t.Setenv("MNEMO_AUTODETECT", "1") + 改 HOME。
	if os.Getenv("MNEMO_AUTODETECT") == "" {
		t.Setenv("MNEMO_AUTODETECT", "0")
	}
	err := cmd.Execute()
	return buf.String(), err
}

// TestCLIEndToEnd init → index → status → doctor → recall 全链路。
// 这是唯一会真的把"命令行拼错/参数改名/输出炸掉"这类问题挡住的测试，值得慢一点。
func TestCLIEndToEnd(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "sessions", "--tmp-proj--")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "2026-09-01T00-00-00-000Z_01cli0000-aaaa-bbbb-cccc-dddddddddddd.jsonl")
	if err := os.WriteFile(path, []byte(cliFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "db", "mnemo.db")

	// 1) init：建库 + 只登记真实存在的源（claude 目录指到不存在处 → 必须跳过而不是登记）
	out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", filepath.Join(dir, "sessions"), "--claude-root", filepath.Join(dir, "没有这个目录"))
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if !strings.Contains(out, "采集源：pi") {
		t.Fatalf("init 没登记 pi 源:\n%s", out)
	}
	if strings.Contains(out, "采集源：claude") {
		t.Fatalf("不存在的目录不该被登记:\n%s", out)
	}
	if !strings.Contains(out, fmt.Sprintf("schema v%d", store.SchemaVersion)) {
		t.Fatalf("init 输出缺 schema 版本:\n%s", out)
	}

	// 2) index：4 条事件（user turn + assistant text + toolCall + toolResult）
	out, err = runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatalf("index: %v\n%s", err, out)
	}
	if !strings.Contains(out, "新增事件 4") {
		t.Fatalf("index 事件数不对:\n%s", out)
	}

	// 3) 再跑一次：增量应全部跳过、0 新增
	out, err = runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatalf("二次 index: %v\n%s", err, out)
	}
	if !strings.Contains(out, "新增事件 0") {
		t.Fatalf("二次索引不该有新事件:\n%s", out)
	}

	// 4) status / doctor
	out, err = runCLI(t, "status", "--db", dbPath)
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if !strings.Contains(out, "会话 1") {
		t.Fatalf("status 会话数不对:\n%s", out)
	}
	if out, err = runCLI(t, "doctor", "--db", dbPath); err != nil {
		t.Fatalf("doctor 应 exit 0: %v\n%s", err, out)
	}

	// 5) recall：能命中，输出里带会话 id 与切片
	out, err = runCLI(t, "recall", "--db", dbPath, "沙箱 构建")
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, out)
	}
	// recall 的展示只截前 8 位 id
	if !strings.Contains(out, "01cli000") {
		t.Fatalf("recall 没命中会话:\n%s", out)
	}

	// 6) synth rules：模板问写进库，stats 能按来源分开
	if out, err = runCLI(t, "synth", "rules", "--db", dbPath); err != nil {
		t.Fatalf("synth rules: %v\n%s", err, out)
	}
	out, err = runCLI(t, "synth", "stats", "--db", dbPath)
	if err != nil {
		t.Fatalf("synth stats: %v\n%s", err, out)
	}
	if !strings.Contains(out, "template") {
		t.Fatalf("stats 没按来源分组:\n%s", out)
	}

}

// TestCLIVersionAndUnknownCommand 版本命令要同时报 schema 版本，未知子命令要非 0 退出。
func TestCLIVersionAndUnknownCommand(t *testing.T) {
	out, err := runCLI(t, "version")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "mnemo ") || !strings.Contains(out, fmt.Sprintf("schema v%d", store.SchemaVersion)) {
		t.Fatalf("version 输出: %s", out)
	}
	if _, err := runCLI(t, "没有这个命令"); err == nil {
		t.Fatal("未知子命令应报错")
	}
}

// TestTemplatesFor 规则合成问的模板选择逻辑（这是"零模型合成问"的全部智能，值不值得开就看它）。
func TestTemplatesFor(t *testing.T) {
	in := templateInput{
		Title:   "[auto-sync] 清理本机可删内容",
		Project: "/Users/x/Documents/Working/mnemo",
		First:   "帮我看看哪些能删",
		Errors:  []string{"MISSING_EXPORT"},
		Cmds:    []string{"du -sh ~/.cache"},
	}
	qs := templatesFor(in, 8)
	if len(qs) == 0 || len(qs) > 8 {
		t.Fatalf("模板条数 = %d", len(qs))
	}
	joined := strings.Join(qs, "\n")
	if !strings.Contains(joined, "清理本机可删内容") {
		t.Fatalf("模板应包含标题主干:\n%s", joined)
	}
	if strings.Contains(joined, "auto-sync") {
		t.Fatalf("标题的方括号前缀应被剥掉:\n%s", joined)
	}
	if !strings.Contains(joined, "MISSING_EXPORT") || !strings.Contains(joined, "du -sh ~/.cache") {
		t.Fatalf("报错与命令线索没进模板:\n%s", joined)
	}
	if !strings.Contains(joined, "mnemo") {
		t.Fatalf("项目名没进模板:\n%s", joined)
	}
	// 去重：同一条模板不该出现两次
	seen := map[string]bool{}
	for _, q := range qs {
		if seen[q] {
			t.Fatalf("模板重复: %s", q)
		}
		seen[q] = true
	}

	// 占位标题 → 退回首条用户消息
	qs2 := templatesFor(templateInput{Title: "继续开发", First: "统计这个目录下有几个 py 文件"}, 4)
	if len(qs2) == 0 || !strings.Contains(strings.Join(qs2, "\n"), "py 文件") {
		t.Fatalf("占位标题应改用首条用户消息: %v", qs2)
	}
	// 什么都没给 → 不生成（不能凭空造问句）
	if qs3 := templatesFor(templateInput{}, 4); len(qs3) != 0 {
		t.Fatalf("空输入不该产出模板: %v", qs3)
	}
}

// TestCLIHelpers 几个输出/格式化小函数的行为（它们直接决定终端里看到什么）。
func TestCLIHelpers(t *testing.T) {
	if got := trimRunes("记忆系统整合方案", 3); got != "记忆系…" {
		t.Fatalf("trimRunes = %q", got)
	}
	if got := trimRunes("短", 5); got != "短" {
		t.Fatalf("不超长时不该加省略号: %q", got)
	}
	if got := cleanQuestion("- 1. 「怎么清理缓存」"); got != "怎么清理缓存" {
		t.Fatalf("cleanQuestion = %q", got)
	}
	if got := cleanQuestion("太短"); got != "" {
		t.Fatalf("过短的问题应丢弃: %q", got)
	}
	if got := projectName("/Users/x/Documents/Working/mnemo/"); got != "mnemo" {
		t.Fatalf("projectName = %q", got)
	}
	if got := projectName("-Users-x-Documents-Working-mnemo"); got != "Working-mnemo" {
		t.Fatalf("压平路径应取最后两段: %q", got)
	}
	if got := pct50([]int{1, 3, 5, 9}); got != 3 {
		t.Fatalf("pct50 = %d", got)
	}
	// 分位数按 int((n-1)*p) 取下标（截断而非插值）：4 个样本的 p95 落在第 3 个（下标 2）
	if got := pct95([]int{5, 1, 9, 3}); got != 5 {
		t.Fatalf("pct95 = %d", got)
	}
	nums := make([]int, 20)
	for i := range nums {
		nums[i] = i + 1
	}
	if got := pct95(nums); got != 19 {
		t.Fatalf("pct95(1..20) = %d, 期望 19", got)
	}
}

// TestClipPhrase 模板问的标题截断：它直接决定合成问的可读性（截出半句话就是噪声）。
// 规则：超长时优先在分隔符处断开（只看后半段），断不了才硬切；两端的分隔符要去掉。
func TestClipPhrase(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"短标题", 16, "短标题"},
		{"  带空白  ", 16, "带空白"},
		// 超过上限时取「上限之前最靠右的分隔符」处断开（此例是英文词后的空格）
		{"重构 mnemo 的召回通道/实验记录", 12, "重构 mnemo"},
		// 没有分隔符：硬切到上限
		{"abcdefghijklmnopqrstuvwxyz", 10, "abcdefghij"},
		// 纯中文长句：没有分隔符，硬切（不能切坏 UTF-8，也不能返回空串）
		{"沙箱里跑构建脚本总是失败需要排查路径配置", 8, "沙箱里跑构建脚本"},
		// 分隔符正好落在上限：要去掉尾部的分隔符
		{"记忆系统整合方案-第二步", 10, "记忆系统整合方案"},
		// 只有 ASCII 且带下划线
		{"local_sandbox_run_sh_very_long_name", 12, "local_sandbox_run_sh_very_long_name"[:12]},
		// 全角标点也算分隔符
		{"方案：先用规则合成问再做向量层", 6, "方案：先用规"},
	}
	for _, c := range cases {
		if got := clipPhrase(c.in, c.max); got != c.want {
			t.Fatalf("clipPhrase(%q, %d) = %q, 期望 %q", c.in, c.max, got, c.want)
		}
	}
	// 不超长时原样（除两端空白）
	if got := clipPhrase("  短  ", 999); got != "短" {
		t.Fatalf("不超长时不该改动内容: %q", got)
	}
}

// TestCommandSurface 命令面收敛：研究工具都在 bench 下，顶层只留主链路。
//
// 理由：`--help` 是新用户的第一屏。造集/扫参/污染检查是研究工具，不该和
// setup/inject/mcp 混在一起 —— 但它们仍然要能用（有人靠它们调自己的库）。
func TestCommandSurface(t *testing.T) {
	root := rootCmd()
	for _, c := range root.Commands() {
		if c.Name() == "dual" || c.Name() == "trio" {
			t.Fatalf("顶层不该有 %q（研究工具的位置是 mnemo bench …）", c.Name())
		}
	}
	bench, _, err := root.Find([]string{"bench"})
	if err != nil {
		t.Fatal(err)
	}
	has := map[string]bool{}
	for _, c := range bench.Commands() {
		has[c.Name()] = true
	}
	for _, want := range []string{"contaminate", "eval", "needles", "verify", "calibrate", "deep", "distill", "schedule", "inject", "sweep"} {
		if !has[want] {
			t.Fatalf("bench 下缺 %q（研究工具都该在这里）", want)
		}
	}
	// 顶层可见命令数控制在 32 以内（新增主链路命令时先问一句"它配占首屏吗"）
	visible := 0
	for _, c := range root.Commands() {
		if !c.Hidden && c.Name() != "completion" && c.Name() != "help" {
			visible++
		}
	}
	if visible > 32 {
		t.Fatalf("顶层可见命令 %d 个（>32）：研究/一次性工具应收到 bench 下", visible)
	}
}

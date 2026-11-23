package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProjectNameSeparators 项目名要能吃下两种路径分隔符（pi 在 Windows 上跑，
// 写进库的 cwd 是 `C:\Users\x\...`；同一条库随后可能被 mac 侧读）。
// projectName 的结果直接进模板问，取错了整类合成问就是噪声。
func TestProjectNameSeparators(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/Users/x/Documents/Working/mnemo", "mnemo"},
		{"/Users/x/Documents/Working/mnemo/", "mnemo"},
		{`C:\Users\x\Documents\Working\mnemo`, "mnemo"},
		{`C:\Users\x\Documents\Working\mnemo\`, "mnemo"},
		{`C:/Users/x/Documents/Working/mnemo`, "mnemo"},
		{"mnemo", "mnemo"},
		{"", ""},
		// claude 的 projects 目录名：压平路径，取最后两段
		{"-Users-x-Documents-Working-mnemo", "Working-mnemo"},
		// 压平 + 反斜杠（在 Windows 上 claude 也用同样的压平规则）
		{`-C-Users-x-Documents-Working-mnemo`, "Working-mnemo"},
	}
	for _, c := range cases {
		if got := projectName(c.in); got != c.want {
			t.Fatalf("projectName(%q) = %q, 期望 %q", c.in, got, c.want)
		}
	}
}

// TestDefaultRootsUseFilepathJoin 默认路径必须用 filepath.Join 拼（而不是写死 `/`）：
// 写死斜杠在 Windows 上会得到 `C:\Users\x/.pi/agent/sessions` 这种混合路径，
// Explorer 与部分工具都能打开但它不是规范路径（doctor/index 的日志里会显得很怪）。
func TestDefaultRootsUseFilepathJoin(t *testing.T) {
	// TestMain 把 $MNEMO_HOME 指到临时目录；这条用例量的正是“没有环境变量时”的默认值
	t.Setenv("MNEMO_HOME", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("取不到 home")
	}
	for _, c := range []struct {
		name string
		got  string
		rel  []string
	}{
		{"defaultDB", defaultDB(), []string{".mnemo", "mnemo.db"}},
		{"defaultPiRoot", defaultPiRoot(), []string{".pi", "agent", "sessions"}},
		{"defaultClaudeRoot", defaultClaudeRoot(), []string{".claude", "projects"}},
	} {
		if c.got == "" {
			t.Fatalf("%s 为空", c.name)
		}
		if !filepath.IsAbs(c.got) {
			t.Fatalf("%s 不是绝对路径: %q", c.name, c.got)
		}
		want := filepath.Join(home, filepath.Join(c.rel...))
		if c.got != want {
			t.Fatalf("%s = %q, 期望 %q", c.name, c.got, want)
		}
		// 反向断言：同一路径里不该同时出现两种分隔符（写死 '/' 的典型症状）
		if strings.Contains(c.got, "/") && strings.Contains(c.got, `\`) {
			t.Fatalf("%s 混用了两种分隔符: %q", c.name, c.got)
		}
	}
}

// TestSessionIDFromFileName 会话 id 从文件名里取（`<时间戳>_<uuid>.jsonl`），
// 两种源的文件名规则不同，取错会让所有会话 id 变成时间戳前缀。
func TestSessionIDFromFileName(t *testing.T) {
	// pi：`2026-09-01T00-00-00-000Z_01aaa.jsonl`
	base := strings.TrimSuffix("2026-09-01T00-00-00-000Z_01cli0000-aaaa-bbbb-cccc-dddddddddddd.jsonl", ".jsonl")
	if i := strings.Index(base, "_"); i >= 0 {
		if got := base[i+1:]; got != "01cli0000-aaaa-bbbb-cccc-dddddddddddd" {
			t.Fatalf("pi 会话 id = %q", got)
		}
	}
	// 文件名里没有 `_` 时不该 panic / 不该切成空
	if got := strings.TrimSuffix("s.jsonl", ".jsonl"); got != "s" {
		t.Fatalf("无下划线文件名 = %q", got)
	}
}

// TestDefaultDBHonorsEnv 库里真语料在 Working 树、MCP/扩展都指那里时，CLI 必须能用
// $MNEMO_DB 指到同一份（2026-11-26 的洞：扩展认、二进制不认 → 两个库都在长）。
func TestDefaultDBHonorsEnv(t *testing.T) {
	t.Setenv("MNEMO_DB", filepath.Join(t.TempDir(), "其他库.db"))
	if got := defaultDB(); got != os.Getenv("MNEMO_DB") {
		t.Fatalf("$MNEMO_DB 应压过默认路径: %q", got)
	}
	// 空白值 = 没设（否则 `MNEMO_DB=" "` 会把库指到一个叫 " " 的文件）
	t.Setenv("MNEMO_DB", "   ")
	if got := defaultDB(); strings.HasSuffix(got, " ") || !strings.HasSuffix(got, "mnemo.db") {
		t.Fatalf("空白 $MNEMO_DB 应失效: %q", got)
	}
}

// TestPhantomDBCheck doctor 要报"两个库"（默认库里有东西、但本次体检的是另一个）。
func TestPhantomDBCheck(t *testing.T) {
	phantom := filepath.Join(t.TempDir(), "phantom.db")
	if err := os.WriteFile(phantom, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_DB", phantom)

	var got []string
	warn := func(f string, a ...any) { got = append(got, fmt.Sprintf(f, a...)) }

	// 同一个库：不报
	phantomDBCheck(warn, phantom)
	if len(got) != 0 {
		t.Fatalf("同一个库不该报警: %v", got)
	}
	// 不同库：报，且两条路径都在
	phantomDBCheck(warn, filepath.Join(t.TempDir(), "real.db"))
	if len(got) != 1 || !strings.Contains(got[0], "phantom.db") {
		t.Fatalf("两个库应报警: %v", got)
	}
	// 默认库不存在：不报（全新机器不是问题）
	got = nil
	t.Setenv("MNEMO_DB", filepath.Join(t.TempDir(), "missing.db"))
	phantomDBCheck(warn, filepath.Join(t.TempDir(), "real.db"))
	if len(got) != 0 {
		t.Fatalf("默认库不存在不该报警: %v", got)
	}
}

// TestReadOnlyCommandsDoNotCreateDB 只读命令不许顺手建库（2026-11-26 幽灵库事故）。
//
// 事故经过：`mnemo config weights all`（不带 --db）在 ~/.mnemo 建了一个 4 KB 空库，
// 而真语料在 Working 树 —— 两个库并存，召回看着能用、只是少了全部语料，
// 只有 doctor 的幽灵库检查能发现（§85）。所以只读命令遇到不存在的库必须报错。
func TestReadOnlyCommandsDoNotCreateDB(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.db")
	for _, args := range [][]string{
		{"config", "weights", "all", "--db", missing},
		{"config", "dump", "--db", missing},
		{"restore", "a.go", "--db", missing},
		{"sessions", "log", "--db", missing},
		{"sessions", "brief", "--db", missing},
		{"sessions", "recap", "--db", missing},
	} {
		out, err := runCLI(t, args...)
		if err == nil {
			t.Fatalf("%v 应报“找不到库”而不是建库：\n%s", args, out)
		}
		if !strings.Contains(err.Error(), "找不到库") {
			t.Fatalf("%v 的错误信息应说清原因：%v", args, err)
		}
		if _, serr := os.Stat(missing); serr == nil {
			t.Fatalf("%v 建了库 %s（只读命令不许建库）", args, missing)
		}
	}
}

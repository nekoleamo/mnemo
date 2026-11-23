package domain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBuiltinPacksParse 内置包必须能解析且通过校验（这是"内置包坏了"的唯一防线）。
func TestBuiltinPacksParse(t *testing.T) {
	names := Names()
	if len(names) < 2 {
		t.Fatalf("至少应有 zh-coding / en-coding，得到 %v", names)
	}
	for _, n := range names {
		p, err := Load(n)
		if err != nil {
			t.Fatalf("加载 %s：%v", n, err)
		}
		if !p.Builtin || !strings.HasPrefix(p.Path, "<builtin>") {
			t.Fatalf("%s 应来自内置包，实际 %s", n, p.Path)
		}
		if len(p.Extract.Markers) == 0 || len(p.Extract.Kinds) == 0 {
			t.Fatalf("%s 缺 markers/kinds", n)
		}
	}
}

// TestZhCodingMatchesLegacyTable 搬家不能搬丢：中文包必须覆盖历史上所有标记词。
//
// 这条是"行为逐字节不变"的护栏 —— 词表搬到 YAML 后，只要漏一个词，
// 抽取结果就会静默变化（笔记少一条、接受率变化），而没人会注意到。
func TestZhCodingMatchesLegacyTable(t *testing.T) {
	p, err := Load("zh-coding")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{ // 词 → kind（历史表）
		"根因": "gotcha", "原因是": "gotcha", "因为": "gotcha",
		"教训": "convention", "不要再": "convention", "以后": "convention",
		"一律": "convention", "必须": "convention", "禁止": "convention", "不能": "convention",
		"已修复": "decision", "已解决": "decision", "修好了": "decision", "已改": "decision", "已确认": "decision",
		"决定": "decision", "结论": "decision", "方案定为": "decision", "拍板": "decision", "就用": "decision", "改成": "decision",
		"注意": "gotcha", "坑": "gotcha", "踩到": "gotcha", "坑点": "gotcha", "陷阱": "gotcha",
		"默认": "convention", "约定": "convention", "规范": "convention", "口径": "convention",
		"待办": "todo", "TODO": "todo", "下一步要做": "todo", "还没做": "todo",
	}
	got := map[string]string{}
	for _, m := range p.Extract.Markers {
		for _, w := range m.Words {
			got[w] = m.Kind
		}
	}
	for w, kind := range want {
		if got[w] != kind {
			t.Fatalf("标记词 %q 应为 %s，实际 %q（词表搬家搬丢了？）", w, kind, got[w])
		}
	}
	if len(got) != len(want) {
		t.Fatalf("词数 %d ≠ 历史 %d（多了/少了都要确认）", len(got), len(want))
	}
	// 反信号也要在（问句、过程描述被排除）
	for _, neg := range []string{"？", "吗", "要不要", "我来", "现在开始"} {
		found := false
		for _, x := range p.Extract.Negatives {
			if x == neg {
				found = true
			}
		}
		if !found {
			t.Fatalf("反信号缺 %q", neg)
		}
	}
	// 权重顺序：根因(1.0) > 教训(0.9) > 决定(0.8) > 注意(0.7) > 默认(0.6) > 待办(0.4)
	wantW := map[string]float64{"根因": 1.0, "教训": 0.9, "决定": 0.8, "注意": 0.7, "默认": 0.6, "待办": 0.4}
	for _, m := range p.Extract.Markers {
		for _, w := range m.Words {
			if exp, ok := wantW[w]; ok && m.Weight != exp {
				t.Fatalf("标记词 %q 权重 %.2f ≠ 历史 %.2f", w, m.Weight, exp)
			}
		}
	}
}

// TestExternalPackOverridesBuiltin 外部目录同名包覆盖内置包（并且能看出实际路径）。
func TestExternalPackOverridesBuiltin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MNEMO_HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, "domains"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `apiVersion: 1
name: mydomain
description: 私有域
extract:
  markers:
    - {weight: 1.0, kind: decision, words: [拍板了]}
  negatives: ["?"]
  pronouns: [它]
  kinds: [decision]
`
	if err := os.WriteFile(filepath.Join(dir, "domains", "mydomain.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := Load("mydomain")
	if err != nil {
		t.Fatalf("加载私有域：%v", err)
	}
	if p.Builtin || !strings.HasSuffix(p.Path, "mydomain.yaml") {
		t.Fatalf("应走外部文件，实际 %s（builtin=%v）", p.Path, p.Builtin)
	}
	found := false
	for _, n := range Names() {
		if n == "mydomain" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Names 里应有 mydomain：%v", Names())
	}
}

// TestExtendsMergesAndDetectsCycle 继承：子包覆盖标量、追加词表；成环要报错（不能无限递归）。
func TestExtendsMergesAndDetectsCycle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MNEMO_HOME", dir)
	dom := filepath.Join(dir, "domains")
	if err := os.MkdirAll(dom, 0o755); err != nil {
		t.Fatal(err)
	}
	base := `apiVersion: 1
name: base
extract:
  markers:
    - {weight: 1.0, kind: gotcha, words: [root cause]}
  kinds: [gotcha, decision]
`
	child := `apiVersion: 1
name: child
extends: base
language: de
extract:
  markers:
    - {weight: 0.9, kind: decision, words: [entschieden]}
`
	for name, body := range map[string]string{"base.yaml": base, "child.yaml": child} {
		if err := os.WriteFile(filepath.Join(dom, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p, err := Load("child")
	if err != nil {
		t.Fatalf("加载 child：%v", err)
	}
	if p.Language != "de" {
		t.Fatalf("子包应覆盖标量，得到 %q", p.Language)
	}
	var words []string
	for _, m := range p.Extract.Markers {
		words = append(words, m.Words...)
	}
	if len(words) != 2 {
		t.Fatalf("父包词表应被继承（追加），得到 %v", words)
	}

	// 成环
	loop := `apiVersion: 1
name: loop
extends: loop
extract: {kinds: [decision], markers: [{weight: 1, kind: decision, words: [x]}]}
`
	if err := os.WriteFile(filepath.Join(dom, "loop.yaml"), []byte(loop), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load("loop"); err == nil || !strings.Contains(err.Error(), "成环") {
		t.Fatalf("自继承应报成环：%v", err)
	}
}

// TestValidateRejectsBadPacks 校验要挡住每一类"配错了但能跑"的情况。
func TestValidateRejectsBadPacks(t *testing.T) {
	cases := map[string]struct {
		pack Pack
		want string
	}{
		"apiVersion 缺失": {Pack{Name: "x", Extract: Extract{
			Kinds: []string{"decision"}, Markers: []Marker{{Weight: 1, Kind: "decision", Words: []string{"a"}}}}}, "apiVersion"},
		"kind 不在 kinds 里": {Pack{APIVersion: 1, Name: "x", Extract: Extract{
			Kinds: []string{"decision"}, Markers: []Marker{{Weight: 1, Kind: "gotcha", Words: []string{"a"}}}}}, "不在 extract.kinds"},
		"空词": {Pack{APIVersion: 1, Name: "x", Extract: Extract{
			Kinds: []string{"decision"}, Markers: []Marker{{Weight: 1, Kind: "decision", Words: []string{" "}}}}}, "空词"},
		"同一个词两个 kind": {Pack{APIVersion: 1, Name: "x", Extract: Extract{
			Kinds: []string{"decision", "gotcha"}, Markers: []Marker{
				{Weight: 1, Kind: "decision", Words: []string{"坑"}},
				{Weight: 1, Kind: "gotcha", Words: []string{"坑"}}}}}, "同时属于"},
		"权重越界": {Pack{APIVersion: 1, Name: "x", Extract: Extract{
			Kinds: []string{"decision"}, Markers: []Marker{{Weight: 9, Kind: "decision", Words: []string{"a"}}}}}, "越界"},
	}
	for name, c := range cases {
		err := Validate(&c.pack)
		if err == nil {
			t.Fatalf("%s 应报错", name)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s 的报错应含 %q，实际：%v", name, c.want, err)
		}
	}
}

// TestPackSizeLimit 词表包不该塞语料（超限直接拒绝）。
func TestPackSizeLimit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MNEMO_HOME", dir)
	dom := filepath.Join(dir, "domains")
	if err := os.MkdirAll(dom, 0o755); err != nil {
		t.Fatal(err)
	}
	big := "apiVersion: 1\nname: big\nextract: {kinds: [decision], markers: [{weight: 1, kind: decision, words: [a]}]}\n# " +
		strings.Repeat("x", MaxPackBytes+10)
	if err := os.WriteFile(filepath.Join(dom, "big.yaml"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load("big"); err == nil || !strings.Contains(err.Error(), "字节") {
		t.Fatalf("超大包应被拒：%v", err)
	}
}

// TestResolvePrecedence 选择器优先级：--domain > MNEMO_DOMAIN > meta > 默认。
func TestResolvePrecedence(t *testing.T) {
	if got := Resolve("", ""); got != "zh-coding" {
		t.Fatalf("默认应是 zh-coding，得到 %s", got)
	}
	if got := Resolve("", "meta-pack"); got != "meta-pack" {
		t.Fatalf("meta 应生效，得到 %s", got)
	}
	t.Setenv("MNEMO_DOMAIN", "env-pack")
	if got := Resolve("", "meta-pack"); got != "env-pack" {
		t.Fatalf("环境变量应压过 meta，得到 %s", got)
	}
	if got := Resolve("flag-pack", "meta-pack"); got != "flag-pack" {
		t.Fatalf("--domain 应最高，得到 %s", got)
	}
}

// TestLoadUnknownPackListsAvailable 找不到包时要给出可用列表（可执行的下一步）。
func TestLoadUnknownPackListsAvailable(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	_, err := Load("nope")
	if err == nil || !strings.Contains(err.Error(), "可用") {
		t.Fatalf("应列出可用包：%v", err)
	}
	if _, err := Load("../etc/passwd"); err == nil {
		t.Fatal("包名不能含路径分隔符")
	}
}

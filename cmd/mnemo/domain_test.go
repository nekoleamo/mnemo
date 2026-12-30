package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDomainCLILoop ls → new → validate → use → 回滚 全链路。
//
// 为什么值得一条端到端：这条链是"别人换域"的全部操作面。任何一环断了，
// 开源后第一个换域的人就卡住（而我自己在中文语料上永远不会遇到）。
func TestDomainCLILoop(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)

	// ls：内置包要列出来
	out, err := runCLI(t, "domain", "ls", "--db", dbPath)
	if err != nil {
		t.Fatalf("domain ls: %v\n%s", err, out)
	}
	for _, want := range []string{"zh-coding", "en-coding", "内置"} {
		if !strings.Contains(out, want) {
			t.Fatalf("ls 缺 %q：\n%s", want, out)
		}
	}

	// new：脚手架写到 $MNEMO_HOME/domains，且文件本身合法
	if out, err := runCLI(t, "domain", "new", "mydomain", "--db", dbPath); err != nil {
		t.Fatalf("domain new: %v\n%s", err, out)
	}
	path := filepath.Join(home, "domains", "mydomain.yaml")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("脚手架没写文件：%v", err)
	}
	// 重复创建要拒绝（不静默覆盖别人的词表）
	if _, err := runCLI(t, "domain", "new", "mydomain", "--db", dbPath); err == nil {
		t.Fatal("重复创建应报错")
	}

	// validate
	if out, err := runCLI(t, "domain", "validate", path); err != nil {
		t.Fatalf("validate: %v\n%s", err, out)
	}

	// show：必须打印**实际加载路径**（省掉"改了没生效"的排查）
	out, err = runCLI(t, "domain", "show", "mydomain", "--db", dbPath)
	if err != nil {
		t.Fatalf("domain show: %v\n%s", err, out)
	}
	if !strings.Contains(out, path) {
		t.Fatalf("show 应打印实际路径 %s：\n%s", path, out)
	}

	// use → meta 生效 → 回滚
	if out, err := runCLI(t, "domain", "use", "mydomain", "--db", dbPath); err != nil {
		t.Fatalf("domain use: %v\n%s", err, out)
	}
	out, err = runCLI(t, "domain", "ls", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("ls json: %v\n%s", err, out)
	}
	var rows []struct {
		Name   string `json:"name"`
		Active bool   `json:"active"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("不是合法 JSON：%v\n%s", err, out)
	}
	var active string
	for _, r := range rows {
		if r.Active {
			active = r.Name
		}
	}
	if active != "mydomain" {
		t.Fatalf("use 之后生效的应是 mydomain，得到 %q", active)
	}
	if out, err := runCLI(t, "domain", "use", "zh-coding", "--db", dbPath); err != nil {
		t.Fatalf("回滚失败：%v\n%s", err, out)
	}
	// 回滚不能只看“命令不报错”：meta 里的生效域必须真的切回来了
	out, err = runCLI(t, "domain", "ls", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("ls json（回滚后）: %v\n%s", err, out)
	}
	rows = nil
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("回滚后不是合法 JSON：%v\n%s", err, out)
	}
	active = ""
	for _, r := range rows {
		if r.Active {
			active = r.Name
		}
	}
	if active != "zh-coding" {
		t.Fatalf("回滚后生效的应是 zh-coding，得到 %q", active)
	}

	// use 未知包要报错并列出可用包
	_, err = runCLI(t, "domain", "use", "nope", "--db", dbPath)
	if err == nil || !strings.Contains(err.Error(), "可用") {
		t.Fatalf("未知包应列出可用项：%v", err)
	}
}

// TestDomainValidateRejectsBadFile validate 要挡住坏包（而不是等到抽取时静默抽空）。
func TestDomainValidateRejectsBadFile(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	body := `name: bad
apiVersion: 1
extract:
  markers: [{weight: 1, kind: 不存在, words: [x]}]
  kinds: [decision]
`
	if err := os.WriteFile(bad, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := runCLI(t, "domain", "validate", bad)
	if err == nil {
		t.Fatal("坏包应报错")
	}
	if !strings.Contains(err.Error(), "不在 extract.kinds") {
		t.Fatalf("报错应指出 kind 不在 extract.kinds：%v", err)
	}
}

// TestJsonSliceNilEncodesAsEmptyArray jsonSlice 的契约：nil 切片编码出来是 [] 而不是 null。
// （原来的 TestDomainLsJSONEmptyIsArray 拿 `domain ls --json` 锁这条契约，可内置域包永远非空、
// 这条路径永不触发空结果 —— 2026-12-30 审查指出断言是空的，改成直接测再换一条真会返空的出口。）
func TestJsonSliceNilEncodesAsEmptyArray(t *testing.T) {
	var nilSlice []struct{}
	got, err := json.Marshal(jsonSlice(nilSlice))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "[]" {
		t.Fatalf("nil 切片经 jsonSlice 应编码为 []，得到 %s", got)
	}
	// 真会返空的 CLI 出口：不存在的通道 → config weights all --json 必须是 []
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "config", "weights", "all", "--json", "--channel", "不存在的通道", "--db", dbPath)
	if err != nil {
		t.Fatalf("config weights all --json --channel: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("空结果应输出 []，得到 %q", out)
	}
}

// TestDomainShowJSONArraysNotNull 自定义包可省 markers（Validate 只要求 kinds 非空、marker.words 非空），
// `domain show --json` 的 markers 必须是 [] 而不是 null。
func TestDomainShowJSONArraysNotNull(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "domains"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 最小合法包：markers 不写（YAML 里缺省→ nil，不能写 markers: [] 否则 nil 分支根本没走到），kinds 必填
	body := "apiVersion: 1\nname: emptypack\nextract:\n  kinds: [decision]\n"
	if err := os.WriteFile(filepath.Join(home, "domains", "emptypack.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "domain", "show", "emptypack", "--json", "--db", dbPath)
	if err != nil {
		t.Fatalf("domain show --json: %v\n%s", err, out)
	}
	if strings.Contains(out, "null") {
		t.Fatalf("domain show --json 不该出现 null：\n%s", out)
	}
	var p struct {
		Extract struct {
			Markers []map[string]any `json:"markers"`
			Kinds   []string         `json:"kinds"`
		} `json:"extract"`
	}
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatalf("domain show --json 不是合法 JSON：%v\n%s", err, out)
	}
	if p.Extract.Markers == nil {
		t.Fatalf("markers 应为 [] 而不是 null：\n%s", out)
	}
}

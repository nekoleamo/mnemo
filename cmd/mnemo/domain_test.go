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

// TestDomainLsJSONEmptyIsArray 空结果 JSON 契约：`domain ls --json` 的列表必须是 [] 而不是 null。
func TestDomainLsJSONEmptyIsArray(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "domain", "ls", "--json", "--db", dbPath)
	if err != nil {
		t.Fatalf("domain ls --json: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) == "null" || strings.HasPrefix(strings.TrimSpace(out), "null") {
		t.Fatalf("domain ls --json 不能输出 null：\n%s", out)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("domain ls --json 不是合法数组：%v\n%s", err, out)
	}
	if len(rows) == 0 {
		t.Fatal("内置域包至少应有几条")
	}
}

package main

import (
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/adapters/sources"
	"github.com/nekoleamo/mnemo/internal/store"
)

// TestSrcDisableEnable 退役一个源 = 停用（不是删）。doctor 对停用的源只说"已停用"。
func TestSrcDisableEnable(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	out, err := runCLI(t, "src", "ls", "--db", dbPath)
	if err != nil {
		t.Fatalf("src ls: %v\n%s", err, out)
	}
	if !strings.Contains(out, "pi") || !strings.Contains(out, "启用") {
		t.Fatalf("应列出 pi 源与状态：\n%s", out)
	}

	if out, err := runCLI(t, "src", "disable", "pi", "--db", dbPath); err != nil {
		t.Fatalf("src disable: %v\n%s", err, out)
	}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	srcs, err := db.SourceHealthAll()
	if err != nil {
		t.Fatalf("SourceHealthAll: %v", err)
	}
	var enabled bool
	var found bool
	for _, s := range srcs {
		if s.ID == "pi" {
			found, enabled = true, s.Enabled
		}
	}
	if !found || enabled {
		t.Fatalf("pi 应被停用（found=%v enabled=%v）", found, enabled)
	}
	// 数据不能没：会话数还得在（停用不是删源）
	var sessions int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE source_id = 'pi'`).Scan(&sessions); err != nil {
		t.Fatalf("数会话: %v", err)
	}
	if sessions == 0 {
		t.Fatal("停用源不该动历史会话")
	}
	closeDB(t, db)
	// doctor 对停用源只说一句，不算问题（所以必须 exit 0；吞 err 的话崩掉也假通过）
	doc, derr := runCLI(t, "doctor", "--db", dbPath)
	if derr != nil {
		t.Fatalf("停用源不算问题，doctor 应 exit 0（err=%v）：\n%s", derr, doc)
	}
	if !strings.Contains(doc, "源 pi 已停用") {
		t.Fatalf("doctor 应说明已停用（err=%v）：\n%s", derr, doc)
	}

	// 反悔可恢复
	if out, err := runCLI(t, "src", "enable", "pi", "--db", dbPath); err != nil {
		t.Fatalf("src enable: %v\n%s", err, out)
	}
	// 未知源：报错并列出可用的
	if _, err := runCLI(t, "src", "disable", "nope", "--db", dbPath); err == nil {
		t.Fatal("未知源应报错")
	}
}

// TestBuiltinSourceIDsMatchYAML builtinSourceIDs / BuiltinIDs 与 BuiltinYAML 的 case 必须同一批：
// 新增或改名内置源时 --base 的帮助文案/报错不能静默漂移（2027-01-01 债务）。
func TestBuiltinSourceIDsMatchYAML(t *testing.T) {
	ids := builtinSourceIDs
	if len(ids) == 0 {
		t.Fatal("builtinSourceIDs 为空")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("builtinSourceIDs 有重复：%q", id)
		}
		seen[id] = true
		if !isBuiltinSourceID(id) {
			t.Fatalf("builtinSourceIDs 列了 %q 但 BuiltinYAML 没有它", id)
		}
	}
	// 双向比对：sources.BuiltinIDs（由 builtinYAMLs 派生）与 builtinSourceIDs 必须同一批
	got := map[string]bool{}
	for _, id := range sources.BuiltinIDs() {
		got[id] = true
		if !seen[id] {
			t.Fatalf("BuiltinIDs 的 %q 不在 builtinSourceIDs 里", id)
		}
		if _, ok := sources.BuiltinYAML(id); !ok {
			t.Fatalf("BuiltinIDs 的 %q 没有对应 yaml", id)
		}
	}
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("builtinSourceIDs 列了 %q 但 BuiltinIDs 没有它", id)
		}
	}
	// 非内置 id 不算
	if isBuiltinSourceID("nope") {
		t.Fatal("未知 id 不该算内置源")
	}
}

// TestSrcAddBaseHelpListsAllBuiltins --base 的 flag 帮助与 Long 文案必须列全内置源
// （新增内置源时只改 builtinSourceIDs 而忘了文案 = 帮助静默漂移）。
func TestSrcAddBaseHelpListsAllBuiltins(t *testing.T) {
	c := srcAddCmd(new(string))
	f := c.Flags().Lookup("base")
	if f == nil {
		t.Fatal("src add 没有 --base flag")
	}
	for _, id := range builtinSourceIDs {
		if !strings.Contains(f.Usage, id) {
			t.Fatalf("--base 帮助文案缺内置源 %q：%q", id, f.Usage)
		}
		if !strings.Contains(c.Long, id) {
			t.Fatalf("Long 文案缺内置源 %q：%q", id, c.Long)
		}
	}
}

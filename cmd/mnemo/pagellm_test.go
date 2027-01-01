package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// pageLLMFixture 一个至少能聚出 2 簇的库：fixtureDB + 两个不同时间窗的会话
// （聚类按 项目 + 14 天时间窗 + 标题词重叠，同窗同词会并成一簇）。
func pageLLMFixture(t *testing.T) string {
	t.Helper()
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, s := range []struct {
		id, title string
		ts        int64
	}{
		{"01vec0000-aaaa-bbbb-cccc-dddddddddddd", "向量表重建方案", 1789000000000},
		// 20 天后的另一个时间窗：隔离成独立的一簇
		{"01box0000-aaaa-bbbb-cccc-dddddddddddd", "沙箱构建脚本总失败", 1790728000000},
	} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi', 'pi', '/tmp/proj', ?, ?, 3)`, s.id, s.ts, s.title); err != nil {
			t.Fatal(err)
		}
		if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
			VALUES (?, 0, ?, 'user', 'turn', ?, ?, ?)`, s.id, s.ts, s.title, s.title, "h"+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

// enablePageLLM 打开 pro 档 + page-llm 能力（两段式写页的前置）。
func enablePageLLM(t *testing.T, dbPath string) {
	t.Helper()
	t.Setenv("MNEMO_TIER", "pro")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := modelcfg.SetEnabled(db, "page-llm", true); err != nil {
		t.Fatal(err)
	}
}

// TestPageLLMExport 导出：一页一行，payload 里必须带成员会话 id（回写侧靠它校验引用）。
func TestPageLLMExport(t *testing.T) {
	dbPath := pageLLMFixture(t)
	enablePageLLM(t, dbPath)
	exportPath := filepath.Join(t.TempDir(), "pages.jsonl")
	out, err := runCLI(t, "page", "build", "--db", dbPath, "--min-size", "1",
		"--max-pages", "3", "--writer", "llm", "--export", exportPath)
	if err != nil {
		t.Fatalf("page build --export: %v\n%s", err, out)
	}
	rows := readJSONL(t, exportPath)
	if len(rows) == 0 {
		t.Skipf("这个 fixture 聚不出簇（build 输出：%s）", strings.TrimSpace(out))
	}
	for _, r := range rows {
		if r["id"] == nil {
			t.Fatalf("导出缺 id：%v", r)
		}
		payload, _ := r["payload"].(string)
		if !strings.Contains(payload, "只能使用素材里出现的事实") {
			t.Fatalf("payload 没带提示词：%q", payload)
		}
		if !strings.Contains(payload, "[") {
			t.Fatalf("payload 里没有会话 id 引用标记（模型拿什么标来源）：%q", payload)
		}
	}
	// 不给 --export / --import 时要明确拒绝，而不是默默写抽取式
	if _, err := runCLI(t, "page", "build", "--db", dbPath, "--min-size", "1",
		"--max-pages", "1", "--writer", "llm"); err == nil || !strings.Contains(err.Error(), "两段式") {
		t.Fatalf("--writer llm 缺 --export 应报错，得到 %v", err)
	}
}

// TestPageLLMImportAndFallback 回写：守模板的采用，没标来源 / 超长的退回抽取式，
// 人工页与 pinned 页一律不碰。
func TestPageLLMImportAndFallback(t *testing.T) {
	dbPath := pageLLMFixture(t)
	enablePageLLM(t, dbPath)
	exportPath := filepath.Join(t.TempDir(), "pages.jsonl")
	if out, err := runCLI(t, "page", "build", "--db", dbPath, "--min-size", "1",
		"--max-pages", "3", "--writer", "llm", "--export", exportPath); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	rows := readJSONL(t, exportPath)
	if len(rows) < 2 {
		t.Skipf("这个 fixture 只聚出 %d 簇，测不了采用/退回两种路径", len(rows))
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 一页一簇的成员会话（回写校验靠它）
	firstID := int64(rows[0]["id"].(float64))
	secondID := int64(rows[1]["id"].(float64))
	first, err := db.PageByID(firstID)
	if err != nil || first == nil {
		t.Fatalf("取页 %d: %v", firstID, err)
	}
	member := ""
	if len(first.Sessions) > 0 {
		member = shortID(first.Sessions[0])
	}
	if member == "" {
		t.Fatal("聚类页应有成员会话")
	}
	// 再造一页人工页：模型输出指向它也不许改
	manualID, err := db.AddPage(store.Page{
		Project: "/tmp/demo", Question: "人工页", ContentMD: "人写的正文", Source: "manual",
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := db.PageByID(firstID)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	outPath := filepath.Join(t.TempDir(), "pages.out.jsonl")
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	// ① 守模板：有引用 → 采用
	if err := enc.Encode(map[string]any{"id": firstID,
		"out": "## 结论\n- 向量表要重建，同维度不等于同向量空间。[" + member + "]"}); err != nil {
		t.Fatal(err)
	}
	// ② 没标来源 → 退回
	if err := enc.Encode(map[string]any{"id": secondID, "out": "## 结论\n- 一句听起来很确定但没有出处的话。"}); err != nil {
		t.Fatal(err)
	}
	// ③ 人工页 → 不碰
	if err := enc.Encode(map[string]any{"id": manualID, "out": "## 结论\n- 模型不许覆盖人写的页。"}); err != nil {
		t.Fatal(err)
	}
	f.Close()

	out, err := runCLI(t, "page", "build", "--db", dbPath, "--writer", "llm", "--import", outPath)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "1 页采用") || !strings.Contains(out, "2 页退回") {
		t.Fatalf("回写计数不对（应 1 采用 / 2 退回）：\n%s", out)
	}

	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after, err := db.PageByID(firstID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(after.ContentMD, member) || !strings.Contains(after.ContentMD, "离线批处理") {
		t.Fatalf("采用的页应换成模型正文 + 页脚：\n%s", after.ContentMD)
	}
	if after.Revision <= before.Revision {
		t.Fatalf("回写要留 revision 历史（%d → %d）", before.Revision, after.Revision)
	}
	second, err := db.PageByID(secondID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(second.ContentMD, "零模型抽取生成") {
		t.Fatalf("没标来源的页应保留抽取式正文：\n%s", second.ContentMD)
	}
	manual, err := db.PageByID(manualID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(manual.ContentMD, "人写的正文") {
		t.Fatalf("人工页被模型覆盖了：\n%s", manual.ContentMD)
	}
}

// TestPageLLMNeedsPro base 档要拒绝（模型能力不许在零模型档里悄悄发生）。
func TestPageLLMNeedsPro(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	t.Setenv("MNEMO_TIER", "base")
	_, err := runCLI(t, "page", "build", "--db", dbPath, "--writer", "llm", "--export", filepath.Join(t.TempDir(), "x.jsonl"))
	if err == nil || !strings.Contains(err.Error(), "需要模型") {
		t.Fatalf("base 档应被档位拦下，得到 %v", err)
	}
}

func readJSONL(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("坏行 %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

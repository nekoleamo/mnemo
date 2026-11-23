package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// TestValidCardLead 首屏的四道否决（都对应一种真实的模型失败）。
func TestValidCardLead(t *testing.T) {
	long := strings.Repeat("定", 130)
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"正常一句话", "沙箱默认 notify 档，因为 strict 会拦掉构建 [123456]", true},
		{"空", "", false},
		{"两行", "第一句 [123456]\n第二句", false},
		{"超 120 字符", long + " [123456]", false},
		{"只有引用", "[123456]", false},
		{"恰好 120 字符", strings.Repeat("定", 110) + " [123456]", true},
	}
	for _, tc := range cases {
		if got := validCardLead(tc.body); got != tc.want {
			t.Errorf("%s: validCardLead = %v，want %v", tc.name, got, tc.want)
		}
	}
}

// TestCitesCardEvent 引用必须属于**本会话**（跨会话引用是最难查的假记忆）。
func TestCitesCardEvent(t *testing.T) {
	ids := []int64{100, 200}
	cases := []struct {
		body string
		ids  []int64
		want bool
	}{
		{"结论 [100]", ids, true},
		{"结论 [999]", ids, false},
		{"结论 [999][200]", ids, true},
		{"结论没有出处", ids, false},
		{"结论 [100]", nil, false},
	}
	for _, tc := range cases {
		if got := citesCardEvent(tc.body, tc.ids); got != tc.want {
			t.Errorf("%q ids=%v: citesCardEvent = %v，want %v", tc.body, tc.ids, got, tc.want)
		}
	}
}

// TestConclusionPart 卡的 digest 是「结论: … / 文件: … / 命令: …」，只取第一段。
func TestConclusionPart(t *testing.T) {
	cases := map[string]string{
		"结论:改成了 go build / 文件:main.go":                     "改成了 go build",
		"Conclusion: switched to go build / Files:main.go": "switched to go build",
		"没有标签的一段话":                                         "没有标签的一段话",
		"":                                                 "",
	}
	for in, want := range cases {
		if got := conclusionPart(in); got != want {
			t.Errorf("conclusionPart(%q) = %q，want %q", in, got, want)
		}
	}
}

// setupCardRefine 打开 pro 档 + card-refine 开关（两段式本身不发请求，所以不需要 llm_cmd）。
func setupCardRefine(t *testing.T, dbPath string) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "card-refine", true); err != nil {
		t.Fatal(err)
	}
}

// TestCardRefinePipeline 两段式全链路：建卡 → 导出素材 → （外部批处理）→ 回写 → 注入可见 → 回滚。
func TestCardRefinePipeline(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupCardRefine(t, dbPath)

	if out, err := runCLI(t, "card", "build", "--db", dbPath); err != nil {
		t.Fatalf("card build: %v\n%s", err, out)
	}

	dir := t.TempDir()
	exportPath := filepath.Join(dir, "cards.jsonl")
	out, err := runCLI(t, "card", "build", "--db", dbPath, "--writer", "llm",
		"--export", exportPath, "--min-events", "1")
	if err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已导出") {
		t.Fatalf("导出应报条数：\n%s", out)
	}

	// 导出文件：一行一卡，id + payload。素材里必须带**候选句的出处**（否则模型无从引用）。
	rows := readJSONL(t, exportPath)
	if len(rows) == 0 {
		t.Fatal("导出 0 张卡")
	}
	id := int64(rows[0]["id"].(float64))
	payload, _ := rows[0]["payload"].(string)
	if !strings.Contains(payload, "候选结论句") {
		t.Fatalf("素材里没有候选句段落：\n%.400s", payload)
	}

	// 取 fixture 会话的一条真实事件 id 当出处
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var evID int64
	var sid string
	if err := db.R().QueryRow(`SELECT session_id FROM cards WHERE id = ?1`, id).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT id FROM events WHERE session_id = ?1 ORDER BY id DESC LIMIT 1`, sid).Scan(&evID); err != nil {
		t.Fatal(err)
	}
	db.Close()

	resPath := filepath.Join(dir, "cards.out.jsonl")
	writeJSONL(t, resPath, []map[string]any{
		{"id": id, "out": fmt.Sprintf("沙箱构建改成直接 go build，不再走脚本 [%d]", evID)},
		// 同一批里放一条没标出处的：必须被退回，不能污染
		{"id": id + 9999, "out": "这条卡不存在 [1]"},
	})
	out, err = runCLI(t, "card", "build", "--db", dbPath, "--writer", "llm",
		"--import", resPath, "--from", exportPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "1 张采用") {
		t.Fatalf("应 1 张采用：\n%s", out)
	}

	// 回写只动 lead：card show 能看见，且 digest 原样还在
	out, err = runCLI(t, "card", "show", sid, "--db", dbPath)
	if err != nil {
		t.Fatalf("card show: %v\n%s", err, out)
	}
	if !strings.Contains(out, "首屏（模型写") || !strings.Contains(out, "不再走脚本") {
		t.Fatalf("card show 应显示模型写首屏：\n%s", out)
	}
	if !strings.Contains(out, "摘要：") {
		t.Fatalf("digest 不该被抹掉：\n%s", out)
	}

	// 回滚：清空 lead → 注入回到 digest
	if out, err := runCLI(t, "card", "build", "--db", dbPath, "--clear-lead"); err != nil {
		t.Fatalf("--clear-lead: %v\n%s", err, out)
	}
	out, _ = runCLI(t, "card", "show", sid, "--db", dbPath)
	if !strings.Contains(out, "首屏：未写") {
		t.Fatalf("清空后应回到未写：\n%s", out)
	}
}

// TestCardRefineForeignEvent 引用**别的会话**的事件 id：整卡丢弃（不写 lead）。
func TestCardRefineForeignEvent(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupCardRefine(t, dbPath)
	if out, err := runCLI(t, "card", "build", "--db", dbPath); err != nil {
		t.Fatalf("card build: %v\n%s", err, out)
	}

	dir := t.TempDir()
	exportPath := filepath.Join(dir, "cards.jsonl")
	if out, err := runCLI(t, "card", "build", "--db", dbPath, "--writer", "llm",
		"--export", exportPath, "--min-events", "1"); err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	id := int64(readJSONL(t, exportPath)[0]["id"].(float64))

	// 造第二个会话 + 一条事件：它的 id 属于别人
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(store.SessionRow{ID: "other-session", SourceID: "pi", Harness: "pi",
		Project: "/tmp/other", StartedAt: 1789000000000}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "other-session", TurnIdx: 1, TS: 1789000000000, Role: "assistant", Kind: "turn",
			Text: "别的会话里的一句结论"},
	}); err != nil {
		t.Fatal(err)
	}
	var foreignID int64
	if err := db.R().QueryRow(`SELECT id FROM events WHERE session_id = 'other-session' LIMIT 1`).Scan(&foreignID); err != nil {
		t.Fatal(err)
	}
	db.Close()

	resPath := filepath.Join(dir, "cards.out.jsonl")
	writeJSONL(t, resPath, []map[string]any{
		{"id": id, "out": fmt.Sprintf("借别人的结论 [%d]", foreignID)},
	})
	out, err := runCLI(t, "card", "build", "--db", dbPath, "--writer", "llm",
		"--import", resPath, "--from", exportPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "0 张采用") {
		t.Fatalf("跨会话引用必须被拒：\n%s", out)
	}
}

// --- 测试用的小工具（JSONL 写入；readJSONL 在 pagellm_test.go）---

func writeJSONL(t *testing.T, path string, rows []map[string]any) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	enc := json.NewEncoder(bw)
	for _, r := range rows {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
}

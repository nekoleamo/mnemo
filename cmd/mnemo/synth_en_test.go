package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestSynthExportEn 英文关键词通道要有**产品路径**（不是让 scripts/gen-en-set.py 兼职造索引）。
//
// 守的是一次真实缺口（§63）：doc2query-en 建好之后没有任何保鲜路径 —— maintain 里 0 处相关
// 逻辑、产品命令也不存在，只能靠一个"造评测集"的脚本顺手导。结果是新会话永远拿不到英文
// 关键词，doctor 报的覆盖只降不升（322/384），base 档英文复述只能靠字面匹配。
func TestSynthExportEn(t *testing.T) {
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
	// 语言判定只看 cards.text（与 EnglishCoverage / doctor 同一口径），所以先给一张英文卡
	if _, err := db.W().Exec(`INSERT INTO cards(session_id, project, title, digest, keywords, text, text_bigram, events_n, last_event, ts, built_at)
		VALUES (?1,'/tmp/proj','sandbox run','','','fix flaky sandbox build with the runner script','',1,1,1,1)`, sid); err != nil {
		t.Fatalf("写卡: %v", err)
	}

	if n, err := db.EnSynthBacklog(); err != nil || n != 1 {
		t.Fatalf("英文会话应在待补队列: backlog=%d err=%v", n, err)
	}
	// 中文队列不受影响（两条通道互不吃对方的候选）
	if n, err := db.Doc2QueryBacklog(); err != nil || n != 1 {
		t.Fatalf("中文 doc2query 队列应各自独立: backlog=%d err=%v", n, err)
	}

	dir := t.TempDir()
	inPath := filepath.Join(dir, "en-in.jsonl")
	promptPath := filepath.Join(dir, "en-prompt.txt")
	out, err := runCLI(t, "synth", "export", "--db", dbPath, "--lang", "en",
		"--out", inPath, "--prompt-out", promptPath)
	if err != nil {
		t.Fatalf("export --lang en: %v\n%s", err, out)
	}
	for _, want := range []string{"导出 1 个会话画像", "关键词式提示词", promptPath, "your-provider/model", "doc2query-en"} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺 %q（下一步命令必须直接把两遍命令都写清）：\n%s", want, out)
		}
	}
	items, err := readSynthItems(inPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].SessionID != sid {
		t.Fatalf("应导出 1 个英文会话，实际 %+v", items)
	}
	// 画像字段必须是英文：中文画像会让免费档模型把关键词写成中文（§63.4 实测 26 行里 9 行）
	if !strings.Contains(items[0].Payload, "Title:") || strings.Contains(items[0].Payload, "标题：") {
		t.Fatalf("英文画像应使用英文字段名：\n%s", items[0].Payload)
	}
	raw, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("没写提示词文件：%v", err)
	}
	if !strings.Contains(string(raw), "English search phrases") {
		t.Fatalf("提示词应是关键词式而不是提问式：\n%s", raw)
	}
	if strings.Contains(string(raw), "question") {
		t.Fatalf("索引侧不该用提问式提示词（会和评测集同源，数字变假）：\n%s", raw)
	}

	// 导入到 doc2query-en 之后才算覆盖（口径 = EnSynthCandidates 的 NOT EXISTS）
	if _, err := db.W().Exec(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, model, created_at)
		VALUES (?1,'sandbox build runner','sandbox build runner','','doc2query-en','en-kw-prompt',1)`, sid); err != nil {
		t.Fatalf("写英文关键词: %v", err)
	}
	if n, err := db.EnSynthBacklog(); err != nil || n != 0 {
		t.Fatalf("已有 doc2query-en 的会话不该再排队: backlog=%d err=%v", n, err)
	}
	// 反过来：英文关键词也不能把会话从中文队列里踢掉（那是两遍不同语言的"预写说法"）
	if n, err := db.Doc2QueryBacklog(); err != nil || n != 1 {
		t.Fatalf("中文队列不该被英文通道清空: backlog=%d err=%v", n, err)
	}

	if _, err := runCLI(t, "synth", "export", "--db", dbPath, "--lang", "xx"); err == nil {
		t.Fatal("未知语言应报错，而不是静默按中文导出")
	}
}

// TestSynthImportEnDropsChinese 英文关键词通道只收英文行。
//
// 为什么必须有这道门：免费档模型经常无视英文提示词（实测默认那条 Qwen3.5-Flash 12/12
// 全写回中文），而中文短语在 doc2query-en 里永远匹配不上英文查询 —— 收进去既不提召回，
// 又把 EnSynthBacklog 刷成 0，doctor 从此报"已覆盖"。覆盖率骗人比缺口更贵。
func TestSynthImportEnDropsChinese(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatalf("取会话: %v", err)
	}
	db.Close()

	dir := t.TempDir()
	inPath := filepath.Join(dir, "en-in.jsonl")
	outPath := filepath.Join(dir, "en-out.jsonl")
	if err := os.WriteFile(inPath, []byte(`{"session_id":"`+sid+`","payload":"Title: x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 模型典型产出：一半英文一半中文
	body := `{"i":0,"ok":true,"out":"sandbox runner build\nflaky build fix\n沙箱里跑构建脚本\nmnemo 剩余项推进方案","model":"en-kw-prompt"}` + "\n"
	if err := os.WriteFile(outPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "synth", "import", "--db", dbPath, "--in", inPath, "--outs", outPath,
		"--model", "en-kw-prompt", "--source", "doc2query-en")
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "跳过非英文 2") {
		t.Fatalf("两行中文应被丢掉：\n%s", out)
	}
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var n int
	if err := db2.R().QueryRow(`SELECT COUNT(*) FROM session_queries WHERE source='doc2query-en'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("doc2query-en 应只留下 2 行英文，实际 %d", n)
	}
}

// TestSynthImportEnCapsPerSession 每会话最多 enKeywordsPerSession 条英文关键词。
//
// 守的是 §65.3 的负结果：同一批会话、同一份模型产出，每会话 6 条会让 base 档英文召回
// 腰斩（en-holdout 25→13），每会话 2 条则与只覆盖 118 个会话的原状持平。
// 所以上限在 import 侧硬截 —— 换模型、换提示词都绕不过这道闸。
func TestSynthImportEnCapsPerSession(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatalf("取会话: %v", err)
	}
	db.Close()

	dir := t.TempDir()
	inPath := filepath.Join(dir, "en-in.jsonl")
	outPath := filepath.Join(dir, "en-out.jsonl")
	if err := os.WriteFile(inPath, []byte(`{"session_id":"`+sid+`","payload":"Title: x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `{"i":0,"ok":true,"out":"sandbox runner build\nflaky build fix\nwindows notify pipe\nrank gate deep","model":"m"}` + "\n"
	if err := os.WriteFile(outPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "synth", "import", "--db", dbPath, "--in", inPath, "--outs", outPath,
		"--model", "m", "--source", "doc2query-en")
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "超过每会话上限 2") {
		t.Fatalf("后两条应被上限截掉：\n%s", out)
	}
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var n int
	if err := db2.R().QueryRow(`SELECT COUNT(*) FROM session_queries WHERE source='doc2query-en'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != enKeywordsPerSession {
		t.Fatalf("每会话应只留 %d 条，实际 %d", enKeywordsPerSession, n)
	}
	// 再导一次也该 0 新增（已经满了）
	out, err = runCLI(t, "synth", "import", "--db", dbPath, "--in", inPath, "--outs", outPath,
		"--model", "m", "--source", "doc2query-en")
	if err != nil {
		t.Fatalf("import 2: %v\n%s", err, out)
	}
	if !strings.Contains(out, "导入合成问 0 条") {
		t.Fatalf("已满时不该再进：\n%s", out)
	}
}

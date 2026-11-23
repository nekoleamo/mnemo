package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 敌意输入回归：两段式回写路径是"外部批处理/模型 → 库"的唯一入口，
// 它必须对任何坏行都**只丢不崩**（常驻/批处理里 panic 比丢一条严重得多）。
//
// 这些用例大多来自 2026-11-29 的手工对抗测试，落成测试后不再靠人记得。

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// jsonLine 组装一行 {"id"/"i","out":<字符串>}：手写转义太容易拼出坏 JSON，
// 而"坏 JSON"和"坏内容"是两件事，混在一起会让人误判被测行为。
func jsonLine(t *testing.T, id string, i *int, out string) string {
	t.Helper()
	m := map[string]any{"out": out}
	if id != "" {
		m["id"] = id
	}
	if i != nil {
		m["i"] = *i
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestFactImportHostileInputs 事实层回写的坏行：丢、不崩、不写脏数据。
func TestFactImportHostileInputs(t *testing.T) {
	dbPath, sid, evID, exportPath := factOpsSetup(t)
	dir := t.TempDir()
	resPath := filepath.Join(dir, "bad.jsonl")
	longClaim := strings.Repeat("很长的结论", 900) // 5400 字，远超 100 字上限
	writeLines(t, resPath,
		`not json at all`,
		`{"id":"`+sid+`","out":"not json either"}`,
		`{"id":"`+sid+`","out":"{\"ops\":null}"}`,
		`{"id":"`+sid+`","out":"{\"facts\":null}"}`,
		`{"id":"`+sid+`","out":"{\"ops\":[{\"op\":\"upsert\",\"subject\":\"x\",\"claim\":\"y\",\"event\":`+fmt.Sprint(evID)+`}]}"}`,
		`{"id":"`+sid+`","out":"{\"ops\":[{\"op\":\"update\",\"claim\":\"没有 target\",\"event\":`+fmt.Sprint(evID)+`}]}"}`,
		`{"id":"`+sid+`","out":"{\"ops\":[{\"op\":\"delete\",\"target_id\":999999,\"event\":`+fmt.Sprint(evID)+`}]}"}`,
		`{"id":"`+sid+`","out":"{\"ops\":[{\"op\":\"add\",\"subject\":\"超长\",\"claim\":\"`+longClaim+`\",\"event\":`+fmt.Sprint(evID)+`}]}"}`,
		`{"id":"`+sid+`","out":"{\"ops\":[{\"op\":\"add\",\"subject\":\"大小写\",\"claim\":\"ADD 大写也算 add\",\"event\":`+fmt.Sprint(evID)+`}]}"}`,
		`{"id":"","i":999,"out":"{\"ops\":[]}"}`,
	)
	out, err := runCLI(t, "fact", "build", "--db", dbPath, "--import", resPath, "--from", exportPath)
	if err != nil {
		t.Fatalf("坏行不该让整批失败：%v\n%s", err, out)
	}
	// 只该落库那条大写 op 的（其余：非 JSON / 拼错 op / 缺 target / 目标不存在 / 超长 / 越界 i）
	if !strings.Contains(out, "新增 1 条") {
		t.Fatalf("只该新增 1 条：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	facts, err := db.ListFacts("", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].Claim != "ADD 大写也算 add" {
		t.Fatalf("落到库里的应是那条合法事实：%+v", facts)
	}
}

// TestFactImportCapsOps 一个会话最多写 3 条（模型一次吐 20 条不该全进库）。
func TestFactImportCapsOps(t *testing.T) {
	dbPath, sid, evID, exportPath := factOpsSetup(t)
	dir := t.TempDir()
	resPath := filepath.Join(dir, "many.jsonl")
	var ops []map[string]any
	for i := 0; i < 20; i++ {
		ops = append(ops, map[string]any{"op": "add", "subject": fmt.Sprintf("主题%02d", i),
			"claim": fmt.Sprintf("结论 %02d", i), "event": evID})
	}
	outJSON, err := json.Marshal(map[string]any{"ops": ops})
	if err != nil {
		t.Fatal(err)
	}
	writeLines(t, resPath, jsonLine(t, sid, nil, string(outJSON)))
	out, err := runCLI(t, "fact", "build", "--db", dbPath, "--import", resPath, "--from", exportPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "新增 3 条") {
		t.Fatalf("每会话上限 3 条：\n%s", out)
	}
}

// TestDigestImportHostileInputs 周报回写的坏行：没有合法引用/超长/重复一律丢。
func TestDigestImportHostileInputs(t *testing.T) {
	dbPath, noteID, factID := digestFixture(t)
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "d.jsonl")
	if out, err := runCLI(t, "digest", "--since", "7d", "--export", exportPath, "--db", dbPath); err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	resPath := filepath.Join(dir, "d.out.jsonl")
	digJSON, err := json.Marshal(map[string]any{"digest": []map[string]any{
		{"text": "引用假 id", "refs": []string{"note:99999"}},
		{"text": "没有 refs", "refs": []string{}},
		{"text": strings.Repeat("超长", 80), "refs": []string{fmt.Sprintf("note:%d", noteID)}},
		{"text": "合法的一条", "refs": []string{fmt.Sprintf("note:%d", noteID), fmt.Sprintf("fact:%d", factID)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeLines(t, resPath, jsonLine(t, "digest", nil, string(digJSON)))
	out, err := runCLI(t, "digest", "--import", resPath, "--from", exportPath, "--db", dbPath)
	if err != nil {
		t.Fatalf("坏行不该让整批失败：%v\n%s", err, out)
	}
	if !strings.Contains(out, "落库 1 条") || !strings.Contains(out, "丢弃 3 条") {
		t.Fatalf("只该落库 1 条：\n%s", out)
	}
	// 结果文件不是 JSON → 明确报错而不是 panic
	badPath := filepath.Join(dir, "bad.out.jsonl")
	writeLines(t, badPath, `{"id":"digest","out":"完全不是 JSON"}`)
	if _, err := runCLI(t, "digest", "--import", badPath, "--from", exportPath, "--db", dbPath); err == nil {
		t.Fatal("坏结构应报错")
	}
}

// TestNoteJudgeHostileInputs 判定回写的坏行：越界序号/非布尔/清单外的 id 一律丢。
func TestNoteJudgeHostileInputs(t *testing.T) {
	dbPath, src, opp, _ := judgeFixture(t)
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "p.jsonl")
	if out, err := runCLI(t, "note", "links", "--judge", "--export", exportPath, "--db", dbPath, "--limit", "10"); err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	resPath := filepath.Join(dir, "p.out.jsonl")
	idx := 999
	pairID := fmt.Sprintf("%d-%d", src, opp)
	writeLines(t, resPath,
		jsonLine(t, "", &idx, `{"contradicts":true}`),
		jsonLine(t, "0-0", nil, `{"contradicts":true}`),
		jsonLine(t, pairID, nil, `{"contradicts":"maybe"}`),
		jsonLine(t, pairID, nil, "yes"),
	)
	out, err := runCLI(t, "note", "links", "--judge", "--import", resPath, "--from", exportPath, "--db", dbPath)
	if err != nil {
		t.Fatalf("坏行不该让整批失败：%v\n%s", err, out)
	}
	if !strings.Contains(out, "相反 1 对") || !strings.Contains(out, "丢弃 3 条") {
		t.Fatalf("只该认那条 yes：\n%s", out)
	}
}

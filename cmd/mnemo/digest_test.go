package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// digestFixture 造几条本周的结论（笔记 + 事实），打开 digest 能力。
func digestFixture(t *testing.T) (dbPath string, noteID, factID int64) {
	t.Helper()
	dbPath, _ = fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "digest", true); err != nil {
		t.Fatal(err)
	}
	noteID, err = db.AddNote(store.Note{Project: "p", Kind: "decision", State: "accepted",
		Text: "构建工具从 webpack 改到 vite"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := db.UpsertFacts([]store.Fact{{Project: "p", Subject: "沙箱执行",
		Claim: "目标代码走 sandbox-run.sh"}}); err != nil {
		t.Fatal(err)
	}
	facts, err := db.ListFacts("p", "", 10)
	if err != nil || len(facts) == 0 {
		t.Fatalf("前置事实没写进去：%v", err)
	}
	return dbPath, noteID, facts[0].ID
}

// TestDigestTwoPhase 两段式：导出素材 → 回写归纳（无引用/假引用/重复一律丢）。
func TestDigestTwoPhase(t *testing.T) {
	dbPath, noteID, factID := digestFixture(t)
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "digest.jsonl")
	out, err := runCLI(t, "digest", "--since", "7d", "--export", exportPath, "--db", dbPath)
	if err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	rows := readJSONL(t, exportPath)
	if len(rows) != 1 {
		t.Fatalf("周报只该导出一条素材：%+v", rows)
	}
	payload, _ := rows[0]["payload"].(string)
	for _, want := range []string{fmt.Sprintf("note:%d", noteID), fmt.Sprintf("fact:%d", factID), `"digest"`} {
		if !strings.Contains(payload, want) {
			t.Fatalf("素材里应有 %s：\n%.600s", want, payload)
		}
	}

	resPath := filepath.Join(dir, "digest.out.jsonl")
	writeJSONL(t, resPath, []map[string]any{{"id": "digest", "out": fmt.Sprintf(`{"digest":[
		{"text":"构建工具改成 vite","refs":["note:%d"]},
		{"text":"没有引用的归纳不该入库","refs":[]},
		{"text":"引用不存在的 id 也不该入库","refs":["note:99999"]},
		{"text":"这一周定下来的事","refs":["fact:%d","note:%d"]}
	]}`, noteID, factID, noteID)}})
	out, err = runCLI(t, "digest", "--import", resPath, "--from", exportPath, "--db", dbPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "落库 2 条") || !strings.Contains(out, "丢弃 2 条") {
		t.Fatalf("回写统计不对：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	notes, err := db.ListNotes("", "fact", "pending", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Fatalf("应有 2 条 pending 的 fact 笔记：%+v", notes)
	}
	for _, n := range notes {
		if !strings.Contains(n.Tags, fmt.Sprintf(`"fact:%d"`, factID)) &&
			!strings.Contains(n.Tags, fmt.Sprintf(`"note:%d"`, noteID)) {
			t.Fatalf("落库的归纳要带引用：%+v", n)
		}
	}
	if last, err := db.DigestLastAt(); err != nil || last == 0 {
		t.Fatalf("归纳完要记 digest_last_at：%d err=%v", last, err)
	}
	// 重跑同一窗口：文本完全重复的被丢（幂等）
	res2 := filepath.Join(dir, "digest2.out.jsonl")
	writeJSONL(t, res2, []map[string]any{{"id": "digest", "out": fmt.Sprintf(`{"digest":[
		{"text":"构建工具改成 vite","refs":["note:%d"]}]}`, noteID)}})
	out, err = runCLI(t, "digest", "--import", res2, "--from", exportPath, "--db", dbPath)
	if err != nil {
		t.Fatalf("二次 --import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "落库 0 条") || !strings.Contains(out, "丢弃 1 条") {
		t.Fatalf("重复归纳应被丢掉：\n%s", out)
	}
	// 刚写过 ≤7 天 → llm status 不该再把它当待处理
	// （pending 口径：不满 7 天返回 0）
	if n, why := llmPending(db, "digest"); n != 0 || !strings.Contains(why, "7 天") {
		t.Fatalf("刚跑过周报不该再有待处理：n=%d why=%s", n, why)
	}
}

// TestDigestBaseTierRefused base 档不给跑（模型路径的红线）。
func TestDigestBaseTierRefused(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "digest", "--dry", "--db", dbPath)
	if err == nil {
		t.Fatalf("base 档应拒绝：\n%s", out)
	}
	if !strings.Contains(err.Error(), "需要模型") {
		t.Fatalf("报错应说明要 pro 档：%v", err)
	}
}

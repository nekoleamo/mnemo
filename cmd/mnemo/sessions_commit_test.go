package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestSessionsOriginAndReview 提交抽取 → origin → review 的整条链（含 sha 前缀反查）。
func TestSessionsOriginAndReview(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: sid, TurnIdx: 90, TS: 1890000000000, Role: "user", Kind: "turn", Text: "把代理端口改回 10808"},
		{SessionID: sid, TurnIdx: 91, TS: 1890000001000, Role: "tool", Kind: "tool_result",
			Text: "[main 8583195] fix(overlay): Mac 代理端口回 10808\n 2 files changed"},
	}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "sessions", "origin", "--db", dbPath, "--rebuild")
	if err != nil {
		t.Fatalf("origin --rebuild: %v\n%s", err, out)
	}
	if !strings.Contains(out, "重扫提交") {
		t.Fatalf("应报重扫条数：%s", out)
	}

	out, err = runCLI(t, "sessions", "origin", "8583195", "--db", dbPath, "--format", "json")
	if err != nil {
		t.Fatalf("origin: %v\n%s", err, out)
	}
	var p struct {
		Commits []store.CommitRow `json:"commits"`
		Prompt  string            `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &p); err != nil {
		t.Fatalf("origin 输出不是合法 JSON：%v\n%s", err, out)
	}
	if len(p.Commits) != 1 || p.Commits[0].SHA != "8583195" {
		t.Fatalf("按 sha 反查失败：%+v", p.Commits)
	}
	if !strings.Contains(p.Prompt, "代理端口") {
		t.Fatalf("应带出产生它的那条提问：%q", p.Prompt)
	}

	out, err = runCLI(t, "sessions", "origin", "deadbee", "--db", dbPath)
	if err != nil {
		t.Fatalf("origin(不存在): %v\n%s", err, out)
	}
	if !strings.Contains(out, "没有记录") {
		t.Fatalf("不存在的 sha 应明说没有记录：\n%s", out)
	}

	out, err = runCLI(t, "sessions", "review", "8583195", "--db", dbPath)
	if err != nil {
		t.Fatalf("review: %v\n%s", err, out)
	}
	if !strings.Contains(out, "这个提交是谁做的") || !strings.Contains(out, shortID(sid)) {
		t.Fatalf("review 该给出提交与来源会话：\n%s", out)
	}

	// 文件形态：库里有 path 事件时列出会话（fixture 里的 path 是 clean_cache.go 之类）
	out, err = runCLI(t, "sessions", "review", "nothing-here.go", "--db", dbPath)
	if err != nil {
		t.Fatalf("review(文件): %v\n%s", err, out)
	}
	if !strings.Contains(out, "没有会话碰过它") {
		t.Fatalf("不存在的文件应明说：\n%s", out)
	}
}

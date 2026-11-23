package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSessionsWorkCommands JSON 输出能跑通（守命令接线与字段名）。
func TestSessionsWorkCommands(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	for _, args := range [][]string{
		{"sessions", "friction", "--db", dbPath, "--format", "json"},
		{"sessions", "handoff", "--db", dbPath, "--format", "json"},
		{"sessions", "tests", "--db", dbPath, "--format", "json"},
	} {
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		if !json.Valid([]byte(strings.TrimSpace(out))) {
			t.Fatalf("%v 输出不是合法 JSON：%s", args, out)
		}
	}
	// 主题类是两段式（召回 → 结构化），没命中也要正常退场
	out, err := runCLI(t, "sessions", "files", "沙箱构建", "--db", dbPath, "--format", "json")
	if err != nil {
		t.Fatalf("files: %v\n%s", err, out)
	}
	if !json.Valid([]byte(strings.TrimSpace(out))) {
		t.Fatalf("files 输出不是合法 JSON：%s", out)
	}
}

// TestSessionsStatsJSON stats 的接线与字段名（json 里要有 sessions/projects/weeks）。
func TestSessionsStatsJSON(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "sessions", "stats", "--db", dbPath, "--format", "json")
	if err != nil {
		t.Fatalf("stats: %v\n%s", err, out)
	}
	var st struct {
		Sessions int `json:"sessions"`
		Projects []struct {
			Project string `json:"project"`
		} `json:"projects"`
		Weeks []struct {
			Week string `json:"week"`
		} `json:"weeks"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		t.Fatalf("stats 输出不是合法 JSON：%v\n%s", err, out)
	}
	if st.Sessions == 0 || len(st.Projects) == 0 || len(st.Weeks) == 0 {
		t.Fatalf("stats 字段缺失：%+v", st)
	}
}

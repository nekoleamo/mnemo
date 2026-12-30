package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestResolveSessionAmbiguousPrefix 前缀撞车必须报错，不能静默挑一个。
//
// wf 的会话 id 是同一前缀下连续分配的（父 01a00000-cd6a / 子 01a00000-709a），
// 8 位短 id 会同时命中两个 —— 以前按 started_at 取最新，于是 `sessions show <父>` 有可能
// 打开子会话，而看的人不会发现（两个 id 的短形式长得一样）。
func TestResolveSessionAmbiguousPrefix(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp/pi"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []store.SessionRow{
		{ID: "01a00000-aaaa-7000-8000-000000000001", SourceID: "pi", Harness: "pi", Project: "/p", StartedAt: 1},
		{ID: "01a00000-bbbb-7000-8000-000000000002", SourceID: "pi", Harness: "pi", Project: "/p", StartedAt: 2},
	} {
		if err := db.UpsertSession(s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := resolveSession(db, "01a00000"); err == nil ||
		!strings.Contains(err.Error(), "命中 2 个") {
		t.Fatalf("撞车前缀应报错并列出候选，拿到 err=%v", err)
	}
	if id, err := resolveSession(db, "01a00000-bbbb"); err != nil || id != "01a00000-bbbb-7000-8000-000000000002" {
		t.Fatalf("唯一前缀应正常解析：%q %v", id, err)
	}
	if id, err := resolveSession(db, "01a00000-aaaa-7000-8000-000000000001"); err != nil || !strings.HasPrefix(id, "01a00000-aaaa") {
		t.Fatalf("全长 id 应精确命中：%q %v", id, err)
	}
}

// TestSessionsJSONEmptyIsArray 空结果的 JSON 契约：ls 的列表、show 的 events/children/files
// 必须是 [] 而不是 null（空库 `mnemo sessions ls --json` 曾直接打印 null，脚本按数组解析会失败）。
func TestSessionsJSONEmptyIsArray(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mnemo.db")
	out, err := runCLI(t, "sessions", "ls", "--json", "--db", dbPath)
	if err != nil {
		t.Fatalf("sessions ls --json 空库应正常：%v\n%s", err, out)
	}
	if got := strings.TrimSpace(out); got != "[]" {
		t.Fatalf("空库 sessions ls --json 应输出 []，得到 %q", got)
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp/pi"}); err != nil {
		t.Fatal(err)
	}
	sid := "01a00000-cccc-7000-8000-000000000003"
	if err := db.UpsertSession(store.SessionRow{ID: sid, SourceID: "pi", Harness: "pi", Project: "/p", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "sessions", "show", sid, "--json", "--db", dbPath)
	if err != nil {
		t.Fatalf("sessions show --json 无事件会话应正常：%v\n%s", err, out)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("sessions show --json 输出不是合法 JSON：%v\n%s", err, out)
	}
	for _, k := range []string{"events", "children", "files"} {
		if got := strings.TrimSpace(string(payload[k])); got != "[]" {
			t.Fatalf("sessions show --json 的 %s 空结果应是 []，得到 %q\n%s", k, got, out)
		}
	}
}

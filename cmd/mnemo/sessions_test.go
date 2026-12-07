package main

import (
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

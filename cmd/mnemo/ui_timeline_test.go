package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestUITimelinePage 时间线页与 /api/timeline 吃同一份数据；坏参数 400。
func TestUITimelinePage(t *testing.T) {
	s := newTestUI(t)
	// 造一条"今天"的笔记，保证页面上有东西
	db, err := store.Open(s.dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := db.AddNote(store.Note{Project: "demo", Scope: "local", Kind: "decision",
		State: "accepted", Text: "构建必须走沙箱工具", Tags: `[]`}); err != nil {
		t.Fatalf("AddNote: %v", err)
	}
	db.Close()

	h := s.routes()
	rec := doUI(t, h, "GET", "/timeline?since=7d", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("/timeline 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "时间线") || !strings.Contains(body, "构建必须走沙箱工具") {
		t.Fatalf("页面缺内容：\n%.400s", body)
	}
	if !strings.Contains(body, "笔记 1 · 会话 0 · 页 0") {
		t.Fatalf("每个日标题下要给出各类条数：\n%.400s", body)
	}

	// /api 与页面同源
	rec = doUI(t, h, "GET", "/api/timeline?since=7d", uiTestHost)
	var vm uiTimeline
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/timeline 不是 JSON: %v\n%s", err, rec.Body.String())
	}
	if vm.Total == 0 || len(vm.Days) == 0 {
		t.Fatalf("api 没数据：%+v", vm)
	}
	if vm.Days[0].Day != time.Now().Format("2006-01-02") {
		t.Fatalf("最新的一天应是今天，实际 %q", vm.Days[0].Day)
	}

	// 坏区间 400（不静默给全量）
	if rec := doUI(t, h, "GET", "/timeline?since=2026-11-24&until=2026-11-20", uiTestHost); rec.Code != http.StatusBadRequest {
		t.Fatalf("区间反了应 400，实际 %d", rec.Code)
	}
	if rec := doUI(t, h, "GET", "/timeline?since=7天", uiTestHost); rec.Code != http.StatusBadRequest {
		t.Fatalf("看不懂的区间应 400，实际 %d", rec.Code)
	}
}

// TestUITimelinePerClamp per 越界要夹逼而不是 500。
func TestUITimelinePerClamp(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	for _, q := range []string{"per=0", "per=9999", "per=-3"} {
		if rec := doUI(t, h, "GET", "/timeline?since=7d&"+q, uiTestHost); rec.Code != 200 {
			t.Fatalf("%s 应 200（夹逼），实际 %d", q, rec.Code)
		}
	}
}

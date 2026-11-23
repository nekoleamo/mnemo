package main

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// seedNotes 往库里写 n 条 provisional 笔记，返回 id。
func seedNotes(t *testing.T, dbPath string, n int) []int64 {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	var ids []int64
	for i := 0; i < n; i++ {
		id, err := db.AddNote(store.Note{
			Project: "demo", Scope: "local", Kind: "decision", State: "provisional",
			Text: "构建必须走沙箱工具，别直跑宿主", Tags: `["proposed","auto"]`,
		})
		if err != nil {
			t.Fatalf("AddNote: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// noteStates 读回若干笔记的 state。
func noteStates(t *testing.T, dbPath string, ids []int64) map[int64]string {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	m, err := db.NotesByIDs(ids)
	if err != nil {
		t.Fatalf("NotesByIDs: %v", err)
	}
	out := map[int64]string{}
	for id, n := range m {
		out[id] = n.State
	}
	return out
}

// TestUINotesBatchFlow 批量接受：确认页列出正文 → POST 带 CSRF → 全部 accepted。
//
// 为什么钉：批量是"两步"的最后一道防线 —— 少了确认页就变成"点一下动 20 条"，
// 少了 CSRF 就变成任意网页能改库（见 ui.go 顶部注释）。
func TestUINotesBatchFlow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MNEMO_HOME", dir)
	s := newTestUI(t)
	dbPath := s.dbPath
	ids := seedNotes(t, dbPath, 3)
	h := s.routes()

	// 第一步：确认页必须把这几条的正文列出来
	q := url.Values{"action": {"accept"}}
	for _, id := range ids {
		q.Add("ids", strconv.FormatInt(id, 10))
	}
	rec := doUI(t, h, "GET", "/notes/batch/confirm?"+q.Encode(), uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("确认页应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "接受这 3 条笔记") || !strings.Contains(body, "构建必须走沙箱工具") {
		t.Fatalf("确认页没列出正文：\n%.400s", body)
	}

	// 第二步：不带 CSRF 一律拒
	if r := uiPost(t, h, "/notes/batch/accept", "", url.Values{"ids": {strconv.FormatInt(ids[0], 10)}}, nil); r.Code == http.StatusSeeOther {
		t.Fatal("没有 CSRF 竟然写成功了")
	}
	// 带 CSRF：全部 accepted
	form := url.Values{"ids": {strconv.FormatInt(ids[0], 10), strconv.FormatInt(ids[1], 10), strconv.FormatInt(ids[2], 10)}}
	rec = uiPost(t, h, "/notes/batch/accept", s.token, form, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	for id, st := range noteStates(t, dbPath, ids) {
		if st != "accepted" {
			t.Fatalf("笔记 %d 状态 %q（应 accepted）", id, st)
		}
	}
}

// TestUINotesBatchGuards 空选择与超上限都要拒绝（400），不是静默成功。
func TestUINotesBatchGuards(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MNEMO_HOME", dir)
	s := newTestUI(t)
	h := s.routes()

	if rec := doUI(t, h, "GET", "/notes/batch/confirm?action=accept", uiTestHost); rec.Code != 400 {
		t.Fatalf("空选择应 400，实际 %d", rec.Code)
	}
	q := url.Values{"action": {"reject"}}
	for i := 1; i <= uiNotesBatchMax+1; i++ {
		q.Add("ids", strconv.FormatInt(int64(i), 10))
	}
	if rec := doUI(t, h, "GET", "/notes/batch/confirm?"+q.Encode(), uiTestHost); rec.Code != 400 {
		t.Fatalf("超过上限应 400，实际 %d", rec.Code)
	}
	if rec := doUI(t, h, "GET", "/notes/batch/confirm?action=delete&ids=1", uiTestHost); rec.Code != 400 {
		t.Fatalf("action 不对应 400，实际 %d", rec.Code)
	}
}

// TestUINotesProvisionalActionable 列表页对 provisional 也要给接受/拒绝入口 ——
// 积压的正是这一类（机器定档、权重减半），只给 pending 入口等于没人能清。
func TestUINotesProvisionalActionable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MNEMO_HOME", dir)
	s := newTestUI(t)
	seedNotes(t, s.dbPath, 1)
	body := doUI(t, s.routes(), "GET", "/notes?state=provisional", uiTestHost).Body.String()
	if !strings.Contains(body, "/confirm?action=accept") {
		t.Fatalf("provisional 行没有接受入口：\n%.500s", body)
	}
	if !strings.Contains(body, `form="batch"`) {
		t.Fatal("列表没有批量勾选框")
	}
}

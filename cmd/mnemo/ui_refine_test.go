package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// refineFixture 造一个能跑笔记改写的界面实例：pro 档 + note-refine 开启 + 两条待改写笔记。
func refineFixture(t *testing.T) (*uiServer, []int64) {
	t.Helper()
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "note-refine", true); err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, 2)
	for _, n := range []struct{ state, text string }{
		{"provisional", "那条命令是 `go test ./...`，跑完才好"},
		{"provisional", "先用 tar 归档再删文档"},
	} {
		id, err := db.AddNote(store.Note{Project: "demo", Kind: "fact", State: n.state, Text: n.text})
		if err != nil {
			t.Fatalf("AddNote: %v", err)
		}
		ids = append(ids, id)
	}
	db.Close()

	rdb, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rdb.Close() })
	s, err := newUIServer(rdb)
	if err != nil {
		t.Fatalf("newUIServer: %v", err)
	}
	return s, ids
}

// TestUINotesRefineExport 导出是**下载**：JSONL 里每行 id + payload 提示词，且不写库。
func TestUINotesRefineExport(t *testing.T) {
	s, ids := refineFixture(t)
	h := s.routes()
	rec := doUI(t, h, "GET", "/notes/refine/export?state=provisional&limit=10", "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("导出应 200，得到 %d：%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/jsonl") {
		t.Fatalf("Content-Type 应说明是 JSONL，得到 %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, ".jsonl") {
		t.Fatalf("应作为附件下载，得到 %q", cd)
	}
	lines := 0
	seen := map[int64]string{}
	for _, ln := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var row struct {
			ID      int64  `json:"id"`
			Payload string `json:"payload"`
		}
		if err := json.Unmarshal([]byte(ln), &row); err != nil {
			t.Fatalf("导出的行不是 JSON：%s（%v）", ln, err)
		}
		if row.ID == 0 || !strings.Contains(row.Payload, "自包含") {
			t.Fatalf("每行要带 id 与改写提示词：%+v", row)
		}
		seen[row.ID] = row.Payload
		lines++
	}
	if lines != len(ids) {
		t.Fatalf("应导出 %d 行，得到 %d", len(ids), lines)
	}
	if got := rec.Header().Get("X-Mnemo-Notes"); got != "2" {
		t.Fatalf("X-Mnemo-Notes 应是 2，得到 %q", got)
	}
}

// TestUINotesRefineExportGates 档位/开关不对时必须说清楚原因，而不是给一份空文件。
func TestUINotesRefineExportGates(t *testing.T) {
	dbPath, _ := fixtureDB(t) // base 档（fixture 不写 tier）
	rdb, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	s, err := newUIServer(rdb)
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	rec := doUI(t, h, "GET", "/notes/refine/export", "127.0.0.1:18400")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "需要模型") {
		t.Fatalf("base 档应 400 并说明需要 pro：%d %s", rec.Code, rec.Body.String())
	}
	// 状态值只收两个，乱写就 400（别让它变成任意 SQL 参数的入口）
	if rec := doUI(t, h, "GET", "/notes/refine/export?state=accepted", "127.0.0.1:18400"); rec.Code != http.StatusBadRequest {
		t.Fatalf("state=accepted 应 400，得到 %d", rec.Code)
	}
}

// TestUINotesRefineImport 上传改写结果 → 写库（走 importRefinedFrom，与 CLI 同一口径）。
func TestUINotesRefineImport(t *testing.T) {
	s, ids := refineFixture(t)
	h := s.routes()

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	_ = mw.WriteField("csrf", s.token)
	fw, err := mw.CreateFormFile("file", "out.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte(`{"id":` + itoaTest(ids[0]) + `,"out":"跑全量测试前先 go vet 与 staticcheck"}` + "\n" +
		`{"id":` + itoaTest(ids[1]) + `,"out":""}` + "\n")) // 第二条空正文会被跳过
	_ = mw.Close()

	req := httptest.NewRequest("POST", "/notes/refine/import", body)
	req.Host = "127.0.0.1:18400"
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("导入应 303 跳回列表，得到 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "ok=refine-import") || !strings.Contains(loc, "n=1") {
		t.Fatalf("跳转应带 ok=refine-import&n=1，得到 %q", loc)
	}

	db, err := store.Open(s.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	notes, err := db.NotesByIDs(ids)
	if err != nil {
		t.Fatal(err)
	}
	if got := notes[ids[0]].Text; got != "跑全量测试前先 go vet 与 staticcheck" {
		t.Fatalf("正文没回写：%q", got)
	}
	if got := notes[ids[1]].Text; !strings.Contains(got, "tar") {
		t.Fatalf("空正文的行不该被改写，实际 %q", got)
	}
	if got := notes[ids[0]].State; got != "provisional" {
		t.Fatalf("不带 accept 时状态不该变，得到 %q", got)
	}
}

// TestUINotesRefineImportNeedsCSRF 上传也必须带 CSRF（与其它写接口同一道闸）。
func TestUINotesRefineImportNeedsCSRF(t *testing.T) {
	s, ids := refineFixture(t)
	h := s.routes()
	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	fw, _ := mw.CreateFormFile("file", "out.jsonl")
	_, _ = fw.Write([]byte(`{"id":` + itoaTest(ids[0]) + `,"out":"改了"}` + "\n"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/notes/refine/import", body)
	req.Host = "127.0.0.1:18400"
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("缺 CSRF 应 403，得到 %d", rec.Code)
	}
}

// TestUINotesRefinePanel 面板两种形态：可用时给两个导出链接，不可用时写出原因。
func TestUINotesRefinePanel(t *testing.T) {
	s, _ := refineFixture(t)
	rec := doUI(t, s.routes(), "GET", "/notes", "127.0.0.1:18400")
	page := rec.Body.String()
	if !strings.Contains(page, "/notes/refine/export?state=provisional") ||
		!strings.Contains(page, "/notes/refine/export?state=pending") {
		t.Fatalf("可用时该给两个导出链接：\n%s", tailOf(page, 800))
	}
	if !strings.Contains(page, `enctype="multipart/form-data"`) {
		t.Fatal("可用时该有导入表单（multipart）")
	}

	dbPath, _ := fixtureDB(t)
	rdb, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	base, err := newUIServer(rdb)
	if err != nil {
		t.Fatal(err)
	}
	page = doUI(t, base.routes(), "GET", "/notes", "127.0.0.1:18400").Body.String()
	if !strings.Contains(page, "笔记改写不可用") {
		t.Fatalf("base 档该说明原因：\n%s", tailOf(page, 800))
	}
	if strings.Contains(page, "/notes/refine/export") {
		t.Fatal("base 档不该出现导出链接")
	}
}

// TestUINotesRefineFlash 回写后的提示语要能被 uiFlash 认出来（否则提示为空）。
func TestUINotesRefineFlash(t *testing.T) {
	if got := uiFlash("refine-import", "3"); !strings.Contains(got, "3") {
		t.Fatalf("refine-import 提示语不对：%q", got)
	}
}

// tailOf 报错时贴页面尾部（整页太长会刷满日志）。
func tailOf(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// itoaTest 小工具：测试里拼 id 用（避免再 import strconv）。
func itoaTest(v int64) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

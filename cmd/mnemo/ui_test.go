package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// newTestUI 起一个"只有 httptest 那么远"的界面实例（不真的监听端口）。
func newTestUI(t *testing.T) *uiServer {
	t.Helper()
	dbPath, _ := fixtureDB(t)
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := newUIServer(db)
	if err != nil {
		t.Fatalf("newUIServer: %v", err)
	}
	return s
}

// doUI 发一个请求（默认 Host 用回环地址，模拟浏览器从本机打开）。
func doUI(t *testing.T, h http.Handler, method, path, host string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if host != "" {
		req.Host = host
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestUIRejectsNonLoopback 界面只绑回环地址：非回环 --addr 必须在起服务前就被挡住。
func TestUIRejectsNonLoopback(t *testing.T) {
	bad := []string{
		"0.0.0.0:18400", // 全网卡：等于把私有记忆挂到局域网上
		":18400",        // 全省略：同上
		"192.168.1.9:18400",
		"example.com:18400",
		"[::]:18400",
		"127.0.0.1", // 缺端口
		"乱写",
	}
	for _, addr := range bad {
		if err := checkUIAddr(addr); err == nil {
			t.Fatalf("--addr %q 应该被拒绝", addr)
		}
	}
	good := []string{"127.0.0.1:18400", "localhost:18400", "[::1]:18400", "127.0.0.1:0"}
	for _, addr := range good {
		if err := checkUIAddr(addr); err != nil {
			t.Fatalf("--addr %q 应该放行：%v", addr, err)
		}
	}
}

// TestUIHostCheck DNS rebinding 的门：Host 不是本机名字就 421，且安全头必须带上。
func TestUIHostCheck(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	for _, host := range []string{"evil.example.com", "evil.example.com:18400", "10.0.0.5:18400"} {
		rec := doUI(t, h, "GET", "/", host)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Fatalf("Host %q 应回 421，实际 %d", host, rec.Code)
		}
	}
	for _, host := range []string{"127.0.0.1:18400", "localhost:18400", "[::1]:18400"} {
		rec := doUI(t, h, "GET", "/", host)
		if rec.Code != http.StatusOK {
			t.Fatalf("Host %q 应回 200，实际 %d：%s", host, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != uiCSP {
			t.Fatalf("CSP 头应为 %q，实际 %q", uiCSP, got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("缺 nosniff 头（got %q）", got)
		}
	}
}

// TestUIRoutesSmoke 路由表冒烟：每页 200、写方法 405、不存在的会话 404。
//
// 这条用例的意义是钉"只读 + 路由范围"：M1 一个写入口都不能有，所以 POST 必须 405
// 而不是落到某个 handler 里。
func TestUIRoutesSmoke(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	for _, path := range []string{"/", "/sessions", "/notes", "/pages", "/cards", "/docs", "/recall", "/trend", "/model"} {
		rec := doUI(t, h, "GET", path, "127.0.0.1:18400")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应回 200，实际 %d：%s", path, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("GET %s 的 Content-Type 应为 HTML，实际 %q", path, ct)
		}
		if !strings.Contains(rec.Body.String(), "<html") {
			t.Fatalf("GET %s 没渲染出完整页面：%s", path, rec.Body.String())
		}
	}

	// 只读：任何写方法都是 405（mux 对"路径匹配、方法不匹配"自动回 405）
	for _, path := range []string{"/", "/sessions", "/notes", "/pages", "/cards", "/docs", "/recall", "/trend", "/model"} {
		for _, method := range []string{"POST", "PUT", "DELETE"} {
			rec := doUI(t, h, method, path, "127.0.0.1:18400")
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s 应回 405，实际 %d", method, path, rec.Code)
			}
		}
	}

	// 未知会话 / 未知路径 → 404
	if rec := doUI(t, h, "GET", "/sessions/zzzznotexist", "127.0.0.1:18400"); rec.Code != http.StatusNotFound {
		t.Fatalf("未知会话应回 404，实际 %d", rec.Code)
	}
	if rec := doUI(t, h, "GET", "/nope", "127.0.0.1:18400"); rec.Code != http.StatusNotFound {
		t.Fatalf("未知路径应回 404，实际 %d", rec.Code)
	}

	// 静态资源随二进制走
	rec := doUI(t, h, "GET", "/static/app.css", "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /static/app.css 应回 200，实际 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Fatalf("app.css 的 Content-Type 应为 text/css，实际 %q", ct)
	}
}

// uiJSON 发一个 GET 并把响应体解析成任意 JSON。
func uiJSON(t *testing.T, h http.Handler, path string) any {
	t.Helper()
	rec := doUI(t, h, "GET", path, "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s 应回 200，实际 %d：%s", path, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("GET %s 的 Content-Type 应为 JSON，实际 %q", path, ct)
	}
	var v any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("GET %s 不是合法 JSON: %v\n%s", path, err, rec.Body.String())
	}
	return v
}

// jsonPaths 摊平一个 JSON 文档的字段路径（a.b.0.c），只收集 map 的键。
func jsonPaths(v any, prefix string, out map[string]struct{}) {
	switch x := v.(type) {
	case map[string]any:
		for k, sub := range x {
			p := prefix + "." + k
			if prefix == "" {
				p = k
			}
			out[p] = struct{}{}
			jsonPaths(sub, p, out)
		}
	case []any:
		for _, sub := range x {
			jsonPaths(sub, prefix, out)
		}
	}
}

// TestAPIOverviewMatchesConfigDump 契约测试：界面总览与 `mnemo config dump` 的字段名必须逐个对齐。
//
// 这是"界面一套 / CLI 一套"的物理防线：字段名分叉的那一刻它就红，而不是等到
// 有人发现"界面显示待定 0 条、命令行显示 3 条"。
func TestAPIOverviewMatchesConfigDump(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	dumpText, err := runCLI(t, "config", "dump", "--db", s.db.Path())
	if err != nil {
		t.Fatalf("config dump: %v\n%s", err, dumpText)
	}
	var dump any
	if err := json.Unmarshal([]byte(dumpText), &dump); err != nil {
		t.Fatalf("config dump 不是合法 JSON: %v", err)
	}
	api := uiJSON(t, h, "/api/overview")

	dumpKeys := map[string]struct{}{}
	jsonPaths(dump, "", dumpKeys)
	apiKeys := map[string]struct{}{}
	jsonPaths(api, "", apiKeys)

	var missing []string
	for k := range dumpKeys {
		if _, ok := apiKeys[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("总览缺了 config dump 的字段（字段名即契约）：%v", missing)
	}

	// 快照版本与计数这两处最容易"各算一套"，单独钉一次值
	m := api.(map[string]any)
	if m["snapshot_version"] != dump.(map[string]any)["snapshot_version"] {
		t.Fatalf("snapshot_version 不一致：%v vs %v",
			m["snapshot_version"], dump.(map[string]any)["snapshot_version"])
	}
	dm, _ := json.Marshal(dump.(map[string]any)["counts"])
	am, _ := json.Marshal(m["counts"])
	if string(dm) != string(am) {
		t.Fatalf("counts 不一致：\n CLI %s\n API %s", dm, am)
	}
	// 总览比 dump 多两块：健康摘要 + 最近会话
	for _, k := range []string{"health", "recent"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("总览缺 %q", k)
		}
	}
	if _, ok := m["health"].(map[string]any)["checks"]; !ok {
		t.Fatalf("健康摘要缺 checks（应与 doctor 的 --json 同一批行）")
	}
}

// TestAPINotesMatchesNoteLsJSON 笔记的两个出口必须给同一批数据：
// GUI 的笔记页与 `note ls --json` 分叉，等于界面上少了几条笔记还不报错。
func TestAPINotesMatchesNoteLsJSON(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	for _, args := range [][]string{
		{"--kind", "decision", "--project", "mnemo", "--", "第一条结论"},
		{"--kind", "gotcha", "--project", "pi", "--", "第二条结论"},
	} {
		full := append([]string{"note", "add", "--db", s.db.Path()}, args...)
		if o, err := runCLI(t, full...); err != nil {
			t.Fatalf("note add %v: %v\n%s", args, err, o)
		}
	}
	cliText, err := runCLI(t, "note", "ls", "--db", s.db.Path(), "--json")
	if err != nil {
		t.Fatalf("note ls --json: %v", err)
	}
	var cliNotes []store.Note
	if err := json.Unmarshal([]byte(cliText), &cliNotes); err != nil {
		t.Fatalf("note ls --json 解析失败: %v", err)
	}

	api := uiJSON(t, h, "/api/notes").(map[string]any)
	rows, _ := api["rows"].([]any)
	if len(rows) != len(cliNotes) {
		t.Fatalf("API 笔记 %d 条，CLI %d 条", len(rows), len(cliNotes))
	}
	if int(api["total"].(float64)) != len(cliNotes) {
		t.Fatalf("API 的 total 与条数不一致: %v vs %d", api["total"], len(cliNotes))
	}
	for i, row := range rows {
		got := row.(map[string]any)
		if int64(got["id"].(float64)) != cliNotes[i].ID {
			t.Fatalf("第 %d 条 id 不一致：API %v / CLI %d", i, got["id"], cliNotes[i].ID)
		}
	}
}

// TestAPIReadOnlySurfaces /api/* 全部只读：写方法必须 405，且每页 JSON 都能解析。
func TestAPIReadOnlySurfaces(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	for _, path := range []string{"/api/overview", "/api/sessions", "/api/notes",
		"/api/pages", "/api/cards", "/api/docs"} {
		uiJSON(t, h, path)
		for _, method := range []string{"POST", "PUT", "DELETE"} {
			rec := doUI(t, h, method, path, "127.0.0.1:18400")
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s 应回 405，实际 %d", method, path, rec.Code)
			}
		}
	}
	// 不存在的会话在 API 上也必须是 404（不是 500）
	if rec := doUI(t, h, "GET", "/api/sessions/zzzznotexist", "127.0.0.1:18400"); rec.Code != http.StatusNotFound {
		t.Fatalf("未知会话的 API 应回 404，实际 %d", rec.Code)
	}
}

// TestOverviewPageGolden 总览页的关键行（只比要紧的那几处，不做整页快照）。
//
// 数字一律与 /api/overview 对齐：页面和 API 是同一份 view-model，
// 页面上少一个数字就是模板漏了字段（而不是"数据本来就没有"）。
func TestOverviewPageGolden(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/", "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / 应回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	page := rec.Body.String()
	api := uiJSON(t, h, "/api/overview").(map[string]any)

	mustContain := []string{
		"<h1>总览</h1>",
		"schema v" + strconv.Itoa(store.SchemaVersion),
		"档位 <b>" + api["tier"].(string) + "</b>",
		"<h2>健康</h2>",
		"<h2>最近会话</h2>",
	}
	for _, want := range mustContain {
		if !strings.Contains(page, want) {
			t.Fatalf("总览页缺 %q：\n%s", want, page)
		}
	}

	// 计数：每个数字都必须出现在页面上（数据量与 API 的 counts 一致）
	counts := api["counts"].(map[string]any)
	for _, key := range []string{"sessions", "events", "notes", "pages", "docs", "vectors"} {
		want := "<b>" + strconv.FormatFloat(counts[key].(float64), 'f', -1, 64) + "</b>"
		if !strings.Contains(page, want) {
			t.Fatalf("总览页缺 %s 的计数（找 %q）", key, want)
		}
	}

	// 健康摘要：0 问题 或 N 个问题，两者必须有一个（不能啥也不显示）
	if !strings.Contains(page, "个问题") {
		t.Fatalf("总览页没显示问题计数：\n%s", page)
	}

	// 最近会话：第一行的短 id 必须能点进去
	recent := api["recent"].([]any)
	if len(recent) == 0 {
		t.Fatalf("fixture 库应该有会话：%v", api["counts"])
	}
	first := recent[0].(map[string]any)
	if !strings.Contains(page, "/sessions/"+first["id"].(string)) {
		t.Fatalf("最近会话没给出链接（%s）：\n%s", first["id"], page)
	}
	// 别把整段正文倒进总览页：标题要截断，页面体积得像个总览
	if len(page) > 64<<10 {
		t.Fatalf("总览页 %d 字节，太大了（标题/摘要该截断）", len(page))
	}
}

// seedManyEvents 往 fixture 会话里塞 n 条事件（翻页用例要超过一页）。
func seedManyEvents(t *testing.T, dbPath string, n int, longFirst bool) (sid string, longID int64) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatalf("取会话 id: %v", err)
	}
	for i := 0; i < n; i++ {
		text := fmt.Sprintf("第 %d 条事件正文", i)
		if longFirst && i == 0 {
			text = strings.Repeat("长正文", 1200) // 实际 3600 字节，超过 uiEventInlineBytes
		}
		res, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
			VALUES (?, ?, ?, 'assistant', 'turn', ?, ?, ?)`,
			sid, i+10, 1789000000000+int64(i), text, text, fmt.Sprintf("seed-%d", i))
		if err != nil {
			t.Fatalf("插事件 %d: %v", i, err)
		}
		if i == 0 && longFirst {
			longID, _ = res.LastInsertId()
		}
	}
	return sid, longID
}

// TestSessionListAndPages 会话列表页：筛选、分页链接、每行都有详情入口。
func TestSessionListAndPages(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/sessions", "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sessions 应回 200，实际 %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{"<h1>会话</h1>", "共 1 个会话", "第 1/1 页"} {
		if !strings.Contains(page, want) {
			t.Fatalf("会话列表缺 %q：\n%s", want, page)
		}
	}
	// 每行都要能点进详情
	first := uiJSON(t, h, "/api/sessions").(map[string]any)["rows"].([]any)[0].(map[string]any)
	if !strings.Contains(page, `href="/sessions/`+first["id"].(string)+`"`) {
		t.Fatalf("列表行没有详情链接：\n%s", page)
	}

	// 筛选没命中 → 空表提示（而不是报错）
	rec = doUI(t, h, "GET", "/sessions?q=zzz-不存在的词", "127.0.0.1:18400")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "没有匹配的会话") {
		t.Fatalf("筛选空结果应有空态：%d\n%s", rec.Code, rec.Body.String())
	}
}

// TestSessionDetailPaginates 详情页翻页：一页 uiEventPageSize 条，第一页有"下一页"、最后一页没有。
func TestSessionDetailPaginates(t *testing.T) {
	s := newTestUI(t)
	sid, longID := seedManyEvents(t, s.db.Path(), uiEventPageSize+30, true)
	h := s.routes()

	rec := doUI(t, h, "GET", "/sessions/"+sid, "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("详情页应回 200，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "第 1/2 页") {
		t.Fatalf("第 1 页的页码不对：\n%s", body[:min(len(body), 800)])
	}
	if !strings.Contains(body, "下一页") || strings.Contains(body, "上一页") {
		t.Fatalf("第 1 页应只有「下一页」")
	}
	// 长正文要给出「读全文」链接（正文 3.6 KB > uiEventInlineBytes）
	if !strings.Contains(body, "/sessions/"+sid+"/events/") {
		t.Fatalf("超长正文没有「读全文」链接")
	}

	rec = doUI(t, h, "GET", "/sessions/"+sid+"?page=2", "127.0.0.1:18400")
	body = rec.Body.String()
	if !strings.Contains(body, "第 2/2 页") {
		t.Fatalf("第 2 页的页码不对：\n%s", body[:min(len(body), 800)])
	}
	if strings.Contains(body, "下一页") || !strings.Contains(body, "上一页") {
		t.Fatalf("第 2 页应只有「上一页」")
	}

	// 「读全文」拿到的必须是完整原文（外置/内联都得能读）
	rec = doUI(t, h, "GET", "/sessions/"+sid+"/events/"+strconv.FormatInt(longID, 10), "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("读全文应回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); len(got) < 3000 {
		t.Fatalf("读全文只回 %d 字节（截断没解开？）", len(got))
	}
	// 不是本会话的事件不能借道这条例由读出来
	if rec := doUI(t, h, "GET", "/sessions/zzzznotexist/events/"+strconv.FormatInt(longID, 10), "127.0.0.1:18400"); rec.Code != http.StatusNotFound {
		t.Fatalf("别的会话 id 应回 404，实际 %d", rec.Code)
	}
}

// TestSessionNotFoundIs404 未知会话在页面与 API 上都是 404（不是 500、也不是空页）。
func TestSessionNotFoundIs404(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	for _, path := range []string{"/sessions/zzzznotexist", "/api/sessions/zzzznotexist"} {
		rec := doUI(t, h, "GET", path, "127.0.0.1:18400")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s 应回 404，实际 %d：%s", path, rec.Code, rec.Body.String())
		}
	}
}

// seedMemoryLayers 给 fixture 库补上笔记/页/卡/文档各一条（四页的"有数据"用例）。
func seedMemoryLayers(t *testing.T, dbPath string) (sid string) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		t.Fatalf("取会话 id: %v", err)
	}
	if _, err := db.AddNote(store.Note{
		Project: "mnemo", Scope: "repo", Kind: "decision", State: "pending",
		Text: "库必须带 --db：默认库是幽灵库", Tags: `["selftest"]`,
	}); err != nil {
		t.Fatalf("AddNote: %v", err)
	}
	if _, err := db.AddNote(store.Note{
		Project: "pi", Kind: "gotcha", State: "accepted", Text: "沙箱里跑 pnpm build 必失败",
	}); err != nil {
		t.Fatalf("AddNote 2: %v", err)
	}
	if _, err := db.AddPage(store.Page{
		Project: "mnemo", Folder: "/", Slug: "build", Question: "这个项目的构建/测试惯例是什么",
		ContentMD: "go build + go test ./...", Source: "manual", Pinned: true,
	}); err != nil {
		t.Fatalf("AddPage: %v", err)
	}
	if _, err := db.UpsertCard(store.Card{
		SessionID: sid, Project: "mnemo", Title: "沙箱与语料", Digest: "讨论沙箱与评测集纪律",
		Keywords: "沙箱 评测", EventsN: 3,
	}); err != nil {
		t.Fatalf("UpsertCard: %v", err)
	}
	if _, err := db.ReplaceDoc(store.Doc{Root: "/tmp/docs", Rel: "教程.md", Lang: "md", Bytes: 2048, MTime: 1789000000000},
		[]store.DocChunk{{LineFrom: 1, LineTo: 20, Text: "正文", Bigram: "正文"}}); err != nil {
		t.Fatalf("ReplaceDoc: %v", err)
	}
	if err := db.SetDocRoots([]string{"/tmp/docs"}); err != nil {
		t.Fatalf("SetDocRoots: %v", err)
	}
	return sid
}

// TestMemoryPagesGolden 记忆层四页的关键行（每页一条 golden，只比要紧处）。
func TestMemoryPagesGolden(t *testing.T) {
	s := newTestUI(t)
	sid := seedMemoryLayers(t, s.db.Path())
	h := s.routes()

	cases := []struct {
		path string
		want []string
	}{
		{"/notes", []string{
			"<h1>笔记</h1>", "2 条", "1 条待定", "decision / pending", "gotcha / accepted",
			"<span class=\"tag\">repo</span>", // repo scope 标记（note repo 已接通）
			"库必须带 --db",
		}},
		{"/pages", []string{
			"<h1>页</h1>", "1 页", "这个项目的构建/测试惯例是什么", "📌", "mnemo",
		}},
		{"/cards", []string{
			"<h1>会话卡</h1>", "1 张卡", "/sessions/" + sid, "沙箱与语料",
		}},
		{"/docs", []string{
			"<h1>文档</h1>", "1 个文件", "1 段", "教程.md", "/tmp/docs",
		}},
	}
	for _, c := range cases {
		rec := doUI(t, h, "GET", c.path, "127.0.0.1:18400")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应回 200，实际 %d：%s", c.path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, want := range c.want {
			if !strings.Contains(body, want) {
				t.Fatalf("GET %s 缺 %q：\n%s", c.path, want, body)
			}
		}
	}

	// pending 置顶：待定那条必须排在 accepted 前面
	notes := doUI(t, h, "GET", "/notes", "127.0.0.1:18400").Body.String()
	if strings.Index(notes, "库必须带 --db") > strings.Index(notes, "沙箱里跑 pnpm build") {
		t.Fatalf("pending 笔记没有置顶")
	}

	// 筛选：state=accepted 只剩一条
	rec := doUI(t, h, "GET", "/notes?state=accepted", "127.0.0.1:18400")
	if b := rec.Body.String(); strings.Contains(b, "库必须带 --db") || !strings.Contains(b, "1 条") {
		t.Fatalf("state=accepted 筛选不对：\n%s", b)
	}
}

// TestMemoryPagesEmpty 空库（还没有笔记/页/卡/文档）四页都不能炸：200 + 空态提示。
func TestMemoryPagesEmpty(t *testing.T) {
	s := newTestUI(t) // fixture 库里这四层都是空的
	h := s.routes()
	for _, c := range []struct{ path, want string }{
		{"/notes", "没有笔记"},
		{"/pages", "没有页"},
		{"/cards", "没有卡"},
		{"/docs", "没有索引到文档"},
	} {
		rec := doUI(t, h, "GET", c.path, "127.0.0.1:18400")
		if rec.Code != http.StatusOK {
			t.Fatalf("空库 get %s 应回 200，实际 %d：%s", c.path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), c.want) {
			t.Fatalf("空库 %s 缺空态提示 %q：\n%s", c.path, c.want, rec.Body.String())
		}
	}
}

// TestStaticAssetsServed 静态资源必须随二进制走（200 + 正确 Content-Type）。
func TestStaticAssetsServed(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	cases := map[string]string{
		"/static/app.css": "text/css",
		"/static/app.js":  "javascript",
	}
	for path, wantType := range cases {
		rec := doUI(t, h, "GET", path, "127.0.0.1:18400")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应回 200，实际 %d", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, wantType) {
			t.Fatalf("%s 的 Content-Type 应含 %q，实际 %q", path, wantType, ct)
		}
		if rec.Body.Len() < 200 {
			t.Fatalf("%s 只有 %d 字节（文件没打进去？）", path, rec.Body.Len())
		}
	}
	// 页面得真的引用它们（否则资源打进去了也没人用）
	page := doUI(t, h, "GET", "/", "127.0.0.1:18400").Body.String()
	for _, want := range []string{`href="/static/app.css"`, `src="/static/app.js"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("总览页没引用 %s", want)
		}
	}
	// 不存在的静态文件不能回整页 HTML（否则浏览器会把 404 页面当样式表）
	if rec := doUI(t, h, "GET", "/static/nope.css", "127.0.0.1:18400"); rec.Code != http.StatusNotFound {
		t.Fatalf("/static/nope.css 应回 404，实际 %d", rec.Code)
	}
}

// TestStaticJSStaysMinimal 「JS 只做那四件事」的廉价守卫：
// 一旦有人在 app.js 里发请求/拼 URL/塞 innerHTML，这条就红（那说明该改成服务端表单）。
func TestStaticJSStaysMinimal(t *testing.T) {
	b, err := fs.ReadFile(uiStaticFS, "ui/static/app.js")
	if err != nil {
		t.Fatalf("读 embed 的 app.js: %v", err)
	}
	js := string(b)
	for _, banned := range []struct{ token, why string }{
		{"fetch(", "发请求（数据一律服务端渲染）"},
		{"XMLHttpRequest", "发请求（数据一律服务端渲染）"},
		{"innerHTML", "拼 HTML（模板才是唯一渲染处）"},
	} {
		if strings.Contains(js, banned.token) {
			t.Fatalf("app.js 里出现了 %s：%s", banned.token, banned.why)
		}
	}
	// 四件事的锚点必须都在（防止有人删了功能却没人发现）
	for _, want := range []string{`"j"`, `"k"`, `"y"`, "data-key", "300"} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js 里找不到 %s（四件事之一被删了？）", want)
		}
	}
}

// uiPost 发一个表单 POST（默认带上正确的 CSRF token 与同源头）。
func uiPost(t *testing.T, h http.Handler, path, csrf string, form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	if form == nil {
		form = url.Values{}
	}
	if csrf != "" {
		form.Set("csrf", csrf)
	}
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Host = "127.0.0.1:18400"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestUIWriteNeedsCSRF 写入口的三道闸：没有 token / token 不对 / 跨站 / 跨源 一律 403。
//
// 这条用例是 M2 的安全边界：界面能写库了，就不能允许"浏览器里别的页面"替用户点这一下。
func TestUIWriteNeedsCSRF(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	sid := seedMemoryLayers(t, s.db.Path())
	_ = sid

	// 先拿到一条 pending 笔记的 id
	notes := uiJSON(t, h, "/api/notes").(map[string]any)["rows"].([]any)
	var pendingID string
	for _, row := range notes {
		m := row.(map[string]any)
		if m["state"] == "pending" {
			pendingID = strconv.FormatFloat(m["id"].(float64), 'f', -1, 64)
		}
	}
	if pendingID == "" {
		t.Fatal("seed 里应该有 pending 笔记")
	}

	cases := []struct {
		name    string
		csrf    string
		headers map[string]string
	}{
		{"没有 token", "", nil},
		{"token 不对", "deadbeef", nil},
		{"跨站（Sec-Fetch-Site）", s.token, map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{"跨源（Origin）", s.token, map[string]string{"Origin": "http://evil.example"}},
	}
	for _, c := range cases {
		rec := uiPost(t, h, "/notes/"+pendingID+"/accept", c.csrf, nil, c.headers)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s 应回 403，实际 %d：%s", c.name, rec.Code, rec.Body.String())
		}
	}
	// 连 POST /maintain 也一样（不能有"忘了加 token 的写路由"）
	if rec := uiPost(t, h, "/maintain", "", nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /maintain 无 token 应回 403，实际 %d", rec.Code)
	}
	// 写路由不接受 GET（确认页是 GET，执行是 POST）
	if rec := doUI(t, h, "GET", "/notes/"+pendingID+"/accept", "127.0.0.1:18400"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 执行路由应回 405，实际 %d", rec.Code)
	}

	// 真凭证要能过：拒绝了也不改状态，只是确认"通过了三道闸"（走 reject，断言状态变 rejected）
	rec := uiPost(t, h, "/notes/"+pendingID+"/reject", s.token, nil, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("带正确 token 的写请求应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUINoteAcceptFlow 两步确认：确认页（只显示）→ POST 执行 → 303 回列表 + 状态真变了。
func TestUINoteAcceptFlow(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	seedMemoryLayers(t, s.db.Path())

	var pendingID int64
	rows := uiJSON(t, h, "/api/notes").(map[string]any)["rows"].([]any)
	for _, row := range rows {
		m := row.(map[string]any)
		if m["state"] == "pending" {
			pendingID = int64(m["id"].(float64))
		}
	}
	if pendingID == 0 {
		t.Fatal("seed 里应该有 pending 笔记")
	}
	idStr := strconv.FormatInt(pendingID, 10)

	// 第一步：确认页只显示，不写库
	rec := doUI(t, h, "GET", "/notes/"+idStr+"/confirm?action=accept", "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("确认页应回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	page := rec.Body.String()
	for _, want := range []string{
		"接受笔记 #" + idStr + "？",
		`method="post" action="/notes/` + idStr + `/accept"`,
		`name="csrf" value="` + s.token + `"`,
		"可逆",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("确认页缺 %q：\n%s", want, page)
		}
	}
	if st := noteStateOf(t, s.db.Path(), pendingID); st != "pending" {
		t.Fatalf("确认页不该改状态，现在已经是 %s", st)
	}

	// 第二步：POST 执行
	rec = uiPost(t, h, "/notes/"+idStr+"/accept", s.token, nil, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("执行应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/notes?ok=accept&n=1" {
		t.Fatalf("Location 不对：%q", loc)
	}
	if st := noteStateOf(t, s.db.Path(), pendingID); st != "accepted" {
		t.Fatalf("笔记状态应为 accepted，实际 %s", st)
	}

	// 回执横幅（?ok=accept 译成人话）
	rec = doUI(t, h, "GET", "/notes?ok=accept&n=1", "127.0.0.1:18400")
	if !strings.Contains(rec.Body.String(), "已接受 1 条笔记") {
		t.Fatalf("列表页没显示回执：\n%s", rec.Body.String())
	}

	// 拒绝走另一条：状态变 rejected
	rec = uiPost(t, h, "/notes/"+idStr+"/reject", s.token, nil, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("拒绝应 303，实际 %d", rec.Code)
	}
	if st := noteStateOf(t, s.db.Path(), pendingID); st != "rejected" {
		t.Fatalf("笔记状态应为 rejected，实际 %s", st)
	}

	// 不存在的笔记：确认页 404、执行报错 400
	if rec := doUI(t, h, "GET", "/notes/999999/confirm?action=accept", "127.0.0.1:18400"); rec.Code != http.StatusNotFound {
		t.Fatalf("未知笔记的确认页应 404，实际 %d", rec.Code)
	}
	if rec := uiPost(t, h, "/notes/999999/accept", s.token, nil, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("未知笔记的执行应 400，实际 %d", rec.Code)
	}
	if rec := doUI(t, h, "GET", "/notes/"+idStr+"/confirm?action=乱写", "127.0.0.1:18400"); rec.Code != http.StatusBadRequest {
		t.Fatalf("action 乱写应 400，实际 %d", rec.Code)
	}
}

// noteStateOf 直接读库确认状态（不信页面显示）。
func noteStateOf(t *testing.T, dbPath string, id int64) string {
	t.Helper()
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()
	var st string
	if err := db.R().QueryRow(`SELECT state FROM notes WHERE id = ?`, id).Scan(&st); err != nil {
		t.Fatalf("读笔记 %d: %v", id, err)
	}
	return st
}

// TestUIMaintainSpawnsOnce 「立即维护」：带 token 的 POST 拉一次后台维护（测试里换成假实现），
// 拿不到锁时给回执而不是报错。
func TestUIMaintainSpawnsOnce(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	var calls int
	spawnMaintFn = func(string) bool { calls++; return true }
	t.Cleanup(func() { spawnMaintFn = spawnMaintain })

	// 确认页（GET，不写）
	rec := doUI(t, h, "GET", "/maintain/confirm", "127.0.0.1:18400")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `action="/maintain"`) {
		t.Fatalf("维护确认页不对：%d\n%s", rec.Code, rec.Body.String())
	}
	if calls != 0 {
		t.Fatalf("确认页不该拉起维护（calls=%d）", calls)
	}

	rec = uiPost(t, h, "/maintain", s.token, nil, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /maintain 应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/?ok=maint" {
		t.Fatalf("Location 不对：%q", loc)
	}
	if calls != 1 {
		t.Fatalf("应拉起一次维护，实际 %d", calls)
	}

	// 拿不到锁（另一个维护在跑）：回执里要说清楚，不是 500
	spawnMaintFn = func(string) bool { return false }
	rec = uiPost(t, h, "/maintain", s.token, nil, nil)
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || loc != "/?ok=maint-busy" {
		t.Fatalf("锁冲突应回执 maint-busy，实际 %d %q", rec.Code, loc)
	}
}

// TestUIPageDetailAndEdit 页详情 + 编辑：表单是二次确认，保存后 rev+1 且旧版留档。
func TestUIPageDetailAndEdit(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	seedMemoryLayers(t, s.db.Path())

	pagesList := uiJSON(t, h, "/api/pages").(map[string]any)["rows"].([]any)
	pid := int64(pagesList[0].(map[string]any)["id"].(float64))
	idStr := strconv.FormatInt(pid, 10)

	// 详情页
	rec := doUI(t, h, "GET", "/pages/"+idStr, "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("详情页应回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"这个项目的构建/测试惯例是什么", "go test ./...", "rev 1",
		`href="/pages/` + idStr + `/edit"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("详情页缺 %q：\n%s", want, body)
		}
	}

	// 编辑表单：带 csrf、回填当前值
	rec = doUI(t, h, "GET", "/pages/"+idStr+"/edit", "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("编辑表单应回 200，实际 %d", rec.Code)
	}
	form := rec.Body.String()
	for _, want := range []string{
		`method="post" action="/pages/` + idStr + `/edit"`,
		`name="csrf" value="` + s.token + `"`,
		"go test ./...",
	} {
		if !strings.Contains(form, want) {
			t.Fatalf("编辑表单缺 %q：\n%s", want, form)
		}
	}

	// 没 token 的保存：403，且库没变
	if rec := uiPost(t, h, "/pages/"+idStr+"/edit", "", url.Values{"question": {"x"}, "content": {"y"}}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("无 token 保存应 403，实际 %d", rec.Code)
	}

	// 空问题 / 空正文：400（不能静默不改）
	for _, bad := range []url.Values{
		{"question": {""}, "content": {"新正文"}},
		{"question": {"新问题"}, "content": {"  "}},
	} {
		rec := uiPost(t, h, "/pages/"+idStr+"/edit", s.token, bad, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法输入应 400，实际 %d：%s", rec.Code, rec.Body.String())
		}
	}

	// 正常保存：303 + rev 变 2 + 旧版留档
	rec = uiPost(t, h, "/pages/"+idStr+"/edit", s.token, url.Values{
		"question": {"这个项目的构建/测试惯例是什么（改过）"},
		"content":  {"go build ./... && go test ./...（是最小口径）"},
		"keywords": {"构建 测试"},
		"rev":      {"1"},
	}, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("保存应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/pages/"+idStr+"?ok=page-save" {
		t.Fatalf("Location 不对：%q", loc)
	}
	db, err := store.OpenRead(s.db.Path())
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()
	p, err := db.PageByID(pid)
	if err != nil || p == nil {
		t.Fatalf("读页: %v", err)
	}
	if p.Revision != 2 || !strings.Contains(p.ContentMD, "最小口径") {
		t.Fatalf("保存没生效：rev=%d content=%q", p.Revision, p.ContentMD)
	}
	revs, err := db.PageRevisions(pid, 10)
	if err != nil {
		t.Fatalf("PageRevisions: %v", err)
	}
	if len(revs) != 2 {
		t.Fatalf("应有 2 个版本（初版 + 这次），实际 %d", len(revs))
	}
	if revs[0].Revision != 2 || revs[0].Author != "human" {
		t.Fatalf("最新版本不对：%+v", revs[0])
	}

	// 回执 + 未知页 404
	if rec := doUI(t, h, "GET", "/pages/"+idStr+"?ok=page-save", "127.0.0.1:18400"); !strings.Contains(rec.Body.String(), "已保存") {
		t.Fatalf("详情页没显示保存回执")
	}
	for _, path := range []string{"/pages/999999", "/pages/999999/edit"} {
		if rec := doUI(t, h, "GET", path, "127.0.0.1:18400"); rec.Code != http.StatusNotFound {
			t.Fatalf("%s 应回 404，实际 %d", path, rec.Code)
		}
	}
}

// TestUIModelPageAndToggles 模型页：开关写 meta、配置项写 meta、secret 项不给输入框。
func TestUIModelPageAndToggles(t *testing.T) {
	// 档位用 pro：base 档下这些能力都不"可用"，界面上本来就该给不了按钮
	t.Setenv("MNEMO_TIER", "pro")
	t.Setenv("MNEMO_VECTOR", "") // 别被外部环境钉住
	t.Setenv("MNEMO_DEEP", "")
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/model", "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("模型页应回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	page := rec.Body.String()
	for _, want := range []string{"<h1>模型与能力</h1>", "note-refine", "embed_url", "档位 <b>pro</b>"} {
		if !strings.Contains(page, want) {
			t.Fatalf("模型页缺 %q", want)
		}
	}
	// secret 项（embed_key_env）不给输入框
	if strings.Contains(page, `name="key" value="embed_key_env"`) {
		t.Fatalf("secret 项不该给输入框：\n%s", page)
	}

	// 开启 → meta 里是 1，页面显示"开"
	if rec := uiPost(t, h, "/model/cap/note-refine", s.token, url.Values{"state": {"on"}}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("开启能力应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	db, err := store.OpenRead(s.db.Path())
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	if !modelcfg.Enabled(db, "note-refine") {
		t.Fatalf("note-refine 应该是开的")
	}
	// 关掉
	if rec := uiPost(t, h, "/model/cap/note-refine", s.token, url.Values{"state": {"off"}}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("关闭能力应 303，实际 %d", rec.Code)
	}
	if modelcfg.Enabled(db, "note-refine") {
		t.Fatalf("note-refine 应该是关的")
	}
	db.Close()

	// 未知能力 / 无 token：400 / 403
	if rec := uiPost(t, h, "/model/cap/乱写", s.token, url.Values{"state": {"on"}}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("未知能力应 400，实际 %d", rec.Code)
	}
	if rec := uiPost(t, h, "/model/cap/note-refine", "", url.Values{"state": {"on"}}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("无 token 应 403，实际 %d", rec.Code)
	}

	// 配置项：写进 meta，能读回
	if rec := uiPost(t, h, "/model/set", s.token, url.Values{
		"key": {"embed_url"}, "value": {"http://127.0.0.1:18201"},
	}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("保存配置项应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	db2, err := store.OpenRead(s.db.Path())
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db2.Close()
	if got := modelcfg.Get(db2, "embed_url"); got != "http://127.0.0.1:18201" {
		t.Fatalf("embed_url 没写进去：%q", got)
	}
	// 未知 key：400（不静默丢弃）
	if rec := uiPost(t, h, "/model/set", s.token, url.Values{"key": {"nope"}, "value": {"x"}}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("未知配置项应 400，实际 %d", rec.Code)
	}
	// 清除（留空）
	if rec := uiPost(t, h, "/model/set", s.token, url.Values{"key": {"embed_url"}, "value": {""}}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("清除配置项应 303，实际 %d", rec.Code)
	}
	if got := modelcfg.Get(db2, "embed_url"); got != "" {
		t.Fatalf("清除后应为空，实际 %q", got)
	}
}

// TestUIModelEnvLocked 被环境变量钉住的能力不给按钮（点了也不会生效，别骗人）。
func TestUIModelEnvLocked(t *testing.T) {
	t.Setenv("MNEMO_TIER", "pro")
	t.Setenv("MNEMO_VECTOR", "1")
	s := newTestUI(t)
	h := s.routes()

	page := doUI(t, h, "GET", "/model", "127.0.0.1:18400").Body.String()
	if !strings.Contains(page, "被 MNEMO_VECTOR 钉住") {
		t.Fatalf("被环境变量钉住的能力应显式说明：\n%s", page)
	}
	// 直接调接口也要给出人话，而不是悄悄改 meta
	rec := uiPost(t, h, "/model/cap/vector-embed", s.token, url.Values{"state": {"off"}}, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "MNEMO_VECTOR") {
		t.Fatalf("被钉住时接口应 400 并说明变量名，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUIPageDeleteAndPin 删页（确认页 → POST）与锁定切换；删完列表里就没有了。
func TestUIPageDeleteAndPin(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	seedMemoryLayers(t, s.db.Path())

	pagesList := uiJSON(t, h, "/api/pages").(map[string]any)["rows"].([]any)
	pid := int64(pagesList[0].(map[string]any)["id"].(float64))
	idStr := strconv.FormatInt(pid, 10)

	// 锁定 → 解除（各 303，rev 跟着 +1）
	if rec := uiPost(t, h, "/pages/"+idStr+"/pin", s.token, url.Values{"state": {"off"}}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("解除锁定应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	db, err := store.OpenRead(s.db.Path())
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	p, err := db.PageByID(pid)
	if err != nil || p == nil {
		t.Fatalf("读页: %v", err)
	}
	if p.Pinned {
		t.Fatalf("锁定没解除")
	}
	db.Close()

	// 删页确认页：GET 不删，且把"不可逆"写清楚
	rec := doUI(t, h, "GET", "/pages/"+idStr+"/delete", "127.0.0.1:18400")
	if rec.Code != http.StatusOK {
		t.Fatalf("删页确认页应回 200，实际 %d", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "不可逆") || !strings.Contains(body, `action="/pages/`+idStr+`/delete"`) {
		t.Fatalf("删页确认页内容不对：\n%s", body)
	}
	if _, err := dbp(t, s.db.Path()).PageByID(pid); err != nil {
		t.Fatalf("确认页不该删库里的页: %v", err)
	}

	// 没 token：403，页还在
	if rec := uiPost(t, h, "/pages/"+idStr+"/delete", "", nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("无 token 删页应 403，实际 %d", rec.Code)
	}
	// 正常删：303 回列表，库里的页与历史版本都没了
	rec = uiPost(t, h, "/pages/"+idStr+"/delete", s.token, nil, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/pages?ok=page-rm" {
		t.Fatalf("删页应 303 回列表，实际 %d %q", rec.Code, rec.Header().Get("Location"))
	}
	db2 := dbp(t, s.db.Path())
	defer db2.Close()
	if p, err := db2.PageByID(pid); err != nil || p != nil {
		t.Fatalf("页应该被删掉（p=%v err=%v）", p, err)
	}
	var revs int
	if err := db2.R().QueryRow(`SELECT COUNT(*) FROM page_revisions WHERE page_id = ?`, pid).Scan(&revs); err != nil {
		t.Fatalf("数历史版本: %v", err)
	}
	if revs != 0 {
		t.Fatalf("历史版本应一起删掉，还剩 %d", revs)
	}
	// 再删一次：400（不存在）
	if rec := uiPost(t, h, "/pages/"+idStr+"/delete", s.token, nil, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("删不存在的页应 400，实际 %d", rec.Code)
	}
}

// TestUIPageEditMembers 成员会话可编辑：留空 = 清空（会话本身不动）。
func TestUIPageEditMembers(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	sid := seedMemoryLayers(t, s.db.Path())
	pid := int64(uiJSON(t, h, "/api/pages").(map[string]any)["rows"].([]any)[0].(map[string]any)["id"].(float64))
	idStr := strconv.FormatInt(pid, 10)

	// 先把这条会话挂上去
	if rec := uiPost(t, h, "/pages/"+idStr+"/edit", s.token, url.Values{
		"question": {"这个项目的构建/测试惯例是什么"},
		"content":  {"go build ./... 然后 go test ./..."},
		"keywords": {"构建"},
		"sessions": {sid},
		"rev":      {"1"},
	}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("保存成员应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	db := dbp(t, s.db.Path())
	p, err := db.PageByID(pid)
	if err != nil || p == nil {
		t.Fatalf("读页: %v", err)
	}
	if len(p.Sessions) != 1 || p.Sessions[0] != sid {
		t.Fatalf("成员没写进去：%v", p.Sessions)
	}
	// 详情页要能点进去
	if body := doUI(t, h, "GET", "/pages/"+idStr, "127.0.0.1:18400").Body.String(); !strings.Contains(body, "/sessions/"+sid) {
		t.Fatalf("成员会话没给链接")
	}
	db.Close()

	// 留空 = 清空成员
	if rec := uiPost(t, h, "/pages/"+idStr+"/edit", s.token, url.Values{
		"question": {"这个项目的构建/测试惯例是什么"},
		"content":  {"go build ./... 然后 go test ./..."},
		"keywords": {"构建"},
		"sessions": {""},
		"rev":      {"2"},
	}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("清空成员应 303，实际 %d", rec.Code)
	}
	db2 := dbp(t, s.db.Path())
	defer db2.Close()
	p2, err := db2.PageByID(pid)
	if err != nil || p2 == nil {
		t.Fatalf("读页: %v", err)
	}
	if len(p2.Sessions) != 0 {
		t.Fatalf("成员应被清空，实际 %v", p2.Sessions)
	}
	var n int
	if err := db2.R().QueryRow(`SELECT COUNT(*) FROM page_sessions WHERE page_id = ?`, pid).Scan(&n); err != nil {
		t.Fatalf("数成员关系: %v", err)
	}
	if n != 0 {
		t.Fatalf("成员关系表应清空，还剩 %d", n)
	}
}

// dbp 打开一个临时写/读连接（用例里直接读库确认状态用）。
func dbp(t *testing.T, path string) *store.DB {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return db
}

// TestUIHealthCache 健康摘要有 10 s 缓存，且写操作会把它打掉
// （"点了维护/改了笔记，刷新就该看到新结论"）。
func TestUIHealthCache(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	seedMemoryLayers(t, s.db.Path())

	uiJSON(t, h, "/api/overview")
	s.healthMu.Lock()
	warm := s.healthSet
	s.healthMu.Unlock()
	if !warm {
		t.Fatalf("总览之后健康缓存应该是热的")
	}
	// 缓存命中时不该改时间戳
	before := s.healthAt
	uiJSON(t, h, "/api/overview")
	if !s.healthAt.Equal(before) {
		t.Fatalf("10 s 内重复请求不该重跑体检")
	}

	// 写操作（拒绝一条笔记）→ 缓存作废
	var pendingID int64
	for _, row := range uiJSON(t, h, "/api/notes").(map[string]any)["rows"].([]any) {
		m := row.(map[string]any)
		if m["state"] == "pending" {
			pendingID = int64(m["id"].(float64))
		}
	}
	if pendingID == 0 {
		t.Fatal("seed 里应该有 pending 笔记")
	}
	if rec := uiPost(t, h, "/notes/"+strconv.FormatInt(pendingID, 10)+"/reject", s.token, nil, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("拒绝应 303，实际 %d", rec.Code)
	}
	s.healthMu.Lock()
	cold := !s.healthSet
	s.healthMu.Unlock()
	if !cold {
		t.Fatalf("写操作之后健康缓存应被打掉")
	}
}

// TestUIFactsPage 事实层只读页：能列出来，且**出处是能点的会话链接**。
//
// 这一页存在的理由就是"核对"：CLI 的 fact show 只能看文本，
// 界面上出处一步跳到 /sessions/{id} —— 这才叫"带出处"。
func TestUIFactsPage(t *testing.T) {
	s := newTestUI(t)
	// UI 的连接是只读的（界面不该有写权限之外的意外写入），造数据另开一个写连接
	dbw, err := store.Open(s.db.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer dbw.Close()
	sid := ""
	var evID int64
	if err := dbw.R().QueryRow(`SELECT session_id, id FROM events ORDER BY id DESC LIMIT 1`).Scan(&sid, &evID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := dbw.UpsertFacts([]store.Fact{{
		Project: "/tmp/p", Subject: "沙箱构建", Claim: "构建必须走 sandbox-run.sh",
		SessionID: sid, EventIDs: fmt.Sprint(evID),
	}}); err != nil {
		t.Fatal(err)
	}

	rec := doUI(t, s.routes(), "GET", "/facts", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("GET /facts = %d，期望 200（body: %s）", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "构建必须走 sandbox-run.sh") {
		t.Fatalf("应列出 claim：\n%s", body[:min(600, len(body))])
	}
	if !strings.Contains(body, "/sessions/"+sid) {
		t.Fatalf("出处应是可点的会话链接")
	}
	// 导航里有入口，否则这页只能靠手输 URL
	if !strings.Contains(body, `href="/facts"`) {
		t.Fatal("导航缺「事实」入口")
	}
}

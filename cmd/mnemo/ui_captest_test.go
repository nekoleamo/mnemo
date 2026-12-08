package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 模型页「探活」的用例（方案 mnemo-GUI-外部调用与长任务-方案.md §3）。
//
// 探活是界面上**唯一一个点下去就真发网络请求**的动作，所以这组用例除了功能，
// 还要钉两条安全/体验底线：
//   - 页面不能被吊住（3 s 上限，超时就必须回来，且结果是"失败"而不是 500）；
//   - 结果落 meta（重启界面后"上次探活怎么了"还在），而不是塞进 URL 回显。

// testCapTestPing 起一个假的 embedding 服务：/v1/models 回 200（探活只看这个）。
func testCapTestPing(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// capTestMeta 读某个能力的探活结果。
func capTestMeta(t *testing.T, dbPath, key string) capTestResult {
	t.Helper()
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()
	return loadCapTest(db, key)
}

// TestUICapTestConfirmPage 确认页要写明"会发什么请求、发到哪、多久"；未知能力 404。
func TestUICapTestConfirmPage(t *testing.T) {
	t.Setenv("MNEMO_TIER", "pro")
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/model/test/vector-embed/confirm", uiTestHost)
	if rec.Code != http.StatusOK {
		t.Fatalf("确认页应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"探活", "发一次", "限时 3 秒", `action="/model/test/vector-embed"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("确认页缺 %q：\n%s", want, body)
		}
	}
	// 离线批处理能力：确认页要说清"不发模型请求"
	if rec := doUI(t, h, "GET", "/model/test/note-refine/confirm", uiTestHost); rec.Code != http.StatusOK {
		t.Fatalf("note-refine 确认页应 200，实际 %d", rec.Code)
	} else if !strings.Contains(rec.Body.String(), "不发模型请求") {
		t.Fatalf("note-refine 确认页应写明不发模型请求：\n%s", rec.Body.String())
	}
	if rec := doUI(t, h, "GET", "/model/test/乱写/confirm", uiTestHost); rec.Code != http.StatusNotFound {
		t.Fatalf("未知能力应 404，实际 %d", rec.Code)
	}
}

// TestUICapTestEmbeddingOK 探活成功：303 → meta 记 ok=true → 模型页显示 ✓ 与结果。
func TestUICapTestEmbeddingOK(t *testing.T) {
	t.Setenv("MNEMO_TIER", "pro")
	t.Setenv("MNEMO_EMBED_URL", "") // 别被外部环境钉住
	s := newTestUI(t)
	h := s.routes()
	srv := testCapTestPing(t)

	for k, v := range map[string]string{"embed_url": srv.URL, "embed_model": "test-embed"} {
		if rec := uiPost(t, h, "/model/set", s.token, url.Values{
			"key": {k}, "value": {v},
		}, nil); rec.Code != http.StatusSeeOther {
			t.Fatalf("设置 %s 应 303，实际 %d：%s", k, rec.Code, rec.Body.String())
		}
	}
	rec := uiPost(t, h, "/model/test/vector-embed", s.token, nil, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("探活应 303（结果进页面），实际 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "ok=cap-test") || strings.Contains(loc, "cap-test-fail") {
		t.Fatalf("成功应回执 cap-test，实际 %q", loc)
	}
	res := capTestMeta(t, s.dbPath, "vector-embed")
	if res.At == 0 || !res.OK || !strings.Contains(res.Msg, srv.URL) {
		t.Fatalf("meta 里应有一条成功结果（含地址），实际 %+v", res)
	}

	page := doUI(t, h, "GET", "/model", uiTestHost).Body.String()
	if !strings.Contains(page, "探活") || !strings.Contains(page, "✓") {
		t.Fatalf("模型页应显示上次探活结果：\n%s", page)
	}
	// 结果不该跑到 URL 里回显（M2 定的规矩）
	if strings.Contains(page, "?ok=cap-test&n=") {
		t.Fatal("结果应来自 meta，不是 query 回显")
	}
}

// TestUICapTestFailures 缺配置 → 失败但原因写清；不存在的端口 → 失败；两者都写 meta。
func TestUICapTestFailures(t *testing.T) {
	t.Setenv("MNEMO_TIER", "pro")
	t.Setenv("MNEMO_LLM_CMD", "")
	s := newTestUI(t)
	h := s.routes()

	// 1) 离线批处理：没配 llm_cmd
	rec := uiPost(t, h, "/model/test/note-refine", s.token, nil, nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "cap-test-fail") {
		t.Fatalf("没配 llm_cmd 应回执失败，实际 %d %q", rec.Code, loc)
	}
	res := capTestMeta(t, s.dbPath, "note-refine")
	if res.OK || !strings.Contains(res.Msg, "llm_cmd") {
		t.Fatalf("失败原因里要指向 llm_cmd，实际 %+v", res)
	}

	// 2) embedding：指向一个没人听的端口（连不上要立刻回，不能挂）
	if rec := uiPost(t, h, "/model/set", s.token, url.Values{
		"key": {"embed_url"}, "value": {"http://127.0.0.1:9"},
	}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("设置 embed_url 应 303，实际 %d", rec.Code)
	}
	t0 := time.Now()
	if rec := uiPost(t, h, "/model/test/vector-embed", s.token, nil, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("连不上也应 303（把原因写进页面），实际 %d：%s", rec.Code, rec.Body.String())
	}
	if d := time.Since(t0); d > 4*time.Second {
		t.Fatalf("探活失败也要在 3 s 上限内返回，实际花了 %s", d)
	}
	if res := capTestMeta(t, s.dbPath, "vector-embed"); res.OK || res.Msg == "" {
		t.Fatalf("失败结果也要落 meta（含原因），实际 %+v", res)
	}
}

// TestUICapTestTimeoutBounds 服务端不响应时，探活必须被 3 s 上限掐断（页面不被吊住）。
func TestUICapTestTimeoutBounds(t *testing.T) {
	if testing.Short() {
		t.Skip("要等 3 秒的上限")
	}
	t.Setenv("MNEMO_TIER", "pro")
	t.Setenv("MNEMO_EMBED_URL", "")
	s := newTestUI(t)
	h := s.routes()
	// 一个"收下连接但一个字节都不回"的服务：比 dial 失败更接近"服务卡住"的真实情况。
	// 不用 httptest 是因为它的 Close 会等 handler 跑完（那会把这条用例拖成 8 秒）。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				time.Sleep(10 * time.Second) // 客户端早就超时了；这里只是别立刻关
				c.Close()
			}(c)
		}
	}()

	if rec := uiPost(t, h, "/model/set", s.token, url.Values{
		"key": {"embed_url"}, "value": {"http://" + ln.Addr().String()},
	}, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("设置 embed_url 应 303，实际 %d", rec.Code)
	}
	t0 := time.Now()
	rec := uiPost(t, h, "/model/test/vector-embed", s.token, nil, nil)
	took := time.Since(t0)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("超时也要 303（结果进页面），实际 %d：%s", rec.Code, rec.Body.String())
	}
	if took > 4*time.Second {
		t.Fatalf("探活应被 %s 上限掐断，实际 %s", uiCapTestTimeout, took)
	}
	res := capTestMeta(t, s.dbPath, "vector-embed")
	if res.OK {
		t.Fatalf("卡住的服务不该算可用：%+v", res)
	}
	var raw map[string]any
	b, _ := json.Marshal(res)
	_ = json.Unmarshal(b, &raw)
	if _, ok := raw["msg"]; !ok {
		t.Fatalf("结果里要有原因：%s", b)
	}
}

// TestUICapTestNeedsCSRF 探活是写入口（要落 meta）：没有 CSRF token 一律 403。
func TestUICapTestNeedsCSRF(t *testing.T) {
	t.Setenv("MNEMO_TIER", "pro")
	s := newTestUI(t)
	h := s.routes()
	if rec := uiPost(t, h, "/model/test/vector-embed", "", nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("无 token 应 403，实际 %d", rec.Code)
	}
	if res := capTestMeta(t, s.dbPath, "vector-embed"); res.At != 0 {
		t.Fatalf("被拒的请求不该写 meta：%+v", res)
	}
}

// TestUICapTestTierGate base 档不允许探活（能力本身不可用，探活没有意义）。
func TestUICapTestTierGate(t *testing.T) {
	t.Setenv("MNEMO_TIER", "base")
	s := newTestUI(t)
	h := s.routes()
	rec := uiPost(t, h, "/model/test/vector-embed", s.token, nil, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("base 档应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if res := capTestMeta(t, s.dbPath, "vector-embed"); res.At != 0 {
		t.Fatalf("档位不足时不该写 meta：%+v", res)
	}
}

// TestUIMaintainConfirmSaysWhatItWillDo 「立即维护」的确认页必须把**会花钱/会跑长任务**的
// 那几步写出来（笔记改写、后台评测）。
//
// 这条以前是漏的：确认页只写"索引 → 派生层 → 文档增量 → 笔记候选"，
// 而 maintain 第 7 步会调用户配的 llm_cmd（花钱、几分钟）、第 7.5 步会后台跑评测。
// 确认页的价值就是"点下去之前知道会发生什么"。
func TestUIMaintainConfirmSaysWhatItWillDo(t *testing.T) {
	t.Setenv("MNEMO_LLM_CMD", "")
	t.Setenv("MNEMO_TIER", "")
	s := newTestUI(t)
	h := s.routes()

	// 1) base 档、能力全关：不该出现"笔记改写"
	body := doUI(t, h, "GET", "/maintain/confirm", uiTestHost).Body.String()
	if strings.Contains(body, "笔记改写") {
		t.Fatalf("没开能力时确认页不该写笔记改写：\n%s", body)
	}

	// 2) pro + 开启能力 + 配了 llm_cmd：必须写明"会调用批处理命令"
	t.Setenv("MNEMO_TIER", "pro")
	db, err := store.Open(s.dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := modelcfg.SetEnabled(db, "note-refine", true); err != nil {
		t.Fatalf("开能力: %v", err)
	}
	if err := db.MetaSet("llm_cmd", "echo {in} {out}"); err != nil {
		t.Fatalf("配 llm_cmd: %v", err)
	}
	db.Close()

	body = doUI(t, h, "GET", "/maintain/confirm", uiTestHost).Body.String()
	for _, want := range []string{"笔记改写", "会调用你配的批处理命令", "可能花模型额度"} {
		if !strings.Contains(body, want) {
			t.Fatalf("开了能力后确认页缺 %q：\n%s", want, body)
		}
	}

	// 3) 开了但没配命令：说清楚这一步会跳过（而不是让它悄悄什么都不做）
	db2, err := store.Open(s.dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := db2.MetaSet("llm_cmd", ""); err != nil {
		t.Fatalf("清 llm_cmd: %v", err)
	}
	db2.Close()
	body = doUI(t, h, "GET", "/maintain/confirm", uiTestHost).Body.String()
	if !strings.Contains(body, "没配 llm_cmd") {
		t.Fatalf("缺配置时应说会跳过：\n%s", body)
	}

	// 4) 登记了定期评测且从没跑过 → 写明"后台跑一次 bench eval"
	setPath := filepath.Join(t.TempDir(), "needles.jsonl")
	if err := os.WriteFile(setPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "bench", "schedule", "--db", s.dbPath, "--set", setPath); err != nil {
		t.Fatalf("bench schedule: %v\n%s", err, out)
	}
	body = doUI(t, h, "GET", "/maintain/confirm", uiTestHost).Body.String()
	// 文案随多集登记改了：现在要说清"到期几套、按顺序跑"（以前只可能有一套）。
	// 只查两个子串太弱 —— 把套数或集名整个删掉照样通过（2026-12-08 审查），
	// 所以这里连套数与集 basename 一起断言。
	for _, want := range []string{"评测到期", "后台按顺序跑", "1 套", filepath.Base(setPath)} {
		if !strings.Contains(body, want) {
			t.Fatalf("登记了定期评测的确认页应含 %q（套数/集名缺失就是退化了）：\n%s", want, body)
		}
	}
}

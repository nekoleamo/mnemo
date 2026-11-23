package main

import (
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// M3 召回调试台（/recall 与 /api/recall）的用例。
//
// 这一批只钉四件事，别的都别管：
//  1. 字段名与 `recall --json` 一致（契约测试 —— 界面/脚本看到的是同一份数字）；
//  2. 空查询只画表单，不去读库；
//  3. 参数夹逼有人话提示（limit/snippet 不静默改）；
//  4. 调试台的查询不落 query_log（统计里只该有"用户真的问过什么"）。

// TestUIRecallFormOnly 空查询：200 + 表单，且不触发召回（Ran=false、hits 是空数组不是 null）。
func TestUIRecallFormOnly(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/recall", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("/recall 应 200，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"召回调试台", `name="q"`, "输入一句查询"} {
		if !strings.Contains(body, want) {
			t.Fatalf("页面缺 %q:\n%s", want, body)
		}
	}

	rec = doUI(t, h, "GET", "/api/recall", uiTestHost)
	var vm uiRecall
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/recall 不是 JSON: %v\n%s", err, rec.Body.String())
	}
	if vm.Ran {
		t.Fatal("空查询不该真的召回（Ran 应为 false）")
	}
	if vm.Hits == nil {
		t.Fatal("hits 应是 []，不能是 null（脚本要能直接 range）")
	}
	if vm.Tier == "" || vm.DocTail == "" {
		t.Fatalf("档位/尾部状态要一并给出：tier=%q doc_tail=%q", vm.Tier, vm.DocTail)
	}
}

// TestAPIRecallMatchesRecallJSON JSON 契约：/api/recall 里必须有 `recall --json` 的每个键。
//
// 为什么要这条：界面另起一套字段名（比如 q 而不是 query）看着无害，但脚本/文档里
// 的 `recall --json` 口径就分家了 —— 这正是"界面一套、CLI 一套"的起点。
func TestAPIRecallMatchesRecallJSON(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/api/recall?q="+urlQuery("沙箱"), uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("api/recall 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("api/recall 不是 JSON: %v", err)
	}

	out, err := runCLI(t, "recall", "沙箱", "--json", "--db", s.dbPath)
	if err != nil {
		t.Fatalf("recall --json: %v\n%s", err, out)
	}
	var cli map[string]any
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &cli); err != nil {
		t.Fatalf("CLI 输出不是 JSON: %v\n%s", err, out)
	}
	for k := range cli {
		if _, ok := got[k]; !ok {
			t.Fatalf("api/recall 缺 CLI 有的键 %q（现有：%v）", k, keysOf(got))
		}
	}
	// 命中非空时，hits 里那条的结构也得是 recall --json 的 Hit（lanes/matches/event）。
	hits, _ := got["hits"].([]any)
	if len(hits) == 0 {
		t.Fatalf("fixture 里「沙箱」应该有命中：%s", rec.Body.String())
	}
	hit, _ := hits[0].(map[string]any)
	ev, _ := hit["event"].(map[string]any)
	for _, k := range []string{"session_id", "score", "matches", "lanes"} {
		if _, ok := hit[k]; !ok {
			t.Fatalf("hits[0] 缺 %q：%v", k, hit)
		}
	}
	for _, k := range []string{"event_id", "role", "kind", "text"} {
		if _, ok := ev[k]; !ok {
			t.Fatalf("hits[0].event 缺 %q：%v", k, ev)
		}
	}
}

// TestUIRecallHitsLink 命中行要能点进会话、点进事件全文（且事件全文那条路由真的通）。
func TestUIRecallHitsLink(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/recall?q="+urlQuery("沙箱"), uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("/recall 应 200，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	sid := "01cli0000-aaaa-bbbb-cccc-dddddddddddd"
	if !strings.Contains(body, "/sessions/"+sid) {
		t.Fatalf("命中行缺会话链接 %s:\n%s", sid, body)
	}
	if !strings.Contains(body, "/events/") {
		t.Fatalf("命中行缺「读全文」链接:\n%s", body)
	}
	// 候选路与耗时这类"为什么排成这样"的数字必须在页面上
	if !strings.Contains(body, "候选路") || !strings.Contains(body, "ms") {
		t.Fatalf("页面缺候选/耗时：\n%s", body)
	}
}

// TestUIRecallClampsParams limit/snippet 超界要夹住并给提示；坏值走默认、不出提示。
func TestUIRecallClampsParams(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()

	rec := doUI(t, h, "GET", "/api/recall?q="+urlQuery("沙箱")+"&limit=9999&snippet=999999", uiTestHost)
	var vm uiRecall
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/recall 不是 JSON: %v", err)
	}
	if vm.Limit != uiRecallMaxLimit || vm.Snippet != uiRecallMaxSnip {
		t.Fatalf("超界参数应夹到 %d/%d，实际 %d/%d", uiRecallMaxLimit, uiRecallMaxSnip, vm.Limit, vm.Snippet)
	}
	if vm.Notice == "" {
		t.Fatal("夹过参数就该说一句，别静默改用户给的数")
	}

	rec = doUI(t, h, "GET", "/api/recall?q="+urlQuery("沙箱")+"&limit=abc&snippet=0", uiTestHost)
	vm = uiRecall{}
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/recall 不是 JSON: %v", err)
	}
	def := retrieve.DefaultOptions()
	if vm.Limit != def.Limit || vm.Snippet != def.Snippet {
		t.Fatalf("坏值应回默认 %d/%d，实际 %d/%d", def.Limit, def.Snippet, vm.Limit, vm.Snippet)
	}
	if vm.Notice != "" {
		t.Fatalf("没夹参数就不该有提示，实际 %q", vm.Notice)
	}
}

// TestUIRecallDoesNotWriteQueryLog 调试台不写 query_log。
//
// 这里故意用**可写**连接起界面：只读连接上 LogQuery 本来就会返回 ErrReadOnly，
// 那样"不写库"是巧合而不是选择。用写连接才能证明 opt.NoLog 真的传进去了。
func TestUIRecallDoesNotWriteQueryLog(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	s, err := newUIServer(db)
	if err != nil {
		t.Fatalf("newUIServer: %v", err)
	}
	h := s.routes()

	if rec := doUI(t, h, "GET", "/recall?q="+urlQuery("沙箱"), uiTestHost); rec.Code != 200 {
		t.Fatalf("/recall 应 200，实际 %d", rec.Code)
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM query_log`).Scan(&n); err != nil {
		t.Fatalf("count query_log: %v", err)
	}
	if n != 0 {
		t.Fatalf("调试台的查询写进了 query_log（%d 条）：反馈统计会被试问污染", n)
	}
}

// TestUIRecallTierAndTailFrom 档位/尾部状态要带来源（进程被环境变量钉住时要说清楚）。
func TestUIRecallTierAndTailFrom(t *testing.T) {
	t.Setenv("MNEMO_TIER", "pro")
	t.Setenv("MNEMO_DOC_TAIL", "0")
	s := newTestUI(t)

	rec := doUI(t, s.routes(), "GET", "/api/recall?q="+urlQuery("沙箱"), uiTestHost)
	var vm uiRecall
	if err := json.Unmarshal(rec.Body.Bytes(), &vm); err != nil {
		t.Fatalf("api/recall 不是 JSON: %v", err)
	}
	if vm.Tier != "pro" {
		t.Fatalf("MNEMO_TIER=pro 时档位应显示 pro，实际 %q", vm.Tier)
	}
	if !strings.Contains(vm.TierFrom, "MNEMO_TIER") {
		t.Fatalf("档位来源应指向环境变量，实际 %q", vm.TierFrom)
	}
	if vm.DocTail != "关" {
		t.Fatalf("MNEMO_DOC_TAIL=0 时尾部应显示关，实际 %q", vm.DocTail)
	}
	if !strings.Contains(vm.DocFrom, "MNEMO_DOC_TAIL") {
		t.Fatalf("尾部来源应指向环境变量，实际 %q", vm.DocFrom)
	}
}

// TestPinUIEnv --tier/--doc-tail 钉的是进程环境变量（起服务前一次），坏值直接报错。
func TestPinUIEnv(t *testing.T) {
	t.Setenv("MNEMO_TIER", uiTestHost)
	t.Setenv("MNEMO_DOC_TAIL", uiTestHost)

	if err := pinUIEnv("Pro", "off"); err != nil {
		t.Fatalf("pinUIEnv(Pro, off): %v", err)
	}
	if got := os.Getenv("MNEMO_TIER"); got != "pro" {
		t.Fatalf("MNEMO_TIER 应是 pro，实际 %q", got)
	}
	if got := os.Getenv("MNEMO_DOC_TAIL"); got != "0" {
		t.Fatalf("MNEMO_DOC_TAIL 应是 0，实际 %q", got)
	}
	// 空值 = 不改（别把用户终端里已有的 MNEMO_TIER 抹掉）
	if err := pinUIEnv("", ""); err != nil {
		t.Fatalf("pinUIEnv 空值: %v", err)
	}
	if os.Getenv("MNEMO_TIER") != "pro" {
		t.Fatal("空 --tier 不该改已有环境变量")
	}
	if err := pinUIEnv("prox", ""); err == nil {
		t.Fatal("--tier=prox 应报错")
	}
	if err := pinUIEnv("", "maybe"); err == nil {
		t.Fatal("--doc-tail=maybe 应报错")
	}
}

// uiTestHost 模拟浏览器从本机打开（Host 头必须是回环地址，否则 guard 回 421）。
const uiTestHost = "127.0.0.1:18400"

// urlQuery 把测试用的中文查询编成 URL query（避免每个用例手写 %E6…）。
func urlQuery(s string) string { return url.QueryEscape(strings.TrimSpace(s)) }

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestUIRecallRowPseudoSessions 召回结果里混着伪会话（note:/page:/doc:），链接不能拼错。
//
// 三种伪会话的 Event.EventID 都是 0：按"有 event 就拼 /sessions/"的写法会造出
// 必 404 的链接（`/sessions/note:1`）—— 一条死链比没有链接更糟。
func TestUIRecallRowPseudoSessions(t *testing.T) {
	real := uiRecallRow(1, retrieve.Hit{SessionID: "01abc", Event: retrieve.EventHit{EventID: 42}})
	if real.Href != "/sessions/01abc" || real.FullHref != "/sessions/01abc/events/42" {
		t.Fatalf("真实会话的链接不对：%+v", real)
	}

	page := uiRecallRow(2, retrieve.Hit{SessionID: "page:7", Event: retrieve.EventHit{Kind: "page"}})
	if page.Href != "/pages/7" {
		t.Fatalf("页命中应链到 /pages/7，实际 %q", page.Href)
	}
	if page.FullHref != "" {
		t.Fatalf("页命中不该有事件全文链接，实际 %q", page.FullHref)
	}

	note := uiRecallRow(3, retrieve.Hit{SessionID: "note:7", Event: retrieve.EventHit{Kind: "note"}})
	if note.Href != "" || note.FullHref != "" {
		t.Fatalf("笔记没有详情页，不该给链接：%+v", note)
	}

	doc := uiRecallRow(4, retrieve.Hit{SessionID: "doc:7", Tail: true, Event: retrieve.EventHit{Kind: "doc"}})
	if doc.Href != "" || doc.FullHref != "" {
		t.Fatalf("文档尾部不该给链接：%+v", doc)
	}
	if doc.When != "" {
		t.Fatalf("文档尾部没有开始时间，When 应为空（agoText(0) 会说「从未」）：%q", doc.When)
	}
}

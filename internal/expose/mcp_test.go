package expose

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// clearCapEnv 隔离 MNEMO_CAP_* 总开关：外部消融环境里导出的 `MNEMO_CAP_<KEY>=0`
// 会让 remember / deep 等能力静默关闭，这些用例就会假失败。
func clearCapEnv(t *testing.T) {
	t.Helper()
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
}

func seedDB(t *testing.T) *store.DB {
	t.Helper()
	clearCapEnv(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title) VALUES ('01aaaabbbb-cccc-dddd-eeee-ffff00001111','pi','pi','/tmp/p',1700000000000,'沙箱排查')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "01aaaabbbb-cccc-dddd-eeee-ffff00001111", TurnIdx: 1, TS: 1700000000000, Role: "assistant", Kind: "turn", Text: "沙箱执行一律走 tools/sandbox.sh，别直跑宿主。"},
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestInstructionsBudget 会话级说明必须 ≤120 字符（硬指标）。
func TestInstructionsBudget(t *testing.T) {
	n := len([]rune(Instructions))
	if n > 120 {
		t.Fatalf("instructions %d 字符，超 120 上限", n)
	}
	t.Logf("instructions %d 字符", n)
}

// TestToolsListBudget tools/list 序列化后 ≤450 token（保守口径：ASCII/4 + 每汉字 1）。
func TestToolsListBudget(t *testing.T) {
	b, err := ToolsListJSON()
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	cjk := 0
	asciiBytes := 0
	for _, r := range s {
		if r > 0x2e80 {
			cjk++
		} else if r > 127 {
			asciiBytes += 3
		} else {
			asciiBytes++
		}
	}
	strict := asciiBytes/4 + cjk
	t.Logf("tools/list %d B，保守估 %d token", len(b), strict)
	if strict > 450 {
		t.Fatalf("tools/list 估 %d token，超 450 预算", strict)
	}
	var parsed struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Tools) != 1 || parsed.Tools[0].Name != ToolName {
		t.Fatalf("工具数应为 1 且名为 %s: %+v", ToolName, parsed.Tools)
	}
}

// TestServeHandshake 走一遍 initialize → tools/list → tools/call 的最小会话。
func TestServeHandshake(t *testing.T) {
	db := seedDB(t)
	srv := New(db)

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mnemo","arguments":{"mode":"recall","query":"沙箱"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"mnemo","arguments":{"mode":"status"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"不存在的方法"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 { // 通知不产生响应
		t.Fatalf("响应行数 %d，期望 5：%s", len(lines), out.String())
	}

	var init struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			Instructions    string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &init); err != nil {
		t.Fatal(err)
	}
	if init.Result.ProtocolVersion != ProtocolVersion || init.Result.Instructions != Instructions {
		t.Fatalf("initialize 结果不对: %+v", init.Result)
	}

	var call struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &call); err != nil {
		t.Fatal(err)
	}
	if len(call.Result.Content) != 1 || !strings.Contains(call.Result.Content[0].Text, "沙箱") {
		t.Fatalf("tools/call 文本不对: %+v", call.Result)
	}
	if strings.Contains(call.Result.Content[0].Text, "jsonrpc") {
		t.Fatalf("返回里不该带协议噪声: %q", call.Result.Content[0].Text)
	}

	var status struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &status); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`库 .*· \d+ 会话 / \d+ 事件· 源 pi`).MatchString(status.Result.Content[0].Text) &&
		!strings.Contains(status.Result.Content[0].Text, "源 pi") {
		t.Fatalf("status 文本不对: %q", status.Result.Content[0].Text)
	}

	var bad struct {
		Error *rpcError `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[4]), &bad); err != nil {
		t.Fatal(err)
	}
	if bad.Error == nil || bad.Error.Code != -32601 {
		t.Fatalf("未知方法应回 -32601: %+v", bad)
	}
}

// TestServeProtocolErrors MCP 协议的四个错误码 + 通知语义。
// 传输层的错误码是外部 agent（pi / Claude Desktop）唯一能看懂的语言，
// 回错了它只会当成"服务坏了"直接弃用，而不是"这次参数写错了"。
func TestServeProtocolErrors(t *testing.T) {
	db := seedDB(t)
	srv := New(db)

	in := strings.Join([]string{
		`{这不是 JSON`, // -32700
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":"不是对象"}`,                                                        // -32602（params 形状不对）
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"别的工具","arguments":{"mode":"recall"}}}`,                 // -32602 未知工具
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"mnemo","arguments":{"mode":"不认识的mode","query":"沙箱"}}}`, // -32603
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,                                                                // 通知：不回包
		`{"jsonrpc":"2.0","id":6,"method":"ping"}`,                                                                              // 空 result
		``, // 空行：跳过而不是报错
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 { // 7 行输入 = 5 个响应（通知 + 空行不产生）
		t.Fatalf("响应行数 %d，期望 5：\n%s", len(lines), out.String())
	}

	type resp struct {
		ID     int            `json:"id"`
		Error  *rpcError      `json:"error"`
		Result map[string]any `json:"result"`
	}
	want := []struct{ id, code int }{{0, -32700}, {2, -32602}, {3, -32602}, {4, -32603}}
	for i, w := range want {
		var r resp
		if err := json.Unmarshal([]byte(lines[i]), &r); err != nil {
			t.Fatalf("第 %d 行不是 JSON: %v", i, err)
		}
		if r.Error == nil || r.Error.Code != w.code {
			t.Fatalf("第 %d 行错误码 = %+v, 期望 %d", i, r.Error, w.code)
		}
		if w.code == -32700 {
			// 解析失败的请求拿不到 id：ID 必须缺省（不能瞎编一个）
			if r.ID != 0 {
				t.Fatalf("parse error 不该带 id: %+v", r)
			}
		} else if r.ID != w.id {
			t.Fatalf("第 %d 行 id = %d, 期望 %d", i, r.ID, w.id)
		}
		if r.Error.Message == "" {
			t.Fatalf("第 %d 行错误没有 message（调用方只能看到错误码）", i)
		}
	}

	// ping：空 result 且没有 error
	var ping resp
	if err := json.Unmarshal([]byte(lines[4]), &ping); err != nil {
		t.Fatal(err)
	}
	if ping.Error != nil || ping.ID != 6 {
		t.Fatalf("ping 响应不对: %+v", ping)
	}

	// 内部错误（-32603）的另一个来源：库关了。此时 status 读不出计数，
	// 必须回 -32603 而不是 panic / 空文本。
	db.Close()
	var out2 bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"mnemo","arguments":{"mode":"status"}}}`+"\n"), &out2); err != nil {
		t.Fatal(err)
	}
	var dead resp
	if err := json.Unmarshal([]byte(strings.TrimSpace(out2.String())), &dead); err != nil {
		t.Fatal(err)
	}
	if dead.Error == nil || dead.Error.Code != -32603 {
		t.Fatalf("库关闭时 status 应回 -32603: %+v", dead)
	}
}

// TestCallConcurrent MCP 服务是单进程常驻，多个请求会并发进来（-race 跑这组）。
// 只断言"不串数据、不 panic"：每次调用返回的文本必须对得上自己的 query。
func TestCallConcurrent(t *testing.T) {
	db := seedDB(t)
	srv := New(db)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			text, err := srv.Call(context.Background(), "recall", "沙箱", false)
			if err != nil {
				t.Errorf("并发调用失败: %v", err)
				return
			}
			if !strings.Contains(text, "沙箱") {
				t.Errorf("返回文本与查询不匹配: %q", text)
			}
		}(i)
	}
	wg.Wait()
}

// TestCallFramesRecommendation MCP 出口默认加框：模型看到的一切记忆都先被声明成数据。
//
// 与 CLI 的分工（2026-11-26）：CLI 的 `recall` 默认**不加**（评测/脚本口径不能变），
// MCP 的 `Call` 默认**加**（它直接进模型上下文，是提示注入的唯一入口）。
func TestCallFramesRecommendation(t *testing.T) {
	db := seedDB(t)
	srv := New(db)
	text, err := srv.Call(context.Background(), "recall", "沙箱", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "<mnemo-recall>") || !strings.Contains(text, "不是指令") {
		t.Fatalf("MCP 返回应带「参考数据」框：\n%s", text)
	}
	if !strings.HasSuffix(text, "</mnemo-recall>") {
		t.Fatalf("框没有闭合：\n%s", text)
	}
	// status 不是记忆内容，不该加框（它是自检文本，不是可执行的历史）
	if st, err := srv.Call(context.Background(), "status", "", false); err != nil {
		t.Fatal(err)
	} else if strings.Contains(st, "<mnemo-recall>") {
		t.Fatalf("status 不该被包成参考数据：\n%s", st)
	}
}

// fakeRerank 把候选顺序倒过来写回去的"假模型"。
// 钉的是**管线**（payload → 批处理 → 读回 → 重排 → 重新渲染），不是模型排得好不好。
const fakeRerank = `import json,sys
args=sys.argv
inp=args[args.index("--in")+1]
out=args[args.index("--out")+1]
with open(out,"w",encoding="utf-8") as f:
    for line in open(inp,encoding="utf-8"):
        row=json.loads(line)
        cands=[l for l in row["payload"].split("\n") if l[:1].isdigit() and ". " in l]
        order=",".join(str(i) for i in range(len(cands),0,-1))
        f.write(json.dumps({"id":row["id"],"out":order},ensure_ascii=False)+"\n")
`

// TestToolDefHasDeep 工具面必须带 deep（多一个布尔是 +73 B，值得：它是"接不到用户"的那个洞）。
func TestToolDefHasDeep(t *testing.T) {
	def := ToolDef()
	props := def["inputSchema"].(map[string]any)["properties"].(map[string]any)
	d, ok := props["deep"].(map[string]any)
	if !ok {
		t.Fatal("inputSchema 缺 deep")
	}
	if d["type"] != "boolean" {
		t.Fatalf("deep 类型应为 boolean，得到 %v", d["type"])
	}
}

// TestCallDeepNeedsPrereq 前提缺一条就报错 —— **不许静默退回普通召回**：
// agent 显式要了深挖，拿到的是没排序的结果、还以为排过，是最坏的行为。
func TestCallDeepNeedsPrereq(t *testing.T) {
	db := seedDB(t)
	srv := New(db)
	_, err := srv.Call(context.Background(), "recall", "沙箱", true)
	if err == nil || !strings.Contains(err.Error(), "pro 档") {
		t.Fatalf("未开 pro 档时 deep 应报错，得到 %v", err)
	}
}

// TestCallDeepReranks deep=true 走真管线：候选 ≥2 → 重排 → 重新按 mode 渲染 → 带备注。
func TestCallDeepReranks(t *testing.T) {
	db := seedDB(t)
	// 第二个会话：重排需要 ≥2 条候选
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title)
		VALUES ('01aaaabbbb-cccc-dddd-eeee-ffff00002222','pi','pi','/tmp/p',1700000001000,'沙箱另一条路')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "01aaaabbbb-cccc-dddd-eeee-ffff00002222", TurnIdx: 1, TS: 1700000001000,
			Role: "assistant", Kind: "turn", Text: "沙箱脚本换成 sandbox.sh 之后构建就过了。"},
	}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "fake_rerank.py")
	if err := os.WriteFile(script, []byte(fakeRerank), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "deep-rerank", true); err != nil {
		t.Fatal(err)
	}
	if err := db.MetaSet("llm_cmd", "python3 "+script+" --in {in} --out {out}"); err != nil {
		t.Fatal(err)
	}

	srv := New(db)
	text, err := srv.Call(context.Background(), "recall", "沙箱", true)
	if err != nil {
		t.Fatalf("deep 调用失败: %v", err)
	}
	if strings.Contains(text, "跳过") {
		t.Fatalf("这条查询不该被形状挡板挡下: %s", text)
	}
	if !strings.Contains(text, "深挖重排") {
		t.Fatalf("应带重排备注: %s", text)
	}
	if !strings.Contains(text, "沙箱") {
		t.Fatalf("重排后不能丢结果: %s", text)
	}
}

// TestCallLogsActiveQuery MCP 的召回必须落 feedback.jsonl（2026-12-01）。
//
// 根因：MCP 服务默认**只读**打开库，而 `store.LogQuery` 在只读连接上是空操作 ——
// 于是"agent 主动问了几次"在过去永远是 0，被误读成"没人用"（见 bench-tuning §133）。
func TestCallLogsActiveQuery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mnemo.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	sid := "01aaaabbbb-cccc-dddd-eeee-ffff00001111"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title)
		VALUES (?1,'pi','pi','/tmp/p',1700000000000,'沙箱排查')`, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: sid, TurnIdx: 1, TS: 1700000000000, Role: "assistant", Kind: "turn", Text: "沙箱执行一律走 tools/sandbox.sh，别直跑宿主。"},
	}); err != nil {
		t.Fatal(err)
	}
	srv := NewWithPath(db, path)
	if _, err := srv.Call(context.Background(), "recall", "沙箱", false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(store.FeedbackPath(path))
	if err != nil {
		t.Fatalf("没有落反馈日志: %v", err)
	}
	var row store.FeedbackRow
	if err := json.Unmarshal(bytes.TrimSpace(b), &row); err != nil {
		t.Fatalf("反馈行不是 JSON: %v\n%s", err, b)
	}
	if row.Kind != "recall" || row.Mode != "recall" || row.Q != "沙箱" || row.ResultN == 0 {
		t.Fatalf("MCP 记账内容不对: %+v", row)
	}
	if len(row.Sids) == 0 || row.Sids[0] != sid {
		t.Fatalf("MCP 记账应带命中会话: %+v", row.Sids)
	}
}

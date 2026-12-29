package expose

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// rememberDB 一个 pro 档的测试库（写回只在 pro 档开放）。
func rememberDB(t *testing.T) *store.DB {
	t.Helper()
	db := seedDB(t)
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestRememberWritesPendingNote 写回落地形态：kind=fact、state=pending、带来源会话、带 via=mcp 标记。
//
// 为什么必须是 pending：agent 一次误判就会把自己造的记忆当成"历史证据"再读回来，
// 自我强化没有尽头 —— 所以模型写的结论一律等人确认。
func TestRememberWritesPendingNote(t *testing.T) {
	db := rememberDB(t)
	s := New(db)
	t.Setenv("MNEMO_SESSION", "01aaaabbbb-cccc-dddd-eeee-ffff00001111")
	text, err := s.Call(context.Background(), "remember", "构建必须走 local/sandbox-run.sh", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "已记下") || !strings.Contains(text, "pending") {
		t.Fatalf("回执应说清落成了 pending：%q", text)
	}
	notes, err := db.ListNotes("", "", "pending", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 {
		t.Fatalf("应有 1 条 pending 笔记：%+v", notes)
	}
	n := notes[0]
	if n.Kind != "fact" || n.SourceSession != "01aaaabbbb-cccc-dddd-eeee-ffff00001111" {
		t.Fatalf("kind=fact 且必须带来源会话：%+v", n)
	}
	if !strings.Contains(n.Tags, `"via":"mcp"`) {
		t.Fatalf("应标上 via=mcp：%q", n.Tags)
	}
	// accepted 的笔记里不该出现它（pending 不进召回）
	if acc, _ := db.ListNotes("", "", "accepted", 10); len(acc) != 0 {
		t.Fatalf("pending 之前不该被当成 accepted：%+v", acc)
	}
	// 同一条结论写两次：第二次不新增
	text, err = s.Call(context.Background(), "remember", "构建必须走 local/sandbox-run.sh", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "已经记过") {
		t.Fatalf("重复结论应跳过：%q", text)
	}
	if all, _ := db.ListNotes("", "", "", 10); len(all) != 1 {
		t.Fatalf("重复写不该新增：%+v", all)
	}
}

// TestRememberRequiresSession 没有来源会话就拒写（凭空出现的记忆没人能查）。
func TestRememberRequiresSession(t *testing.T) {
	db := rememberDB(t)
	s := New(db)
	// 测试进程本身可能带着 PI_SESSION_ID，两个都清掉
	t.Setenv("MNEMO_SESSION", "")
	t.Setenv("PI_SESSION_ID", "")
	_, err := s.Call(context.Background(), "remember", "没有来源会话的结论", false)
	if err == nil || !strings.Contains(err.Error(), "来源会话") {
		t.Fatalf("没有来源会话应拒写：%v", err)
	}
	if all, _ := db.ListNotes("", "", "", 10); len(all) != 0 {
		t.Fatalf("拒写时不该落库：%+v", all)
	}
}

// TestRememberRefusesUnexpandedPlaceholder harness 没展开 ${VAR} 时也不能写
// （否则库里会出现 source_session='${PI_SESSION_ID}' 这种"看着有主其实没有"的记忆）。
func TestRememberRefusesUnexpandedPlaceholder(t *testing.T) {
	db := rememberDB(t)
	s := New(db)
	t.Setenv("MNEMO_SESSION", "${PI_SESSION_ID}")
	t.Setenv("PI_SESSION_ID", "")
	if _, err := s.Call(context.Background(), "remember", "占位符不该当会话 id", false); err == nil {
		t.Fatal("未展开的占位符应被当成没有来源会话")
	}
}

// TestRememberFallsBackToPiSession pi 原生的 PI_SESSION_ID 也算来源会话。
func TestRememberFallsBackToPiSession(t *testing.T) {
	db := rememberDB(t)
	s := New(db)
	t.Setenv("MNEMO_SESSION", "")
	t.Setenv("PI_SESSION_ID", "01aaaabbbb-cccc-dddd-eeee-ffff00001111")
	if _, err := s.Call(context.Background(), "remember", "构建走 sandbox-run.sh", false); err != nil {
		t.Fatalf("PI_SESSION_ID 应被接受：%v", err)
	}
}

// TestRememberBaseTierRefused base 档只读：写回是记忆变更，属于 pro 的写路径。
func TestRememberBaseTierRefused(t *testing.T) {
	db := seedDB(t) // fixture 默认 base
	s := New(db)
	t.Setenv("MNEMO_SESSION", "01aaaabbbb-cccc-dddd-eeee-ffff00001111")
	t.Setenv("MNEMO_TIER", "") // 别让外部环境变量把档位抬上去
	_, err := s.Call(context.Background(), "remember", "base 档不该写进去", false)
	if err == nil || !strings.Contains(err.Error(), "pro") {
		t.Fatalf("base 档应拒绝：%v", err)
	}
	if all, _ := db.ListNotes("", "", "", 10); len(all) != 0 {
		t.Fatalf("base 档拒写时不该落库：%+v", all)
	}
}

// TestRememberRejectsOverlong 长结论不静默截断（截断的记忆比没有更危险）。
func TestRememberRejectsOverlong(t *testing.T) {
	db := rememberDB(t)
	s := New(db)
	t.Setenv("MNEMO_SESSION", "01aaaabbbb-cccc-dddd-eeee-ffff00001111")
	long := strings.Repeat("很长的结论", 100)
	_, err := s.Call(context.Background(), "remember", long, false)
	if err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("超长应拒绝：%v", err)
	}
}

// TestToolsListGrowthBudget tools/list 的增长预算：基线 620 B，remember 只准 +60 B。
//
// 为什么钉死：工具面每轮都进提示，多一个属性就是永恒成本。所以 remember 复用 query 字段，
// 没加新属性 —— 这条测试就是那个决定的守卫。
func TestToolsListGrowthBudget(t *testing.T) {
	b, err := ToolsListJSON()
	if err != nil {
		t.Fatal(err)
	}
	const baseline, budget = 620, 60
	if len(b) > baseline+budget {
		t.Fatalf("tools/list %d B，超基线 %d + %d 预算", len(b), baseline, budget)
	}
	if !strings.Contains(string(b), `"remember"`) {
		t.Fatalf("remember 必须在 mode enum 里：%s", b)
	}
	t.Logf("tools/list %d B（基线 %d，预算 +%d）", len(b), baseline, budget)
}

// TestServeRememberOverRPC 走一遍真实的 MCP 报文（tools/call + mode=remember），
// 确认写回这条路在协议层也是通的（不只是 Call 函数能过）。
func TestServeRememberOverRPC(t *testing.T) {
	db := rememberDB(t)
	t.Setenv("MNEMO_SESSION", "01aaaabbbb-cccc-dddd-eeee-ffff00001111")
	srv := New(db)
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mnemo","arguments":{"mode":"remember","query":"部署改用 k3s 多副本"}}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("响应行数 %d，期望 2：%s", len(lines), out.String())
	}
	if !strings.Contains(lines[1], "已记下") {
		t.Fatalf("tools/call 回执不对：%s", lines[1])
	}
	notes, _ := db.ListNotes("", "", "pending", 5)
	if len(notes) != 1 || notes[0].Text != "部署改用 k3s 多副本" {
		t.Fatalf("笔记没落库：%+v", notes)
	}
}

// TestRememberThroughReadOnlyHandle MCP 常驻进程是**只读**打开的，写路径必须按需开一条写连接。
//
// 这条是端到端冒烟时真踩出来的：只读句柄直接调 AddNote 会 nil 解引用 panic（常驻进程里
// 等于整条记忆服务掉线）。现在 AddNote 对只读句柄返回 ErrReadOnly，expose 侧另开写连接。
func TestRememberThroughReadOnlyHandle(t *testing.T) {
	clearCapEnv(t)
	path := filepath.Join(t.TempDir(), "mnemo.db")
	seed, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	seed.Close()
	ro, err := store.OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if ro.Writable() {
		t.Fatal("前置：OpenRead 应该是只读句柄")
	}
	// 只读句柄直接写：必须报 ErrReadOnly，而不是 panic
	if _, err := ro.AddNote(store.Note{Text: "只读句柄不该能写"}); err != store.ErrReadOnly {
		t.Fatalf("只读句柄写笔记应报 ErrReadOnly，实际 %v", err)
	}
	s := NewWithPath(ro, path)
	defer s.Close()
	t.Setenv("MNEMO_SESSION", "01aaaabbbb-cccc-dddd-eeee-ffff00001111")
	if _, err := s.Call(context.Background(), "remember", "写连接按需打开", false); err != nil {
		t.Fatalf("按需开写连接后应能写：%v", err)
	}
	notes, err := ro.ListNotes("", "", "pending", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].Text != "写连接按需打开" {
		t.Fatalf("笔记应写进同一个库：%+v", notes)
	}
}

// TestRememberBoundaries 长度边界与协议层坏参数：不崩、给明确错误。
func TestRememberBoundaries(t *testing.T) {
	db := rememberDB(t)
	s := New(db)
	t.Setenv("MNEMO_SESSION", "01aaaabbbb-cccc-dddd-eeee-ffff00001111")
	// 正好 300 字：收；301 字：拒（不静默截断）
	ok300 := strings.Repeat("记", 300)
	if _, err := s.Call(context.Background(), "remember", ok300, false); err != nil {
		t.Fatalf("300 字应接受：%v", err)
	}
	over := strings.Repeat("记", 301)
	if _, err := s.Call(context.Background(), "remember", over, false); err == nil {
		t.Fatal("301 字应拒绝")
	}
	// 纯空白：拒
	if _, err := s.Call(context.Background(), "remember", "   \n\t ", false); err == nil {
		t.Fatal("空白应拒绝")
	}
}

// TestServeMalformedParams 协议层坏参数：返回 JSON-RPC 错误，不 panic、不写库。
func TestServeMalformedParams(t *testing.T) {
	db := rememberDB(t)
	srv := New(db)
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"mnemo","arguments":"不是对象"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"不存在的工具","arguments":{"mode":"remember","query":"x"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call"}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("三行请求应各有一个响应：\n%s", out.String())
	}
	for i, l := range lines {
		if !strings.Contains(l, `"error"`) {
			t.Fatalf("第 %d 条应回错误：%s", i+1, l)
		}
	}
	if notes, _ := db.ListNotes("", "", "", 5); len(notes) != 0 {
		t.Fatalf("坏参数不该写库：%+v", notes)
	}
}

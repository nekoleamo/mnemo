package work

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestQueryLogAndBrief 记账两个表 union 后按时间倒序；brief 的计数与最近会话要对得上。
func TestQueryLogAndBrief(t *testing.T) {
	db := newDB(t)
	now := time.Now().UnixMilli()
	for _, q := range []struct {
		ts   int64
		mode string
	}{{now - 3000, "recall"}, {now - 2000, "context"}, {now - 1000, "inject"}, {now - 500, "inject_skip"}} {
		if _, err := db.W().Exec(`INSERT INTO query_log(ts, mode, q, result_n, bytes, latency_ms)
			VALUES (?,?,?,?,?,?)`, q.ts, q.mode, "查询原文", 3, 800, 12); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.W().Exec(`INSERT INTO inject_log(session_id, ts, hook, bytes, items_json)
		VALUES ('s1', ?, 'session_start', 640, '[]')`, now); err != nil {
		t.Fatal(err)
	}

	rows, err := QueryLog(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("应有 4 条（query_log 3 条非 inject_skip + inject_log 1），实际 %d", len(rows))
	}
	modes := map[string]int{}
	for _, r := range rows {
		modes[r.Mode]++
	}
	if modes["recall"] != 1 || modes["context"] != 1 || modes["inject"] != 2 || modes["inject_skip"] != 0 {
		t.Fatalf("rows 的 mode 集合应为 recall×1/context×1/inject×2 且不含 inject_skip，得 %v", modes)
	}
	if rows[0].Mode != "inject" || rows[0].TS != now {
		t.Fatalf("应按时间倒序、inject 排最前：%+v", rows[0])
	}

	b, err := Brief(db, 3)
	if err != nil {
		t.Fatal(err)
	}
	if b.Sessions != 3 {
		t.Fatalf("会话数 = %d", b.Sessions)
	}
	// 召回次数不算 inject
	if b.TodayRecalls != 2 {
		t.Fatalf("今日召回应为 2（inject 不算召回），实际 %d", b.TodayRecalls)
	}
	if len(b.Recent) == 0 || b.Recent[0].Short == "" {
		t.Fatalf("最近会话不该为空：%+v", b.Recent)
	}
}

// TestShareAndContext 两个渲染器：share 只留 user/assistant 且打码；ctx 带 diff。
func TestShareAndContext(t *testing.T) {
	db := newDB(t)
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 0, TS: 100, Role: "user", Kind: "turn",
		Text: "我的 token 是 " + fakeKey() + " 帮我看看"})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 1, TS: 101, Role: "assistant", Kind: "turn",
		Text: "结论：换个写法"})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 2, TS: 102, Role: "assistant", Kind: "tool_call",
		ToolName: "edit", Path: "/tmp/demo/a.go",
		Text: `{"path":"/tmp/demo/a.go","edits":[{"oldText":"旧行","newText":"新行"}]}`})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 3, TS: 103, Role: "tool", Kind: "tool_result",
		Text: "命令输出不该出现在 share 里"})

	share, err := Share(db, "s1", 10, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(share, "## user") || !strings.Contains(share, "## assistant") {
		t.Fatalf("share 应只有 user/assistant 轮次：\n%s", share)
	}
	if strings.Contains(share, "命令输出不该出现") {
		t.Fatalf("share 不该包含 tool_result：\n%s", share)
	}
	if strings.Contains(share, fakeKey()) {
		t.Fatalf("share 必须打码凭据：\n%s", share)
	}

	ctxText, err := Context(db, "s1", 10, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ctxText, "```diff") || !strings.Contains(ctxText, "- 旧行") || !strings.Contains(ctxText, "+ 新行") {
		t.Fatalf("ctx 应带编辑的 diff：\n%s", ctxText)
	}
}

// TestRecapGroupsByProject 周总结按项目分组，并附上该会话产出的 commit。
func TestRecapGroupsByProject(t *testing.T) {
	db := newDB(t)
	now := time.Now().UnixMilli()
	// fixture 的会话是 2025 年建的，Recap 按 started_at 过滤 → 挪到今天
	if _, err := db.W().Exec(`UPDATE sessions SET started_at = ?1`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO cards(session_id, project, title, digest, keywords, text, text_bigram, ts, built_at)
		VALUES ('s1','/tmp/demo','标题','结论：A 方案可行','k','t','b',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO session_commits(session_id, sha, subject, ts, turn_idx) VALUES ('s1','abc1234','feat: x',?,3)`, now); err != nil {
		t.Fatal(err)
	}
	items, err := Recap(db, 7, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 {
		t.Fatal("应有周总结条目")
	}
	var found bool
	for _, it := range items {
		if it.SessionID == "s1" {
			found = true
			if !strings.Contains(it.Text, "A 方案可行") {
				t.Fatalf("应取卡里的 digest：%+v", it)
			}
			if it.Commits != "abc1234" {
				t.Fatalf("应附上 commit：%+v", it)
			}
		}
	}
	if !found {
		t.Fatalf("没找 s1：%+v", items)
	}
}

// TestFixAfterOnlyShellTools 错误之后只取"跑命令"的工具（问卷/编辑的载荷不是修复手段）。
func TestFixAfterOnlyShellTools(t *testing.T) {
	db := newDB(t)
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 0, TS: 100, Role: "assistant", Kind: "tool_result",
		Text: "Error: connection refused by server"})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 1, TS: 101, Role: "assistant", Kind: "tool_call",
		ToolName: "questionnaire", Text: `{"questions":[{"id":"q","prompt":"选一个"}]}`})
	addEvent(t, db, store.EventRow{SessionID: "s1", TurnIdx: 2, TS: 102, Role: "assistant", Kind: "tool_call",
		ToolName: "bash", Text: `{"command":"systemctl restart nginx"}`})
	// 错误之前跑的命令不算
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 0, TS: 99, Role: "assistant", Kind: "tool_call",
		ToolName: "bash", Text: `{"command":"echo before"}`})
	addEvent(t, db, store.EventRow{SessionID: "s2", TurnIdx: 1, TS: 100, Role: "assistant", Kind: "tool_result",
		Text: "Error: connection refused by server"})

	rows, sids, err := FixAfter(context.Background(), db, "connection refused", 5, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(sids) != 2 {
		t.Fatalf("应定位到 2 个会话：%v", sids)
	}
	if len(rows) != 1 || !strings.Contains(rows[0].Command, "systemctl restart nginx") {
		t.Fatalf("只应给出错误之后的 shell 命令：%+v", rows)
	}
	if _, _, err := FixAfter(context.Background(), db, "  ", 5, 5); err == nil {
		t.Fatal("空错误文本应报错")
	}
}

// TestResumeCommand harness → 命令的映射（pi/claude/codex + 未知）。
func TestResumeCommand(t *testing.T) {
	cases := []struct{ harness, want string }{
		{"pi", "cd /tmp/demo && pi --session 01abc"},
		{"claude", "cd /tmp/demo && claude --resume 01abc"},
		{"codex", "cd /tmp/demo && codex resume 01abc"},
		{"legacy-export", "# 未知 harness：legacy-export"},
	}
	for _, c := range cases {
		got := ResumeCommand(c.harness, "/tmp/demo", "01abc")
		if !strings.Contains(got, c.want) {
			t.Fatalf("%s → %q，期望含 %q", c.harness, got, c.want)
		}
	}
	// 路径带空格要加引号
	if got := ResumeCommand("pi", "/tmp/a b", "x"); !strings.Contains(got, "'/tmp/a b'") {
		t.Fatalf("含空格的路径要加引号：%q", got)
	}
}

// TestBlameMapsCommitToSession 行级归因：git blame 拿 commit，再回查 session_commits。
func TestBlameMapsCommitToSession(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("没有 git")
	}
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = repo
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "feat: 加 A")

	db := newDB(t)
	sha := strings.TrimSpace(func() string {
		c := exec.Command("git", "rev-parse", "HEAD")
		c.Dir = repo
		out, _ := c.Output()
		return string(out)
	}())
	if _, err := db.W().Exec(`INSERT INTO session_commits(session_id, sha, subject, ts, turn_idx)
		VALUES ('s1', ?, 'feat: 加 A', ?, 2)`, sha[:7], time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	bl, err := Blame(db, repo, "a.go", 3)
	if err != nil {
		t.Fatal(err)
	}
	if bl.SessionID != "s1" || bl.Short == "" {
		t.Fatalf("应回查到会话 s1：%+v", bl)
	}
	if bl.Line != 3 || !strings.Contains(bl.CommitMsg, "加 A") {
		t.Fatalf("行号/commit 信息不对：%+v", bl)
	}
}

// fakeKey 形似 OpenAI key 的**假**串（运行期拼，文件里不留字面量：
// 字面量会被 GitHub 的 secret scanning 误报成真 key，push protection 会直接拦推送）。
func fakeKey() string { return "sk-" + "1234567890abcdefghijklmn" }

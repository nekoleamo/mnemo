package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 主动查询记账（2026-12-01）：`recall` 的两条路（不带 --mode 的结构化输出、带 --mode 的渲染输出）
// 都必须落 feedback.jsonl —— 否则 `memory_search`（走 `recall --json`）的真实使用在统计里恒为 0。
//
// 背景：库里 602 会话 / 639 次注入，而 query_log 里 recall 只有 2 行，看上去像"主动查询没人用"。
// 实际是两处测量缺口：只读连接上 LogQuery 是空操作、且 CLI 不带 --mode 时压根不经过 SearchWith。

func newRecallLogFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "sessions", "--tmp-proj--")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "2026-09-01T00-00-00-000Z_01cli0000-aaaa-bbbb-cccc-dddddddddddd.jsonl")
	if err := os.WriteFile(path, []byte(cliFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "db", "mnemo.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", filepath.Join(dir, "sessions"),
		"--claude-root", filepath.Join(dir, "没有这个目录")); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if out, err := runCLI(t, "index", "--db", dbPath, "--source", "pi",
		"--root", filepath.Join(dir, "sessions")); err != nil {
		t.Fatalf("index: %v\n%s", err, out)
	}
	t.Setenv("MNEMO_FEEDBACK", "1")
	return dbPath
}

// readFeedback 读 feedback.jsonl 里所有 recall 行。
func readFeedback(t *testing.T, dbPath string) []store.FeedbackRow {
	t.Helper()
	b, err := os.ReadFile(store.FeedbackPath(dbPath))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []store.FeedbackRow
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row store.FeedbackRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("feedback 行不是 JSON: %v (%s)", err, line)
		}
		if row.Kind == "recall" {
			out = append(out, row)
		}
	}
	return out
}

func TestRecallLogsActiveQuery(t *testing.T) {
	dbPath := newRecallLogFixture(t)
	if out, err := runCLI(t, "recall", "--db", dbPath, "沙箱 构建"); err != nil {
		t.Fatalf("recall: %v\n%s", err, out)
	}
	rows := readFeedback(t, dbPath)
	if len(rows) != 1 {
		t.Fatalf("应记 1 条主动查询，实际 %d 条", len(rows))
	}
	r := rows[0]
	if r.Mode != "recall" || r.Q != "沙箱 构建" || r.ResultN == 0 || len(r.Sids) == 0 {
		t.Fatalf("记账内容不对: %+v", r)
	}

	// 落库后 query_log 里看得见（`mnemo feedback` 读的是这张表）
	if out, err := runCLI(t, "feedback", "--db", dbPath, "--drain", "--days", "365"); err != nil {
		t.Fatalf("feedback --drain: %v\n%s", err, out)
	}
	if out, err := runCLI(t, "feedback", "--db", dbPath, "--days", "365"); err != nil {
		t.Fatalf("feedback: %v\n%s", err, out)
	} else if !strings.Contains(out, "召回 1 次") {
		t.Fatalf("feedback 没把主动查询算进召回:\n%s", out)
	}
}

func TestRecallLogsZeroHit(t *testing.T) {
	dbPath := newRecallLogFixture(t)
	// 零命中也要记账：以前 SearchWith 在 len(hits)==0 时提前 return，零命中名单只看得到注入侧
	if out, err := runCLI(t, "recall", "--db", dbPath, "--mode", "context", "zzz 绝对不存在的词 qqq"); err != nil {
		t.Fatalf("recall --mode: %v\n%s", err, out)
	}
	rows := readFeedback(t, dbPath)
	if len(rows) != 1 {
		t.Fatalf("零命中应记 1 条，实际 %d 条", len(rows))
	}
	if rows[0].ResultN != 0 || rows[0].Mode != "context" {
		t.Fatalf("零命中记账内容不对: %+v", rows[0])
	}
}

func TestRecallNoLog(t *testing.T) {
	dbPath := newRecallLogFixture(t)
	if out, err := runCLI(t, "recall", "--db", dbPath, "--no-log", "沙箱 构建"); err != nil {
		t.Fatalf("recall --no-log: %v\n%s", err, out)
	}
	if rows := readFeedback(t, dbPath); len(rows) != 0 {
		t.Fatalf("--no-log 不该记账，实际 %d 条", len(rows))
	}
	// MNEMO_FEEDBACK=0 同样一条都不记（评测脚本统一关掉的那个开关）
	t.Setenv("MNEMO_FEEDBACK", "0")
	if out, err := runCLI(t, "recall", "--db", dbPath, "沙箱 构建"); err != nil {
		t.Fatalf("recall(MNEMO_FEEDBACK=0): %v\n%s", err, out)
	}
	if rows := readFeedback(t, dbPath); len(rows) != 0 {
		t.Fatalf("MNEMO_FEEDBACK=0 不该记账，实际 %d 条", len(rows))
	}
}

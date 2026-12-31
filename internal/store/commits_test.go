package store

import (
	"path/filepath"
	"strconv"
	"testing"
)

func newCommitDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"s1", "s2"} {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
			VALUES (?, 'pi','pi','/tmp/demo', 1750000000000, '会话 '+?, 3)`, sid, sid); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func insEvent(t *testing.T, db *DB, sid string, turn int, ts int64, role, kind, text string) {
	t.Helper()
	if _, err := db.InsertEvents([]EventRow{{SessionID: sid, TurnIdx: turn, TS: ts, Role: role, Kind: kind, Text: text}}); err != nil {
		t.Fatal(err)
	}
}

// TestExtractCommits 从 `git commit` 输出里抽出 sha 与标题，写进 session_commits 与 sessions.git_rev。
func TestExtractCommits(t *testing.T) {
	db := newCommitDB(t)
	insEvent(t, db, "s1", 2, 100, "user", "turn", "帮我提交")
	insEvent(t, db, "s1", 3, 101, "tool", "tool_result",
		"[main 8583195] fix(overlay): Mac 代理端口回 10808,同步 mac.local.json\n 2 files changed, 3 insertions(+), 3 deletions(-)")
	// 老提交（同一会话，时间更早）—— 会话的 git_rev 应取最新的那条
	insEvent(t, db, "s1", 6, 200, "tool", "tool_result",
		"[main (root-commit) abc1234] init\n 1 file changed")
	// 普通文本里带方括号的不能误抽
	insEvent(t, db, "s2", 0, 300, "assistant", "turn", "看 [md 文档] 那一节，以及 [1] 引用")

	n, err := db.ExtractCommits(0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应抽出 2 条提交，得到 %d", n)
	}
	// 幂等：再跑不该多出记录
	if n2, err := db.ExtractCommits(0); err != nil {
		t.Fatal(err)
	} else if n2 != 0 {
		t.Fatalf("重复扫描不该新增（实际 +%d）", n2)
	}

	rows, err := db.CommitsBySHA("8583195", 5)
	if err != nil || len(rows) != 1 {
		t.Fatalf("按 sha 前缀反查应命中 1 条：%+v %v", rows, err)
	}
	if rows[0].SessionID != "s1" || rows[0].TurnIdx != 3 {
		t.Fatalf("反查结果不对：%+v", rows[0])
	}
	if _, err := db.CommitsBySHA("abc12", 5); err != nil {
		t.Fatal(err)
	}
	rows, err = db.CommitsBySHA("deadbee", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("不存在的 sha 不该命中：%+v", rows)
	}

	all, err := db.CommitsOfSession("s1", 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("正查应有 2 条：%+v %v", all, err)
	}
	if all[0].SHA != "8583195" || all[1].SHA != "abc1234" {
		t.Fatalf("正查应按时间正序：%+v", all)
	}
}

// TestPromptBefore 提交那一轮之前最近的用户提问（origin 用）。
func TestPromptBefore(t *testing.T) {
	db := newCommitDB(t)
	insEvent(t, db, "s1", 2, 100, "user", "turn", "先把代理端口改回来")
	insEvent(t, db, "s1", 3, 101, "tool", "tool_result", "[main 8583195] fix: proxy")
	insEvent(t, db, "s1", 4, 102, "user", "turn", "顺便跑一下测试")
	got, turn, err := db.PromptBefore("s1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if turn != 2 || got != "先把代理端口改回来" {
		t.Fatalf("该取提交那一轮之前的提问，得到 turn=%d %q", turn, got)
	}
	if got, _, err := db.PromptBefore("s1", 0); err != nil {
		t.Fatal(err)
	} else if got != "" {
		t.Fatalf("没有更早的提问时应返回空，得到 %q", got)
	}
}

// TestCommitsMigrationV6toV7 v6 库打开时自动补出 session_commits，且旧数据不动。
func TestCommitsMigrationV6toV7(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// 造一个"表还没建"的 v6 库：删表 + 把版本退回去（模拟老库）
	if _, err := db.W().Exec(`DROP TABLE session_commits`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`PRAGMA user_version = 6`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var v int
	if err := db2.R().QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != SchemaVersion {
		t.Fatalf("user_version = %d，期望 %d", v, SchemaVersion)
	}
	var n int
	if err := db2.R().QueryRow(`SELECT COUNT(*) FROM session_commits`).Scan(&n); err != nil {
		t.Fatalf("v6→v7 迁移没补出 session_commits：%v", err)
	}
	if got, err := db2.MetaGet("schema_version"); err != nil {
		t.Fatalf("MetaGet(schema_version): %v", err)
	} else if got != strconv.Itoa(SchemaVersion) {
		t.Fatalf("meta.schema_version 应同步到 %d，得到 %q", SchemaVersion, got)
	}
	// text_norm 回填标记不该被这次 schema 升级带跑（否则每个 v6 库打开都白跑 22 s）
	if got, err := db2.MetaGet("text_norm_version"); err != nil {
		t.Fatalf("MetaGet(text_norm_version): %v", err)
	} else if got != "6" {
		t.Fatalf("text_norm_version 不该跟着 SchemaVersion 走，得到 %q", got)
	}
}

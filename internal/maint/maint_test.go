package maint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

func newDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mnemo.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

// TestDueRules 判断规则：关掉 / 空库 / 从未跑过 / 未到间隔 / 到期。
//
// 这条守的是"不打扰"：inject 每轮都会问一次，判断本身必须便宜且准确，
// 否则要么该保鲜时不跑，要么每轮白跑一遍索引（把 300 ms 预算吃光）。
func TestDueRules(t *testing.T) {
	db, _ := newDB(t)
	now := time.Now()

	// 空库且一个源都没登记：不跑（还没有会话，索引也没目标）
	if due, why := Due(db, now); due {
		t.Fatalf("空库不该到期：%s", why)
	}

	// 有源但 0 会话 = 首索引没跑过（P0-2：只配了 MCP 的用户），必须到期
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if due, why := Due(db, now); !due {
		t.Fatalf("有源无会话应到期（首索引）：%s", why)
	}
	if _, err := db.W().Exec(`DELETE FROM sources`); err != nil {
		t.Fatal(err)
	}

	// 有会话 + 从未维护过 → 到期
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, turn_count)
		VALUES ('s1','pi','pi','/tmp/p',1,1)`); err != nil {
		t.Fatal(err)
	}
	if due, why := Due(db, now); !due {
		t.Fatalf("从未维护过应到期：%s", why)
	}

	// 刚跑过 → 不到期
	if err := MarkDone(db, now, "刚跑完"); err != nil {
		t.Fatal(err)
	}
	if due, why := Due(db, now.Add(time.Minute)); due {
		t.Fatalf("刚跑过不该到期：%s", why)
	}
	// 超过间隔 → 到期
	if due, _ := Due(db, now.Add(DefaultInterval+time.Minute)); !due {
		t.Fatal("超过间隔应到期")
	}
	// 关掉 → 永不跑
	if err := db.MetaSet("maint_enabled", "0"); err != nil {
		t.Fatal(err)
	}
	if due, why := Due(db, now.Add(24*time.Hour)); due {
		t.Fatalf("关掉后不该到期：%s", why)
	}
	// 环境变量 MNEMO_MAINT=0 也要能压过 meta
	if err := db.MetaSet("maint_enabled", "1"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_MAINT", "0")
	if due, _ := Due(db, now.Add(24*time.Hour)); due {
		t.Fatal("MNEMO_MAINT=0 应压过 meta")
	}
}

// TestIntervalFromEnvAndMeta 间隔可配（meta 与环境变量都认）。
func TestIntervalFromEnvAndMeta(t *testing.T) {
	db, _ := newDB(t)
	if err := db.MetaSet("maint_interval_ms", "90000"); err != nil {
		t.Fatal(err)
	}
	if got := LoadConfig(db).Interval; got != 90*time.Second {
		t.Fatalf("meta 间隔应生效，得到 %s", got)
	}
	t.Setenv("MNEMO_MAINT_INTERVAL", "5m")
	if got := LoadConfig(db).Interval; got != 5*time.Minute {
		t.Fatalf("环境变量应压过 meta，得到 %s", got)
	}
}

// TestLockExclusive 锁必须互斥，且"陈旧锁文件"不能把保鲜永久锁死。
//
// 旧实现是 O_EXCL 标记文件 + 10 分钟超时抢占，进程被 SIGKILL 后要么僵十分钟，
// 要么被下一个进程误判。现在改成内核锁（flock / LockFileEx）：文件留在盘上不代表有人持锁。
func TestLockExclusive(t *testing.T) {
	_, path := newDB(t)

	release, ok, err := Lock(path)
	if err != nil || !ok {
		t.Fatalf("第一次拿锁应成功：ok=%v err=%v", ok, err)
	}
	// 第二个进程拿不到
	if _, ok2, _ := Lock(path); ok2 {
		t.Fatal("锁应互斥：第二个不该拿到")
	}
	release()
	// 释放后能拿到
	release3, ok3, err := Lock(path)
	if err != nil || !ok3 {
		t.Fatalf("释放后应能拿到：ok=%v err=%v", ok3, err)
	}
	release3()

	// 盘上留着一个很旧的锁文件（上一个进程崩了但文件还在）→ 依然可以立即拿到
	lockPath := LockPath(path)
	if err := os.WriteFile(lockPath, []byte("999999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-LockStale - time.Minute)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	release4, ok4, err := Lock(path)
	if err != nil || !ok4 {
		t.Fatalf("陈旧锁文件不该阻止拿锁：ok=%v err=%v", ok4, err)
	}
	release4()
}

// TestCleanStatusText 状态行自由文本清洗：控制符/ANSI/Cf 格式符/换行、空白归零与 Status 80 字截断。
func TestCleanStatusText(t *testing.T) {
	t.Setenv("MNEMO_MAINT", "1")
	cases := []struct{ in, want string }{
		{"\x1b[31m警告\x1b[0m\n下一行\t结束", "警告 下一行 结束"},
		{"\x1b]0;窗口标题\x07正文", "正文"},
		{"\x1bPpayload\x1b\\ok", "ok"},
		{"a\u202eb\u200bc\u2066d", "abcd"},
		{"👨‍👩‍👧", "👨‍👩‍👧"},
		{"\u200d", ""},
		{" \u200d \u200d ", ""},
		{"\ufe0f", ""},
		{" \ufe0e\u200d ", ""},
		{"❤️", "❤️"},
		{"^", "^"},
		{"`", "`"},
		{" \n\t ", ""},
		{"正常中文 ok", "正常中文 ok"},
	}
	for _, c := range cases {
		if got := cleanStatusText(c.in); got != c.want {
			t.Errorf("cleanStatusText(%q) = %q want %q", c.in, got, c.want)
		}
	}
	db, _ := newDB(t)
	now := time.Now()
	if err := MarkCaptureDone(db, now, strings.Repeat("长", 90)); err != nil {
		t.Fatal(err)
	}
	st := Status(db, now.Add(time.Minute))
	if !strings.Contains(st, strings.Repeat("长", 80)+"…") || strings.Contains(st, strings.Repeat("长", 81)) {
		t.Fatalf("Status 未按 80 rune 截断：%q", st)
	}
	if err := MarkCaptureDone(db, now, "   \n\u202e"); err != nil {
		t.Fatal(err)
	}
	if st := Status(db, now.Add(time.Minute)); strings.Contains(st, "结果 ") {
		t.Fatalf("清洗后为空不该拼结果段：%q", st)
	}
}

// TestMarkDoneAndStatus 维护完成记录 + 一行状态（doctor 用）。
func TestMarkDoneAndStatus(t *testing.T) {
	db, _ := newDB(t)
	now := time.Now()
	if err := MarkDone(db, now, "pi +3 事件"); err != nil {
		t.Fatal(err)
	}
	if got := LastNote(db); got != "pi +3 事件" {
		t.Fatalf("结果没记下来：%q", got)
	}
	if LastRun(db) == 0 {
		t.Fatal("时间没记下来")
	}
	st := Status(db, now.Add(time.Minute))
	if st == "" {
		t.Fatal("状态不该为空")
	}
}

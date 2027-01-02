package retrieve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// newEchoDB 造一个带两条会话 + 三条笔记的库：当前会话、历史会话，以及各自来源的笔记。
func newEchoDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := store.NowMS()
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "pi", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"cur-session-0001", "old-session-0001"} {
		if err := db.UpsertSession(store.SessionRow{
			ID: sid, SourceID: "pi", Harness: "pi", Project: "p", StartedAt: now - 3600_000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.InsertEvents([]store.EventRow{{
			SessionID: sid, TurnIdx: 1, TS: now - 1800_000, Role: "user", Kind: "message",
			Text: "沙箱构建脚本统一走 tools/sandbox.sh",
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AddNote(store.Note{
		Project: "p", Kind: "decision", State: "accepted",
		Text: "当前会话蒸馏结论：沙箱构建脚本走 tools/sandbox.sh", SourceSession: "cur-session-0001",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{
		Project: "p", Kind: "decision", State: "accepted",
		Text: "历史会话结论：沙箱构建脚本走 tools/sandbox.sh", SourceSession: "old-session-0001",
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func hasNoteSource(hits []Hit, sid string) bool {
	for _, h := range hits {
		if strings.HasPrefix(h.SessionID, "note:") && h.SourceSession == sid {
			return true
		}
	}
	return false
}

func hasSessionHit(hits []Hit, sid string) bool {
	for _, h := range hits {
		if h.SessionID == sid {
			return true
		}
	}
	return false
}

// unsetEnv 把环境变量真的取消掉（t.Setenv 只能设值；MNEMO_ECHO 的默认开路径靠未设置触发）。
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	old, ok := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if ok {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

// TestEchoDefaultOn MNEMO_ECHO 未设置时回声抑制**默认开**（不只是显式 =1 才生效）。
func TestEchoDefaultOn(t *testing.T) {
	db := newEchoDB(t)
	unsetEnv(t, "MNEMO_ECHO")
	if !store.EchoSuppressOn() {
		t.Fatal("MNEMO_ECHO 未设置时应默认开")
	}
	hits, st, err := New(db).Recall(context.Background(), "沙箱构建脚本",
		Options{Limit: 10, NoLog: true, Session: "cur-session-0001"})
	if err != nil {
		t.Fatal(err)
	}
	if hasNoteSource(hits, "cur-session-0001") {
		t.Fatalf("默认开时同会话来源的笔记应被排除：%+v", hits)
	}
	if !hasNoteSource(hits, "old-session-0001") {
		t.Fatalf("历史会话来源的笔记不该被排除：%+v", hits)
	}
	if st.EchoBlocked == 0 {
		t.Fatal("默认开时应记录 echo_blocked 计数")
	}
}

// TestEchoSessionHitRecencyGuard 会话命中只在「当前会话近期（7 天内）开始」时才当回声挡掉；
// 回放/测试把历史会话 id 传给 --session 时，旧会话命中不能被误当当前会话屏蔽。
func TestEchoSessionHitRecencyGuard(t *testing.T) {
	db := newEchoDB(t)
	t.Setenv("MNEMO_ECHO", "1")
	r := New(db)
	q := "沙箱构建脚本"

	// 近期会话：会话命中与同会话笔记一样被挡。
	hits, st, err := r.Recall(context.Background(), q,
		Options{Limit: 10, NoLog: true, Session: "cur-session-0001"})
	if err != nil {
		t.Fatal(err)
	}
	if hasSessionHit(hits, "cur-session-0001") {
		t.Fatalf("近期当前会话的会话命中应被挡掉：%+v", hits)
	}
	if !hasSessionHit(hits, "old-session-0001") {
		t.Fatalf("其它会话的命中不该被挡：%+v", hits)
	}
	if st.EchoBlocked == 0 {
		t.Fatal("挡掉会话命中时应记录 echo_blocked 计数")
	}

	// 把 old-session-0001 改成 30 天前开始（超出 7 天窗口）：
	// 传它当 --session 时是历史回放，命中不该被挡。
	stale := store.NowMS() - 30*24*3600*1000
	if _, err := db.W().Exec(`UPDATE sessions SET started_at = ? WHERE id = ?`, stale, "old-session-0001"); err != nil {
		t.Fatal(err)
	}
	hits, st, err = r.Recall(context.Background(), q,
		Options{Limit: 10, NoLog: true, Session: "old-session-0001"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasSessionHit(hits, "old-session-0001") {
		t.Fatalf("超过 7 天的历史会话命中不该被当回声挡掉：%+v", hits)
	}
	// 同会话的笔记仍按 source_session 精确挡（笔记不看时间窗）。
	if hasNoteSource(hits, "old-session-0001") {
		t.Fatalf("同会话来源的笔记仍应被排除：%+v", hits)
	}
	if st.EchoBlocked == 0 {
		t.Fatal("笔记被挡时仍应记录 echo_blocked 计数")
	}
}

// TestEchoSuppression 回声抑制（P2）：
//   - 同会话来源（note.source_session == 当前 session）的候选被排除，且 echo_blocked 计数；
//   - MNEMO_ECHO=0 时不排除（逃生开关）；
//   - 历史会话来源的笔记不受影响。
func TestEchoSuppression(t *testing.T) {
	db := newEchoDB(t)
	r := New(db)
	q := "沙箱构建脚本"
	opt := Options{Limit: 10, NoLog: true, Session: "cur-session-0001"}

	t.Setenv("MNEMO_ECHO", "1")
	hits, st, err := r.Recall(context.Background(), q, opt)
	if err != nil {
		t.Fatal(err)
	}
	if hasNoteSource(hits, "cur-session-0001") {
		t.Fatalf("同会话来源的笔记应被排除：%+v", hits)
	}
	if !hasNoteSource(hits, "old-session-0001") {
		t.Fatalf("历史会话来源的笔记不该被排除：%+v", hits)
	}
	if st.EchoBlocked == 0 {
		t.Fatal("应记录 echo_blocked 计数")
	}

	t.Setenv("MNEMO_ECHO", "0")
	hitsOff, stOff, err := r.Recall(context.Background(), q, opt)
	if err != nil {
		t.Fatal(err)
	}
	if !hasNoteSource(hitsOff, "cur-session-0001") {
		t.Fatalf("MNEMO_ECHO=0 时不该排除同会话来源：%+v", hitsOff)
	}
	if stOff.EchoBlocked != 0 {
		t.Fatalf("MNEMO_ECHO=0 时 echo_blocked 应为 0：%d", stOff.EchoBlocked)
	}
}

// TestEchoSuppressionWithoutSession 不传 Session（老调用方 / 评测路径）时行为不变。
func TestEchoSuppressionWithoutSession(t *testing.T) {
	db := newEchoDB(t)
	t.Setenv("MNEMO_ECHO", "1")
	hits, st, err := New(db).Recall(context.Background(), "沙箱构建脚本", Options{Limit: 10, NoLog: true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasNoteSource(hits, "cur-session-0001") {
		t.Fatalf("不传 Session 时不该排除任何来源：%+v", hits)
	}
	if st.EchoBlocked != 0 {
		t.Fatalf("不传 Session 时 echo_blocked 应为 0：%d", st.EchoBlocked)
	}
}
